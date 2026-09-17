package archive

import (
	"bytes"
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"

	"arkiv/internal/catalog"
	"arkiv/internal/config"
	"arkiv/internal/restore"
	"arkiv/internal/scan"
)

// fixture is a complete local arkiv installation in a temp directory.
type fixture struct {
	dir string
	src string
	cfg *config.Config
	cat *catalog.Catalog
}

func newFixture(t *testing.T, targetSize int64) *fixture {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	cfg := config.Default()
	cfg.Database = filepath.Join(dir, "arkiv.db")
	cfg.Bundle.StagingDir = filepath.Join(dir, "staging")
	cfg.Bundle.TargetSize = config.ByteSize(targetSize)
	cfg.Bundle.MinSize = 0
	cfg.Bundle.ChunkSize = config.ByteSize(64 * 1024)
	cfg.Bundle.KeepLocal = true
	cfg.Source.Roots = []string{src}
	cfg.Scan.Workers = 2
	if err := cfg.Normalize(dir); err != nil {
		t.Fatalf("Normalize: %v", err)
	}

	cat, err := catalog.Open(cfg.Database)
	if err != nil {
		t.Fatalf("catalog.Open: %v", err)
	}
	t.Cleanup(func() { cat.Close() })
	return &fixture{dir: dir, src: src, cfg: cfg, cat: cat}
}

