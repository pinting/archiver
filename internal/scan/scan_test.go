package scan

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"arkiv/internal/catalog"
)

func newCatalog(t *testing.T) *catalog.Catalog {
	t.Helper()
	c, err := catalog.Open(filepath.Join(t.TempDir(), "scan.db"))
	if err != nil {
		t.Fatalf("catalog.Open: %v", err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func TestScanListsThenHashes(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a.txt"), "alpha")
	write(t, filepath.Join(root, "sub/b.txt"), "beta")
	write(t, filepath.Join(root, "sub/deep/c.txt"), "gamma")

	cat := newCatalog(t)
	res, err := Run(cat, Options{Roots: []string{root}, Workers: 4})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Seen != 3 || res.Hashed != 3 || res.Reused != 0 {
		t.Fatalf("first scan: seen=%d hashed=%d reused=%d", res.Seen, res.Hashed, res.Reused)
	}

	row, err := cat.Lookup(filepath.Join(root, "a.txt"))
	if err != nil || row == nil {
		t.Fatalf("Lookup: %+v, %v", row, err)
	}
	want, err := HashFile(filepath.Join(root, "a.txt"))
	if err != nil {
		t.Fatalf("HashFile: %v", err)
	}
	if row.Hash != want {
		t.Fatalf("stored hash %q, want %q", row.Hash, want)
	}
}

func TestScanSkipsRehashingUnchangedFiles(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a.txt"), "alpha")
	write(t, filepath.Join(root, "b.txt"), "beta")

	cat := newCatalog(t)
	if _, err := Run(cat, Options{Roots: []string{root}, Workers: 2}); err != nil {
		t.Fatalf("first Run: %v", err)
	}

	// Nothing changed on disk, so the second pass must read no file content.
	second, err := Run(cat, Options{Roots: []string{root}, Workers: 2})
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if second.Hashed != 0 {
		t.Fatalf("second scan rehashed %d files; size and mtime were unchanged", second.Hashed)
	}
	if second.Reused != 2 {
		t.Fatalf("second scan reused %d hashes, want 2", second.Reused)
	}
	if second.HashedBytes != 0 {
		t.Fatalf("second scan read %d bytes for hashing, want 0", second.HashedBytes)
	}
}

func TestScanRehashesChangedFiles(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "a.txt")
	write(t, target, "alpha")
	write(t, filepath.Join(root, "b.txt"), "beta")

	cat := newCatalog(t)
	if _, err := Run(cat, Options{Roots: []string{root}, Workers: 2}); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	before, _ := cat.Lookup(target)

	// Change the content and push the mtime forward.
	write(t, target, "alpha changed")
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(target, future, future); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	res, err := Run(cat, Options{Roots: []string{root}, Workers: 2})
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if res.Hashed != 1 {
		t.Fatalf("expected exactly the changed file to be rehashed, got %d", res.Hashed)
	}
	if res.Reused != 1 {
		t.Fatalf("expected the untouched file's hash to be reused, got %d", res.Reused)
	}
	after, _ := cat.Lookup(target)
	if after.Hash == before.Hash {
		t.Fatal("the changed file kept its old digest")
	}
}

func TestScanRehashesWhenOnlySizeChanges(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "a.txt")
	write(t, target, "alpha")

	cat := newCatalog(t)
	if _, err := Run(cat, Options{Roots: []string{root}, Workers: 1}); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	st, err := os.Stat(target)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	original := st.ModTime()

	// Rewrite with different content but restore the original mtime, so only
	// the size betrays the change.
	write(t, target, "alpha plus more")
	if err := os.Chtimes(target, original, original); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	res, err := Run(cat, Options{Roots: []string{root}, Workers: 1})
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if res.Hashed != 1 {
		t.Fatalf("a size change must trigger a rehash, got %d", res.Hashed)
	}
}

func TestScanHonoursExclusions(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "keep.txt"), "keep")
	write(t, filepath.Join(root, "skip.tmp"), "skip")
	write(t, filepath.Join(root, ".git/config"), "git")
	write(t, filepath.Join(root, "small.bin"), "x")

	cat := newCatalog(t)
	res, err := Run(cat, Options{
		Roots:       []string{root},
		Exclude:     []string{"*.tmp", ".git/"},
		MinFileSize: 2,
		Workers:     2,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Seen != 1 {
		t.Fatalf("saw %d files, want 1 (keep.txt only)", res.Seen)
	}
	if row, _ := cat.Lookup(filepath.Join(root, "skip.tmp")); row != nil {
		t.Fatal("an excluded file was catalogued")
	}
	if row, _ := cat.Lookup(filepath.Join(root, ".git/config")); row != nil {
		t.Fatal("an excluded directory was descended into")
	}
	if row, _ := cat.Lookup(filepath.Join(root, "small.bin")); row != nil {
		t.Fatal("a file under min_file_size was catalogued")
	}
}

func TestScanKeepsVanishedFiles(t *testing.T) {
	root := t.TempDir()
	gone := filepath.Join(root, "gone.txt")
	write(t, gone, "here for now")
	write(t, filepath.Join(root, "stays.txt"), "stays")

	cat := newCatalog(t)
	if _, err := Run(cat, Options{Roots: []string{root}, Workers: 1}); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	if err := os.Remove(gone); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	res, err := Run(cat, Options{Roots: []string{root}, Workers: 1})
	if err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if res.Seen != 1 {
		t.Fatalf("saw %d files, want 1", res.Seen)
	}
	row, err := cat.Lookup(gone)
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if row == nil || row.Hash == "" {
		t.Fatalf("a deleted file must keep its catalog row and digest, got %+v", row)
	}
}

func TestScanCountsUnreadableFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: permission bits do not apply")
	}
	root := t.TempDir()
	locked := filepath.Join(root, "locked.txt")
	write(t, locked, "secret")
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o644) })

	cat := newCatalog(t)
	res, err := Run(cat, Options{Roots: []string{root}, Workers: 1})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Errors != 1 {
		t.Fatalf("errors = %d, want 1", res.Errors)
	}
	if res.Hashed != 0 {
		t.Fatalf("hashed = %d, want 0", res.Hashed)
	}
	// The path is still recorded, just without a digest.
	row, _ := cat.Lookup(locked)
	if row == nil || row.Hash != "" {
		t.Fatalf("expected a hashless row, got %+v", row)
	}
}

func TestScanMultipleRoots(t *testing.T) {
	rootA := t.TempDir()
	rootB := t.TempDir()
	write(t, filepath.Join(rootA, "a.txt"), "a")
	write(t, filepath.Join(rootB, "b.txt"), "b")

	cat := newCatalog(t)
	res, err := Run(cat, Options{Roots: []string{rootA, rootB}, Workers: 2})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if res.Seen != 2 || res.Hashed != 2 {
		t.Fatalf("seen=%d hashed=%d, want 2/2", res.Seen, res.Hashed)
	}
}
