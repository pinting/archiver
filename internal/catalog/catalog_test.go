package catalog

import (
	"database/sql"
	"path/filepath"
	"testing"
)

func openTestCatalog(t *testing.T) *Catalog {
	t.Helper()
	c, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

// see records a path as observed, returning the cached hash (empty when the
// file needs hashing).
func see(t *testing.T, c *Catalog, path string, size, mtime int64) string {
	t.Helper()
	tx, err := c.Begin()
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	cached, err := c.Seen(tx, path, size, mtime, 1000)
	if err != nil {
		tx.Rollback()
		t.Fatalf("Seen(%s): %v", path, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	return cached
}

func setHash(t *testing.T, c *Catalog, path, hash string, size, mtime int64) {
	t.Helper()
	tx, err := c.Begin()
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := c.SetHash(tx, path, hash, size, mtime); err != nil {
		tx.Rollback()
		t.Fatalf("SetHash: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
}

func TestOpenAppliesSchema(t *testing.T) {
	c := openTestCatalog(t)
	var version string
	if err := c.DB().QueryRow(`SELECT value FROM meta WHERE key = 'schema_version'`).Scan(&version); err != nil {
		t.Fatalf("schema_version: %v", err)
	}
	if version != "1" {
		t.Fatalf("schema_version = %q, want 1", version)
	}
}

func TestSeenSkipsRehashWhenSizeAndMtimeMatch(t *testing.T) {
	c := openTestCatalog(t)

	// First sighting: nothing cached, the file must be hashed.
	if got := see(t, c, "/data/a.txt", 100, 5000); got != "" {
		t.Fatalf("a brand new file should not report a cached hash, got %q", got)
	}
	setHash(t, c, "/data/a.txt", "aaaa", 100, 5000)

	// Same size and mtime: the stored hash is still good.
	if got := see(t, c, "/data/a.txt", 100, 5000); got != "aaaa" {
		t.Fatalf("expected the cached hash to be reused, got %q", got)
	}

	// Modification time moved: the digest can no longer be trusted.
	if got := see(t, c, "/data/a.txt", 100, 6000); got != "" {
		t.Fatalf("a changed mtime must force a rehash, got %q", got)
	}

	setHash(t, c, "/data/a.txt", "bbbb", 100, 6000)
	if got := see(t, c, "/data/a.txt", 100, 6000); got != "bbbb" {
		t.Fatalf("expected the refreshed hash, got %q", got)
	}

	// Size changed: rehash again.
	if got := see(t, c, "/data/a.txt", 101, 6000); got != "" {
		t.Fatalf("a changed size must force a rehash, got %q", got)
	}
}

func TestLookupReflectsHashValidity(t *testing.T) {
	c := openTestCatalog(t)
	see(t, c, "/data/a.txt", 10, 1)
	setHash(t, c, "/data/a.txt", "hash-a", 10, 1)

	row, err := c.Lookup("/data/a.txt")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if row == nil || row.Hash != "hash-a" {
		t.Fatalf("Lookup returned %+v", row)
	}

	see(t, c, "/data/a.txt", 11, 1) // size changed, hash now stale
	row, err = c.Lookup("/data/a.txt")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if row.Hash != "" {
		t.Fatalf("stale hash should not be reported, got %q", row.Hash)
	}

	missing, err := c.Lookup("/nope")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if missing != nil {
		t.Fatalf("expected nil for an unknown path, got %+v", missing)
	}
}

func TestFilesAreNeverRemoved(t *testing.T) {
	c := openTestCatalog(t)
	see(t, c, "/data/keep.txt", 10, 1)
	setHash(t, c, "/data/keep.txt", "h1", 10, 1)

	// A later scan that does not see the file at all must leave it in place.
	see(t, c, "/data/other.txt", 20, 2)

	var n int
	if err := c.DB().QueryRow(`SELECT COUNT(*) FROM files`).Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 2 {
		t.Fatalf("catalog holds %d files, want 2; rows must never be deleted", n)
	}
	row, err := c.Lookup("/data/keep.txt")
	if err != nil || row == nil {
		t.Fatalf("the vanished file must still be catalogued: %+v, %v", row, err)
	}
}

func TestPendingContentDeduplicatesByHash(t *testing.T) {
	c := openTestCatalog(t)
	// Two paths, identical content.
	see(t, c, "/data/one.bin", 500, 1)
	setHash(t, c, "/data/one.bin", "dup", 500, 1)
	see(t, c, "/data/copy.bin", 500, 1)
	setHash(t, c, "/data/copy.bin", "dup", 500, 1)
	see(t, c, "/data/big.bin", 900, 1)
	setHash(t, c, "/data/big.bin", "big", 900, 1)
	// Never hashed: not eligible for packing yet.
	see(t, c, "/data/unhashed.bin", 10, 1)

	pending, err := c.PendingContent()
	if err != nil {
		t.Fatalf("PendingContent: %v", err)
	}
	if len(pending) != 2 {
		t.Fatalf("got %d pending contents, want 2 (duplicates collapse): %+v", len(pending), pending)
	}
	if pending[0].Hash != "big" || pending[0].Size != 900 {
		t.Fatalf("expected the largest content first, got %+v", pending[0])
	}
	if pending[1].Hash != "dup" {
		t.Fatalf("second pending content = %+v", pending[1])
	}
}

// archive stores a bundle holding the given contents and returns its row id.
func archive(t *testing.T, c *Catalog, seq int64, id string, contents ...Content) int64 {
	t.Helper()
	ref, err := c.CreateBundle(&Bundle{
		Seq: seq, BundleID: id, KeyB64: "key", Compression: "gzip",
		ObjectKey: "bundles/" + id + ".arkiv",
	})
	if err != nil {
		t.Fatalf("CreateBundle: %v", err)
	}
	if err := c.RecordEntries(ref, contents); err != nil {
		t.Fatalf("RecordEntries: %v", err)
	}
	var total int64
	for _, ct := range contents {
		total += ct.Size
	}
	if err := c.MarkPacked(ref, "/staging/"+id, "checksum", int64(len(contents)), total, total+100); err != nil {
		t.Fatalf("MarkPacked: %v", err)
	}
	return ref
}

func TestPendingContentExcludesArchived(t *testing.T) {
	c := openTestCatalog(t)
	see(t, c, "/data/a.bin", 100, 1)
	setHash(t, c, "/data/a.bin", "ha", 100, 1)
	see(t, c, "/data/b.bin", 200, 1)
	setHash(t, c, "/data/b.bin", "hb", 200, 1)

	archive(t, c, 1, "bundle0001", Content{Hash: "ha", Path: "/data/a.bin", Size: 100})

	pending, err := c.PendingContent()
	if err != nil {
		t.Fatalf("PendingContent: %v", err)
	}
	if len(pending) != 1 || pending[0].Hash != "hb" {
		t.Fatalf("only the unarchived content should remain pending, got %+v", pending)
	}
}

func TestFindLocatesTheBundleHoldingAPartialName(t *testing.T) {
	c := openTestCatalog(t)
	see(t, c, "/home/me/Music/Radiohead/Creep.flac", 1000, 1)
	setHash(t, c, "/home/me/Music/Radiohead/Creep.flac", "h-creep", 1000, 1)
	see(t, c, "/home/me/Music/TLC/Creep.mp3", 500, 1)
	setHash(t, c, "/home/me/Music/TLC/Creep.mp3", "h-creep-mp3", 500, 1)
	see(t, c, "/home/me/Docs/taxes.pdf", 20, 1)
	setHash(t, c, "/home/me/Docs/taxes.pdf", "h-tax", 20, 1)

	archive(t, c, 1, "bundleaaaa",
		Content{Hash: "h-creep", Path: "/home/me/Music/Radiohead/Creep.flac", Size: 1000})
	archive(t, c, 2, "bundlebbbb",
		Content{Hash: "h-creep-mp3", Path: "/home/me/Music/TLC/Creep.mp3", Size: 500},
		Content{Hash: "h-tax", Path: "/home/me/Docs/taxes.pdf", Size: 20})

	// A partial, lower-case fragment of the file name is enough.
	matches, err := c.Find("creep", false, 0)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if len(matches) != 2 {
		t.Fatalf("got %d matches for %q, want 2: %+v", len(matches), "creep", matches)
	}
	byPath := map[string]Match{}
	for _, m := range matches {
		byPath[m.Path] = m
	}
	flac := byPath["/home/me/Music/Radiohead/Creep.flac"]
	if !flac.Archived || flac.BundleSeq != 1 || flac.BundleID != "bundleaaaa" {
		t.Fatalf("Creep.flac resolved to %+v, want bundle 1", flac)
	}
	if flac.ObjectKey != "bundles/bundleaaaa.arkiv" {
		t.Fatalf("object key = %q", flac.ObjectKey)
	}
	mp3 := byPath["/home/me/Music/TLC/Creep.mp3"]
	if mp3.BundleSeq != 2 {
		t.Fatalf("Creep.mp3 resolved to bundle %d, want 2", mp3.BundleSeq)
	}

	// Matching on a directory component of the path works too.
	byDir, err := c.Find("radiohead", false, 0)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if len(byDir) != 1 || byDir[0].BundleSeq != 1 {
		t.Fatalf("path-fragment search returned %+v", byDir)
	}

	// Glob syntax is honoured.
	globbed, err := c.Find("*.flac", false, 0)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if len(globbed) != 1 || globbed[0].Path != "/home/me/Music/Radiohead/Creep.flac" {
		t.Fatalf("glob search returned %+v", globbed)
	}
}

func TestFindReportsUnarchivedFiles(t *testing.T) {
	c := openTestCatalog(t)
	see(t, c, "/data/pending.txt", 10, 1)
	setHash(t, c, "/data/pending.txt", "hp", 10, 1)

	all, err := c.Find("pending", false, 0)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if len(all) != 1 || all[0].Archived {
		t.Fatalf("expected one unarchived match, got %+v", all)
	}

	archivedOnly, err := c.Find("pending", true, 0)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if len(archivedOnly) != 0 {
		t.Fatalf("archived-only search should skip it, got %+v", archivedOnly)
	}
}

func TestFindResolvesDeduplicatedCopies(t *testing.T) {
	c := openTestCatalog(t)
	// Same content under two names; only one copy is ever packed.
	see(t, c, "/data/original.iso", 700, 1)
	setHash(t, c, "/data/original.iso", "same", 700, 1)
	see(t, c, "/backup/copy-of-original.iso", 700, 1)
	setHash(t, c, "/backup/copy-of-original.iso", "same", 700, 1)

	archive(t, c, 1, "bundlecccc", Content{Hash: "same", Path: "/data/original.iso", Size: 700})

	matches, err := c.Find("copy-of-original", true, 0)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("got %d matches, want 1: %+v", len(matches), matches)
	}
	m := matches[0]
	if !m.Archived || m.BundleSeq != 1 {
		t.Fatalf("the duplicate should resolve to bundle 1, got %+v", m)
	}
	if m.ArchivedAs != "/data/original.iso" {
		t.Fatalf("ArchivedAs = %q, want the path that was actually packed", m.ArchivedAs)
	}
}

func TestFindBundlesGroupsMatches(t *testing.T) {
	c := openTestCatalog(t)
	for i, p := range []string{"/m/song-a.flac", "/m/song-b.flac", "/m/song-c.flac"} {
		see(t, c, p, int64(100+i), 1)
		setHash(t, c, p, "h"+p, int64(100+i), 1)
	}
	archive(t, c, 1, "bundle1111",
		Content{Hash: "h/m/song-a.flac", Path: "/m/song-a.flac", Size: 100},
		Content{Hash: "h/m/song-b.flac", Path: "/m/song-b.flac", Size: 101})
	archive(t, c, 2, "bundle2222",
		Content{Hash: "h/m/song-c.flac", Path: "/m/song-c.flac", Size: 102})

	hits, err := c.FindBundles("song")
	if err != nil {
		t.Fatalf("FindBundles: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("got %d bundles, want 2: %+v", len(hits), hits)
	}
	total := 0
	for _, h := range hits {
		if h.Bundle == nil {
			t.Fatal("bundle metadata missing")
		}
		total += len(h.Files)
	}
	if total != 3 {
		t.Fatalf("matched %d files across bundles, want 3", total)
	}
	if len(hits[0].Files) != 2 || hits[0].Bundle.Seq != 1 {
		t.Fatalf("first group = bundle %d with %d files", hits[0].Bundle.Seq, len(hits[0].Files))
	}
}

func TestBundleLifecycleAndLookup(t *testing.T) {
	c := openTestCatalog(t)
	seq, err := c.NextSeq()
	if err != nil {
		t.Fatalf("NextSeq: %v", err)
	}
	if seq != 1 {
		t.Fatalf("first seq = %d, want 1", seq)
	}

	ref := archive(t, c, seq, "bundledddd", Content{Hash: "h1", Path: "/a", Size: 10})

	b, err := c.BundleBySeq(1)
	if err != nil {
		t.Fatalf("BundleBySeq: %v", err)
	}
	if b.State != StatePacked || b.FileCount != 1 || b.PlainBytes != 10 {
		t.Fatalf("after packing: %+v", b)
	}

	if err := c.MarkUploaded(ref, "bundles/x.arkiv", "buck", "minio", ""); err != nil {
		t.Fatalf("MarkUploaded: %v", err)
	}
	b, err = c.BundleByID("bundledddd")
	if err != nil {
		t.Fatalf("BundleByID: %v", err)
	}
	if b.State != StateUploaded || b.Bucket != "buck" || b.Provider != "minio" {
		t.Fatalf("after upload: %+v", b)
	}

	next, err := c.NextSeq()
	if err != nil {
		t.Fatalf("NextSeq: %v", err)
	}
	if next != 2 {
		t.Fatalf("next seq = %d, want 2", next)
	}

	uploaded, err := c.BundlesInState(StateUploaded)
	if err != nil {
		t.Fatalf("BundlesInState: %v", err)
	}
	if len(uploaded) != 1 {
		t.Fatalf("got %d uploaded bundles, want 1", len(uploaded))
	}

	entries, err := c.BundleEntries(ref)
	if err != nil {
		t.Fatalf("BundleEntries: %v", err)
	}
	if len(entries) != 1 || entries[0].Path != "/a" {
		t.Fatalf("entries = %+v", entries)
	}

	if _, err := c.BundleBySeq(99); err != sql.ErrNoRows {
		t.Fatalf("expected ErrNoRows for a missing bundle, got %v", err)
	}
}

func TestStats(t *testing.T) {
	c := openTestCatalog(t)
	see(t, c, "/a.bin", 100, 1)
	setHash(t, c, "/a.bin", "ha", 100, 1)
	see(t, c, "/b.bin", 200, 1)
	setHash(t, c, "/b.bin", "hb", 200, 1)
	see(t, c, "/c.bin", 300, 1) // never hashed

	archive(t, c, 1, "bundle9999", Content{Hash: "ha", Path: "/a.bin", Size: 100})

	s, err := c.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if s.Files != 3 || s.FileBytes != 600 {
		t.Fatalf("files = %d, bytes = %d", s.Files, s.FileBytes)
	}
	if s.Hashed != 2 || s.UniqueContents != 2 {
		t.Fatalf("hashed = %d, unique = %d", s.Hashed, s.UniqueContents)
	}
	if s.ArchivedFiles != 1 || s.PendingFiles != 1 || s.PendingBytes != 200 {
		t.Fatalf("archived = %d, pending = %d/%d bytes", s.ArchivedFiles, s.PendingFiles, s.PendingBytes)
	}
	if s.Bundles != 1 || s.Uploaded != 0 {
		t.Fatalf("bundles = %d, uploaded = %d", s.Bundles, s.Uploaded)
	}
}

func TestBackupCopiesDatabase(t *testing.T) {
	c := openTestCatalog(t)
	see(t, c, "/a.bin", 1, 1)
	dst, err := c.Backup()
	if err != nil {
		t.Fatalf("Backup: %v", err)
	}
	if dst == "" {
		t.Fatal("expected a backup path")
	}
	reopened, err := Open(dst)
	if err != nil {
		t.Fatalf("reopening the backup: %v", err)
	}
	defer reopened.Close()
	row, err := reopened.Lookup("/a.bin")
	if err != nil || row == nil {
		t.Fatalf("backup should contain the row: %+v, %v", row, err)
	}
}

func TestLikePattern(t *testing.T) {
	cases := map[string]string{
		"creep":     "%creep%",
		"  Creep ":  "%creep%",
		"*.flac":    "%.flac",
		"song?.mp3": "song_.mp3",
		"":          "%",
		"100%":      `%100\%%`,
	}
	for in, want := range cases {
		if got := likePattern(in); got != want {
			t.Fatalf("likePattern(%q) = %q, want %q", in, got, want)
		}
	}
}
