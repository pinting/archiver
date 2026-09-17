package restore

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"arkiv/internal/bundle"
	"arkiv/internal/catalog"
	"arkiv/internal/config"
)

// fixture is a catalog holding one real, staged bundle.
type fixture struct {
	dir     string
	cfg     *config.Config
	cat     *catalog.Catalog
	bundle  *catalog.Bundle
	content map[string][]byte
}

// newFixture packs a real bundle into the staging directory and records it.
func newFixture(t *testing.T, stage bool) *fixture {
	t.Helper()
	dir := t.TempDir()

	cfg := config.Default()
	cfg.Database = filepath.Join(dir, "arkiv.db")
	cfg.Bundle.StagingDir = filepath.Join(dir, "staging")
	if err := cfg.Normalize(dir); err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if err := os.MkdirAll(cfg.Bundle.StagingDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	cat, err := catalog.Open(cfg.Database)
	if err != nil {
		t.Fatalf("catalog.Open: %v", err)
	}
	t.Cleanup(func() { cat.Close() })

	content := map[string][]byte{
		"/srv/docs/holiday-plan.txt": []byte("fly out on the 3rd"),
		"/srv/docs/receipts.pdf":     []byte("not a match for holiday"),
	}
	entries := []bundle.Entry{
		bundle.MemEntry("/srv/docs/holiday-plan.txt", content["/srv/docs/holiday-plan.txt"]),
		bundle.MemEntry("/srv/docs/receipts.pdf", content["/srv/docs/receipts.pdf"]),
	}

	key, err := bundle.NewKey()
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}
	bundleID, _, err := bundle.NewBundleID()
	if err != nil {
		t.Fatalf("NewBundleID: %v", err)
	}

	localPath := filepath.Join(cfg.Bundle.StagingDir, "000001-test.arkiv")
	out, err := os.Create(localPath)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	packed, err := bundle.Pack(out, entries, bundle.PackOptions{
		Key: key, BundleID: bundleID, Compression: true,
	})
	out.Close()
	if err != nil {
		t.Fatalf("Pack: %v", err)
	}

	ref, err := cat.CreateBundle(&catalog.Bundle{
		Seq: 1, BundleID: bundleID,
		KeyB64:      base64.StdEncoding.EncodeToString(key),
		Compression: "gzip", ObjectKey: "bundles/000001-test.arkiv",
	})
	if err != nil {
		t.Fatalf("CreateBundle: %v", err)
	}

	var recorded []catalog.Content
	for _, me := range packed.Manifest.Entries {
		recorded = append(recorded, catalog.Content{Hash: me.SHA256, Path: me.Path, Size: me.Size})
	}
	if err := cat.RecordEntries(ref, recorded); err != nil {
		t.Fatalf("RecordEntries: %v", err)
	}

	// Register the archived paths as catalogued files so searches resolve.
	tx, err := cat.Begin()
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	for _, me := range packed.Manifest.Entries {
		if _, err := cat.Seen(tx, me.Path, me.Size, me.ModTime, 1); err != nil {
			t.Fatalf("Seen: %v", err)
		}
		if err := cat.SetHash(tx, me.Path, me.SHA256, me.Size, me.ModTime); err != nil {
			t.Fatalf("SetHash: %v", err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	staged := localPath
	if !stage {
		// Simulate a bundle whose staged copy was removed after upload.
		if err := os.Remove(localPath); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		staged = ""
	}
	if err := cat.MarkPacked(ref, staged, packed.Checksum,
		int64(len(recorded)), packed.PlainBytes, packed.CipherBytes); err != nil {
		t.Fatalf("MarkPacked: %v", err)
	}

	b, err := cat.BundleBySeq(1)
	if err != nil {
		t.Fatalf("BundleBySeq: %v", err)
	}
	return &fixture{dir: dir, cfg: cfg, cat: cat, bundle: b, content: content}
}

func TestLocateGroupsMatchesByBundle(t *testing.T) {
	f := newFixture(t, true)
	hits, err := New(f.cat, f.cfg, nil).Locate("holiday")
	if err != nil {
		t.Fatalf("Locate: %v", err)
	}
	if len(hits) != 1 {
		t.Fatalf("got %d bundles, want 1", len(hits))
	}
	if len(hits[0].Files) != 1 {
		t.Fatalf("matched %d files, want 1", len(hits[0].Files))
	}
	if hits[0].Bundle.Seq != 1 {
		t.Fatalf("bundle seq = %d", hits[0].Bundle.Seq)
	}
}

func TestFetchFromStagedBundleExtractsOnlyMatches(t *testing.T) {
	f := newFixture(t, true)
	outDir := filepath.Join(f.dir, "out")

	res, err := New(f.cat, f.cfg, nil).Fetch(context.Background(), "holiday", Options{OutputDir: outDir})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if res.Matched != 1 || res.Files != 1 {
		t.Fatalf("matched=%d restored=%d, want 1/1", res.Matched, res.Files)
	}
	if res.Bundles[0].Source != "staged" {
		t.Fatalf("source = %q, want staged", res.Bundles[0].Source)
	}

	got, err := os.ReadFile(filepath.Join(outDir, "srv/docs/holiday-plan.txt"))
	if err != nil {
		t.Fatalf("reading restored file: %v", err)
	}
	if string(got) != string(f.content["/srv/docs/holiday-plan.txt"]) {
		t.Fatalf("restored content = %q", got)
	}
	if _, err := os.Stat(filepath.Join(outDir, "srv/docs/receipts.pdf")); !os.IsNotExist(err) {
		t.Fatal("a non-matching file was extracted")
	}
}

func TestFetchNoMatchesIsNotAnError(t *testing.T) {
	f := newFixture(t, true)
	res, err := New(f.cat, f.cfg, nil).Fetch(context.Background(), "nothing-like-this", Options{
		OutputDir: filepath.Join(f.dir, "out"),
	})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if res.Matched != 0 || len(res.Bundles) != 0 {
		t.Fatalf("expected an empty result, got %+v", res)
	}
}

func TestFetchWithoutStagedCopyOrStorageFails(t *testing.T) {
	f := newFixture(t, false) // staged copy removed, and no remote client
	_, err := New(f.cat, f.cfg, nil).Fetch(context.Background(), "holiday", Options{
		OutputDir: filepath.Join(f.dir, "out"),
	})
	if err == nil {
		t.Fatal("expected an error when the bundle is neither staged nor reachable")
	}
	if !strings.Contains(err.Error(), "no storage is configured") {
		t.Fatalf("error should explain the problem, got %v", err)
	}
}

func TestFetchUsesACachedDownload(t *testing.T) {
	f := newFixture(t, false)

	// Put a correct copy of the bundle in the cache directory, as an earlier
	// download would have left it.
	cacheDir := filepath.Join(f.dir, "cache")
	if err := os.MkdirAll(cacheDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	src := filepath.Join(f.dir, "staging", "000001-test.arkiv")
	if _, err := os.Stat(src); err == nil {
		t.Fatal("fixture should have removed the staged copy")
	}

	// Rebuild the bundle bytes into the cache under the object's base name.
	// The fixture deleted the staged file, so re-pack identical content.
	key, err := base64.StdEncoding.DecodeString(f.bundle.KeyB64)
	if err != nil {
		t.Fatalf("decoding key: %v", err)
	}
	cached := filepath.Join(cacheDir, filepath.Base(f.bundle.ObjectKey))
	out, err := os.Create(cached)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	_, err = bundle.Pack(out, []bundle.Entry{
		bundle.MemEntry("/srv/docs/holiday-plan.txt", f.content["/srv/docs/holiday-plan.txt"]),
		bundle.MemEntry("/srv/docs/receipts.pdf", f.content["/srv/docs/receipts.pdf"]),
	}, bundle.PackOptions{Key: key, BundleID: f.bundle.BundleID, Compression: true})
	out.Close()
	if err != nil {
		t.Fatalf("Pack: %v", err)
	}
	// The cached file must look the right size for the cache to be trusted.
	info, err := os.Stat(cached)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if _, err := f.cat.DB().Exec(`UPDATE bundles SET cipher_bytes = ? WHERE seq = 1`, info.Size()); err != nil {
		t.Fatalf("updating cipher_bytes: %v", err)
	}

	res, err := New(f.cat, f.cfg, nil).Fetch(context.Background(), "holiday", Options{
		OutputDir: filepath.Join(f.dir, "out"),
		CacheDir:  cacheDir,
	})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(res.Bundles) != 1 || res.Bundles[0].Source != "cached" {
		t.Fatalf("expected the cached copy to be used, got %+v", res.Bundles)
	}
	if res.Files != 1 {
		t.Fatalf("restored %d files, want 1", res.Files)
	}
	// A cached bundle must survive the restore, even without -keep.
	if _, err := os.Stat(cached); err != nil {
		t.Fatalf("the cached bundle should not be deleted: %v", err)
	}
}

func TestFetchBundleExtractsEverything(t *testing.T) {
	f := newFixture(t, true)
	outDir := filepath.Join(f.dir, "whole")

	outcome, err := New(f.cat, f.cfg, nil).FetchBundle(context.Background(), 1, Options{
		OutputDir: outDir,
		Flatten:   true,
	})
	if err != nil {
		t.Fatalf("FetchBundle: %v", err)
	}
	if outcome.Extracted != 2 {
		t.Fatalf("extracted %d files, want 2", outcome.Extracted)
	}
	for _, name := range []string{"holiday-plan.txt", "receipts.pdf"} {
		if _, err := os.Stat(filepath.Join(outDir, name)); err != nil {
			t.Fatalf("%s missing: %v", name, err)
		}
	}
}

func TestFetchBundleUnknownSeq(t *testing.T) {
	f := newFixture(t, true)
	_, err := New(f.cat, f.cfg, nil).FetchBundle(context.Background(), 99, Options{
		OutputDir: filepath.Join(f.dir, "out"),
	})
	if err == nil || !strings.Contains(err.Error(), "no bundle 99") {
		t.Fatalf("expected a clear missing-bundle error, got %v", err)
	}
}

func TestManifestFromStagedBundle(t *testing.T) {
	f := newFixture(t, true)
	m, err := New(f.cat, f.cfg, nil).Manifest(context.Background(), 1)
	if err != nil {
		t.Fatalf("Manifest: %v", err)
	}
	if m.BundleID != f.bundle.BundleID {
		t.Fatalf("bundle id = %q", m.BundleID)
	}
	if len(m.Entries) != 2 {
		t.Fatalf("manifest lists %d entries, want 2", len(m.Entries))
	}
	if m.Compression != "gzip" {
		t.Fatalf("compression = %q", m.Compression)
	}
}

func TestDecodeKeyRejectsBadKeys(t *testing.T) {
	if _, err := decodeKey("not base64!!"); err == nil {
		t.Fatal("expected an error for invalid base64")
	}
	short := base64.StdEncoding.EncodeToString([]byte("too short"))
	if _, err := decodeKey(short); err == nil || !strings.Contains(err.Error(), "want 32") {
		t.Fatalf("expected a key-length error, got %v", err)
	}
	good, err := bundle.NewKey()
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}
	if _, err := decodeKey(base64.StdEncoding.EncodeToString(good)); err != nil {
		t.Fatalf("a valid key was rejected: %v", err)
	}
}