func (f *fixture) write(t *testing.T, rel string, data []byte) string {
	t.Helper()
	full := filepath.Join(f.src, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return full
}

func (f *fixture) scan(t *testing.T) *scan.Result {
	t.Helper()
	res, err := scan.Run(f.cat, scan.Options{
		Roots:   f.cfg.Source.Roots,
		Workers: f.cfg.Scan.Workers,
	})
	if err != nil {
		t.Fatalf("scan.Run: %v", err)
	}
	return res
}

func randomData(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return b
}

func TestPackAndRestoreWholePipeline(t *testing.T) {
	f := newFixture(t, 8*1024)

	files := map[string][]byte{
		"music/track-one.flac": randomData(t, 3*1024),
		"music/track-two.flac": randomData(t, 3*1024),
		"docs/holiday.txt":     []byte("a note about the holiday"),
		"docs/taxes.pdf":       randomData(t, 2*1024),
		// Larger than the 8 KiB target: must get a bundle of its own.
		"video/huge-holiday.mkv": randomData(t, 20*1024),
	}
	for rel, data := range files {
		f.write(t, rel, data)
	}

	if res := f.scan(t); res.Hashed != int64(len(files)) {
		t.Fatalf("scan hashed %d files, want %d", res.Hashed, len(files))
	}

	a := New(f.cat, f.cfg, nil)
	run, err := a.Run(context.Background(), RunOptions{Flush: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(run.Bundles) < 2 {
		t.Fatalf("expected at least two bundles (one oversize), got %d", len(run.Bundles))
	}

	// Every file must be accounted for exactly once.
	packed := 0
	oversizeSeen := false
	for _, b := range run.Bundles {
		packed += b.Files
		if b.Oversize {
			oversizeSeen = true
			if b.Files != 1 {
				t.Fatalf("an oversize bundle must hold one file, got %d", b.Files)
			}
			if b.PlainBytes != 20*1024 {
				t.Fatalf("oversize bundle holds %d bytes, want the 20 KiB file", b.PlainBytes)
			}
		}
		if b.Checksum == "" || b.LocalPath == "" {
			t.Fatalf("bundle %d is missing its checksum or staged path: %+v", b.Seq, b)
		}
		if info, err := os.Stat(b.LocalPath); err != nil {
			t.Fatalf("staged bundle missing: %v", err)
		} else if info.Size() != b.CipherBytes {
			t.Fatalf("staged bundle is %d bytes, reported %d", info.Size(), b.CipherBytes)
		}
	}
	if packed != len(files) {
		t.Fatalf("packed %d files, want %d", packed, len(files))
	}
	if !oversizeSeen {
		t.Fatal("the file larger than the target should have produced an oversize bundle")
	}

	// Nothing should be pending any more, and a second run is a no-op.
	pending, err := f.cat.PendingContent()
	if err != nil {
		t.Fatalf("PendingContent: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("%d contents still pending after packing", len(pending))
	}
	second, err := a.Run(context.Background(), RunOptions{Flush: true})
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if len(second.Bundles) != 0 {
		t.Fatalf("a second run should pack nothing, got %d bundles", len(second.Bundles))
	}
}

func TestFindLocatesArchivedFilesByPartialName(t *testing.T) {
	f := newFixture(t, 8*1024)
	f.write(t, "music/track-one.flac", randomData(t, 1024))
	f.write(t, "docs/holiday-plan.txt", []byte("plan"))
	f.write(t, "video/huge-holiday.mkv", randomData(t, 20*1024))
	f.scan(t)

	if _, err := New(f.cat, f.cfg, nil).Run(context.Background(), RunOptions{Flush: true}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// A partial name is enough to learn which bundles are needed.
	hits, err := f.cat.FindBundles("holiday")
	if err != nil {
		t.Fatalf("FindBundles: %v", err)
	}
	total := 0
	for _, h := range hits {
		total += len(h.Files)
		if h.Bundle.ObjectKey == "" {
			t.Fatalf("bundle %d has no object key", h.Bundle.Seq)
		}
	}
	if total != 2 {
		t.Fatalf("matched %d files for %q across %d bundles, want 2", total, "holiday", len(hits))
	}
	if len(hits) != 2 {
		t.Fatalf("the two matches should live in two different bundles, got %d", len(hits))
	}
}

func TestRestoreFromStagedBundles(t *testing.T) {
	f := newFixture(t, 8*1024)
	want := map[string][]byte{
		"music/track-one.flac":   randomData(t, 2*1024),
		"docs/holiday-plan.txt":  []byte("where to go this year"),
		"video/huge-holiday.mkv": randomData(t, 20*1024),
		"docs/unrelated.txt":     []byte("not a match"),
	}
	paths := map[string]string{}
	for rel, data := range want {
		paths[rel] = f.write(t, rel, data)
	}
	f.scan(t)
	if _, err := New(f.cat, f.cfg, nil).Run(context.Background(), RunOptions{Flush: true}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	outDir := filepath.Join(f.dir, "restored")
	fetcher := restore.New(f.cat, f.cfg, nil)
	res, err := fetcher.Fetch(context.Background(), "holiday", restore.Options{OutputDir: outDir})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if res.Files != 2 {
		t.Fatalf("restored %d files, want 2", res.Files)
	}
	for _, b := range res.Bundles {
		if b.Source != "staged" {
			t.Fatalf("bundle %d came from %q, want the staged copy", b.Seq, b.Source)
		}
	}

	// Restored files keep their original absolute path, minus the leading "/".
	for _, rel := range []string{"docs/holiday-plan.txt", "video/huge-holiday.mkv"} {
		restored := filepath.Join(outDir, paths[rel][1:])
		got, err := os.ReadFile(restored)
		if err != nil {
			t.Fatalf("reading restored %s: %v", rel, err)
		}
		if !bytes.Equal(got, want[rel]) {
			t.Fatalf("%s: restored content differs", rel)
		}
	}
	// The non-matching file must not have been extracted.
	if _, err := os.Stat(filepath.Join(outDir, paths["docs/unrelated.txt"][1:])); !os.IsNotExist(err) {
		t.Fatal("a file that did not match the query was restored")
	}
}

func TestRestoreFlattenAndWholeBundle(t *testing.T) {
	f := newFixture(t, 1<<20)
	f.write(t, "a/one.txt", []byte("one"))
	f.write(t, "b/two.txt", []byte("two"))
	f.write(t, "c/three.txt", []byte("three"))
	f.scan(t)
	if _, err := New(f.cat, f.cfg, nil).Run(context.Background(), RunOptions{Flush: true}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	outDir := filepath.Join(f.dir, "flat")
	res, err := restore.New(f.cat, f.cfg, nil).Fetch(context.Background(), "one.txt", restore.Options{
		OutputDir:   outDir,
		Flatten:     true,
		WholeBundle: true,
	})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	// WholeBundle extracts every file in the matched bundle.
	if res.Files != 3 {
		t.Fatalf("restored %d files, want all 3 from the bundle", res.Files)
	}
	for _, name := range []string{"one.txt", "two.txt", "three.txt"} {
		if _, err := os.Stat(filepath.Join(outDir, name)); err != nil {
			t.Fatalf("flattened %s missing: %v", name, err)
		}
	}
}

func TestDuplicateContentIsPackedOnceButFoundUnderBothNames(t *testing.T) {
	f := newFixture(t, 1<<20)
	data := randomData(t, 4096)
	f.write(t, "original/photo.jpg", data)
	f.write(t, "backup/photo-copy.jpg", data)
	f.scan(t)

	run, err := New(f.cat, f.cfg, nil).Run(context.Background(), RunOptions{Flush: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(run.Bundles) != 1 {
		t.Fatalf("got %d bundles, want 1", len(run.Bundles))
	}
	if run.Bundles[0].Files != 1 {
		t.Fatalf("identical content should be stored once, got %d entries", run.Bundles[0].Files)
	}
	if run.Bundles[0].PlainBytes != 4096 {
		t.Fatalf("bundle holds %d bytes, want one copy of 4096", run.Bundles[0].PlainBytes)
	}

	// Both names still resolve to that bundle.
	for _, query := range []string{"photo.jpg", "photo-copy.jpg"} {
		matches, err := f.cat.Find(query, true, 0)
		if err != nil {
			t.Fatalf("Find(%q): %v", query, err)
		}
		if len(matches) == 0 {
			t.Fatalf("%q resolved to no bundle", query)
		}
		if matches[0].BundleSeq != run.Bundles[0].Seq {
			t.Fatalf("%q resolved to bundle %d, want %d", query, matches[0].BundleSeq, run.Bundles[0].Seq)
		}
	}
}

func TestVanishedFilesAreSkippedAndStayPending(t *testing.T) {
	f := newFixture(t, 1<<20)
	keep := f.write(t, "keep.txt", []byte("still here"))
	gone := f.write(t, "gone.txt", []byte("about to vanish"))
	f.scan(t)

	// Delete one file after it was catalogued but before it is packed.
	if err := os.Remove(gone); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	run, err := New(f.cat, f.cfg, nil).Run(context.Background(), RunOptions{Flush: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(run.Bundles) != 1 {
		t.Fatalf("got %d bundles, want 1", len(run.Bundles))
	}
	b := run.Bundles[0]
	if b.Files != 1 {
		t.Fatalf("bundle holds %d files, want only the surviving one", b.Files)
	}
	if len(b.Skipped) != 1 || b.Skipped[0].Path != gone {
		t.Fatalf("expected the deleted file to be reported as skipped, got %+v", b.Skipped)
	}

	// The vanished content is still pending: it was never actually archived.
	pending, err := f.cat.PendingContent()
	if err != nil {
		t.Fatalf("PendingContent: %v", err)
	}
	if len(pending) != 1 || pending[0].Path != gone {
		t.Fatalf("expected the unreadable file to stay pending, got %+v", pending)
	}

	// The surviving file really is archived.
	matches, err := f.cat.Find(filepath.Base(keep), true, 0)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("expected the kept file to be archived, got %+v", matches)
	}
}

func TestPlanRespectsMinSizeUntilFlush(t *testing.T) {
	f := newFixture(t, 1<<20)
	f.cfg.Bundle.MinSize = config.ByteSize(1 << 20)
	f.write(t, "small.txt", []byte("tiny"))
	f.scan(t)

	a := New(f.cat, f.cfg, nil)
	groups, err := a.Plan(RunOptions{})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(groups) != 0 {
		t.Fatalf("an under-filled bundle should wait, got %d groups", len(groups))
	}
	flushed, err := a.Plan(RunOptions{Flush: true})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if len(flushed) != 1 {
		t.Fatalf("flush should release the bundle, got %d groups", len(flushed))
	}
}

func TestBundleFileName(t *testing.T) {
	got := BundleFileName(7, "0123456789abcdef0123456789abcdef")
	if got != "000007-01234567.arkiv" {
		t.Fatalf("BundleFileName = %q", got)
	}
}
