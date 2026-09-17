package bundle

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testKey(t *testing.T) []byte {
	t.Helper()
	k, err := NewKey()
	if err != nil {
		t.Fatalf("NewKey: %v", err)
	}
	return k
}

func randomBytes(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return b
}

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// sampleEntries returns a fixed set of in-memory entries plus the expected
// contents keyed by archived path.
func sampleEntries(t *testing.T) ([]Entry, map[string][]byte) {
	t.Helper()
	want := map[string][]byte{
		"docs/readme.txt":   []byte("hello arkiv\n"),
		"docs/empty.bin":    {},
		"data/random.bin":   randomBytes(t, 3*DefaultChunkSize+1234), // spans several frames
		"data/compress.txt": bytes.Repeat([]byte("abcdefgh"), 200000),
	}
	entries := make([]Entry, 0, len(want))
	for _, p := range []string{"docs/readme.txt", "docs/empty.bin", "data/random.bin", "data/compress.txt"} {
		entries = append(entries, MemEntry(p, want[p]))
	}
	return entries, want
}

func packToBuffer(t *testing.T, entries []Entry, opts PackOptions) (*bytes.Buffer, *PackResult) {
	t.Helper()
	var buf bytes.Buffer
	res, err := Pack(&buf, entries, opts)
	if err != nil {
		t.Fatalf("Pack: %v", err)
	}
	return &buf, res
}

func TestPackUnpackRoundTripInMemory(t *testing.T) {
	for _, tc := range []struct {
		name     string
		compress bool
	}{
		{"gzip", true},
		{"store", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := testKey(t)
			entries, want := sampleEntries(t)

			buf, res := packToBuffer(t, entries, PackOptions{Key: key, Compression: tc.compress})

			if res.BundleID == "" {
				t.Fatal("expected a generated bundle id")
			}
			if got, wantN := len(res.Manifest.Entries), len(entries); got != wantN {
				t.Fatalf("manifest entries = %d, want %d", got, wantN)
			}
			if res.CipherBytes != int64(buf.Len()) {
				t.Fatalf("CipherBytes = %d, buffer = %d", res.CipherBytes, buf.Len())
			}
			if got := sum(buf.Bytes()); got != res.Checksum {
				t.Fatalf("Checksum = %s, want %s", res.Checksum, got)
			}
			wantCompression := "none"
			if tc.compress {
				wantCompression = "gzip"
			}
			if res.Manifest.Compression != wantCompression {
				t.Fatalf("Compression = %q, want %q", res.Manifest.Compression, wantCompression)
			}

			sink := NewMemorySink()
			out, err := Unpack(bytes.NewReader(buf.Bytes()), sink, UnpackOptions{Key: key})
			if err != nil {
				t.Fatalf("Unpack: %v", err)
			}
			if len(out.Restored) != len(entries) {
				t.Fatalf("restored %d entries, want %d", len(out.Restored), len(entries))
			}
			if out.Manifest.BundleID != res.BundleID {
				t.Fatalf("bundle id round trip: %q vs %q", out.Manifest.BundleID, res.BundleID)
			}
			if len(sink.Files) != len(want) {
				t.Fatalf("sink holds %d files, want %d", len(sink.Files), len(want))
			}
			for path, expected := range want {
				got, ok := sink.Files[path]
				if !ok {
					t.Fatalf("missing %q in sink (have %v)", path, sink.Paths())
				}
				if !bytes.Equal(got, expected) {
					t.Fatalf("%q: content mismatch (%d vs %d bytes)", path, len(got), len(expected))
				}
			}
			// The manifest digests must match the real content.
			for _, me := range out.Manifest.Entries {
				if me.SHA256 != sum(want[me.Path]) {
					t.Fatalf("%q: manifest digest %s does not match content", me.Path, me.SHA256)
				}
				if me.Size != int64(len(want[me.Path])) {
					t.Fatalf("%q: manifest size %d, want %d", me.Path, me.Size, len(want[me.Path]))
				}
			}
		})
	}
}

func TestPackEmptyBundleRoundTrips(t *testing.T) {
	key := testKey(t)
	buf, res := packToBuffer(t, nil, PackOptions{Key: key, Compression: true})
	if len(res.Manifest.Entries) != 0 {
		t.Fatalf("expected empty manifest, got %d entries", len(res.Manifest.Entries))
	}
	sink := NewMemorySink()
	out, err := Unpack(bytes.NewReader(buf.Bytes()), sink, UnpackOptions{Key: key})
	if err != nil {
		t.Fatalf("Unpack: %v", err)
	}
	if len(out.Restored) != 0 || len(sink.Files) != 0 {
		t.Fatalf("expected nothing restored, got %d", len(out.Restored))
	}
}

func TestGzipCompressesCompressibleData(t *testing.T) {
	key := testKey(t)
	entries := []Entry{MemEntry("zeros.bin", make([]byte, 4*1024*1024))}

	gzBuf, _ := packToBuffer(t, entries, PackOptions{Key: key, Compression: true})
	rawBuf, _ := packToBuffer(t, entries, PackOptions{Key: key, Compression: false})

	if gzBuf.Len() >= rawBuf.Len()/10 {
		t.Fatalf("gzip bundle (%d bytes) should be far smaller than stored bundle (%d bytes)", gzBuf.Len(), rawBuf.Len())
	}
	// And it must still round trip.
	sink := NewMemorySink()
	if _, err := Unpack(bytes.NewReader(gzBuf.Bytes()), sink, UnpackOptions{Key: key}); err != nil {
		t.Fatalf("Unpack: %v", err)
	}
	if len(sink.Files["zeros.bin"]) != 4*1024*1024 {
		t.Fatalf("restored %d bytes", len(sink.Files["zeros.bin"]))
	}
}

func TestUnpackWithWrongKeyFails(t *testing.T) {
	key := testKey(t)
	other := testKey(t)
	entries, _ := sampleEntries(t)
	buf, _ := packToBuffer(t, entries, PackOptions{Key: key, Compression: true})

	_, err := Unpack(bytes.NewReader(buf.Bytes()), NewMemorySink(), UnpackOptions{Key: other})
	if !errors.Is(err, ErrAuth) {
		t.Fatalf("expected ErrAuth, got %v", err)
	}
}

func TestUnpackDetectsTampering(t *testing.T) {
	key := testKey(t)
	buf, _ := packToBuffer(t, []Entry{MemEntry("a.txt", randomBytes(t, 64*1024))}, PackOptions{Key: key})

	raw := buf.Bytes()
	// Flip a bit well past the cleartext header, inside the first frame.
	victim := headerSize + 16
	raw[victim] ^= 0x01

	_, err := Unpack(bytes.NewReader(raw), NewMemorySink(), UnpackOptions{Key: key})
	if !errors.Is(err, ErrAuth) {
		t.Fatalf("expected ErrAuth on tampered bundle, got %v", err)
	}
}

func TestUnpackDetectsTruncation(t *testing.T) {
	key := testKey(t)
	// Several frames, so cutting the tail still leaves valid leading frames.
	buf, _ := packToBuffer(t, []Entry{MemEntry("big.bin", randomBytes(t, 3*DefaultChunkSize))}, PackOptions{Key: key})

	raw := buf.Bytes()
	truncated := raw[:len(raw)-4096]

	_, err := Unpack(bytes.NewReader(truncated), NewMemorySink(), UnpackOptions{Key: key})
	if err == nil {
		t.Fatal("expected an error on a truncated bundle")
	}
	if !errors.Is(err, ErrTruncated) && !strings.Contains(err.Error(), "unexpected EOF") {
		t.Fatalf("expected truncation to be detected, got %v", err)
	}
}

func TestUnpackRejectsForeignStream(t *testing.T) {
	_, err := Unpack(bytes.NewReader([]byte("this is definitely not a bundle")), NewMemorySink(), UnpackOptions{Key: testKey(t)})
	if !errors.Is(err, ErrBadMagic) {
		t.Fatalf("expected ErrBadMagic, got %v", err)
	}
}

func TestSameContentProducesDifferentCiphertext(t *testing.T) {
	key := testKey(t)
	entries := []Entry{MemEntry("a.txt", []byte("same bytes every time"))}
	a, resA := packToBuffer(t, entries, PackOptions{Key: key})
	b, resB := packToBuffer(t, entries, PackOptions{Key: key})

	if bytes.Equal(a.Bytes(), b.Bytes()) {
		t.Fatal("two bundles of identical content must not be byte-identical (nonce reuse)")
	}
	if resA.Checksum == resB.Checksum {
		t.Fatal("checksums should differ between bundles")
	}
	if resA.Manifest.Entries[0].SHA256 != resB.Manifest.Entries[0].SHA256 {
		t.Fatal("content digests should be stable across bundles")
	}
}

func TestReadManifestDoesNotNeedWholeStream(t *testing.T) {
	key := testKey(t)
	entries, _ := sampleEntries(t)
	buf, res := packToBuffer(t, entries, PackOptions{Key: key, Compression: true})

	m, err := ReadManifest(bytes.NewReader(buf.Bytes()), key)
	if err != nil {
		t.Fatalf("ReadManifest: %v", err)
	}
	if m.BundleID != res.BundleID {
		t.Fatalf("bundle id = %q, want %q", m.BundleID, res.BundleID)
	}
	if len(m.Entries) != len(entries) {
		t.Fatalf("manifest lists %d entries, want %d", len(m.Entries), len(entries))
	}
}

func TestUnpackFilterExtractsSubset(t *testing.T) {
	key := testKey(t)
	entries, want := sampleEntries(t)
	buf, _ := packToBuffer(t, entries, PackOptions{Key: key, Compression: true})

	sink := NewMemorySink()
	out, err := Unpack(bytes.NewReader(buf.Bytes()), sink, UnpackOptions{
		Key:    key,
		Filter: func(e ManifestEntry) bool { return strings.HasPrefix(e.Path, "docs/") },
	})
	if err != nil {
		t.Fatalf("Unpack: %v", err)
	}
	if len(out.Restored) != 2 {
		t.Fatalf("restored %d entries, want 2", len(out.Restored))
	}
	if _, ok := sink.Files["data/random.bin"]; ok {
		t.Fatal("filtered-out entry was written to the sink")
	}
	if !bytes.Equal(sink.Files["docs/readme.txt"], want["docs/readme.txt"]) {
		t.Fatal("filtered extraction produced wrong content")
	}
}

func TestPackVerifiesCallerSuppliedDigest(t *testing.T) {
	key := testKey(t)
	e := MemEntry("a.txt", []byte("real content"))
	e.SHA256 = sum([]byte("a different thing"))

	_, err := Pack(io.Discard, []Entry{e}, PackOptions{Key: key})
	if err == nil || !strings.Contains(err.Error(), "changed content") {
		t.Fatalf("expected a content mismatch error, got %v", err)
	}
}

func TestPackSkipUnreadable(t *testing.T) {
	key := testKey(t)
	broken := Entry{
		Path: "gone.txt",
		Size: 5,
		Open: func() (io.ReadCloser, error) { return nil, fmt.Errorf("no such file") },
	}
	good := MemEntry("kept.txt", []byte("kept"))

	t.Run("skip", func(t *testing.T) {
		buf, res := packToBuffer(t, []Entry{broken, good}, PackOptions{Key: key, SkipUnreadable: true})
		if len(res.Skipped) != 1 || res.Skipped[0].Path != "gone.txt" {
			t.Fatalf("expected gone.txt to be skipped, got %+v", res.Skipped)
		}
		sink := NewMemorySink()
		if _, err := Unpack(bytes.NewReader(buf.Bytes()), sink, UnpackOptions{Key: key}); err != nil {
			t.Fatalf("Unpack: %v", err)
		}
		if len(sink.Files) != 1 || string(sink.Files["kept.txt"]) != "kept" {
			t.Fatalf("unexpected sink contents: %v", sink.Paths())
		}
	})

	t.Run("fail", func(t *testing.T) {
		if _, err := Pack(io.Discard, []Entry{broken}, PackOptions{Key: key}); err == nil {
			t.Fatal("expected Pack to fail on an unreadable entry")
		}
	})
}

func TestVerifyStreamsWithoutWriting(t *testing.T) {
	key := testKey(t)
	entries, _ := sampleEntries(t)
	buf, _ := packToBuffer(t, entries, PackOptions{Key: key, Compression: true})

	res, err := Verify(bytes.NewReader(buf.Bytes()), key)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if len(res.Restored) != len(entries) {
		t.Fatalf("verified %d entries, want %d", len(res.Restored), len(entries))
	}
}

func TestDirSinkRefusesPathEscape(t *testing.T) {
	root := t.TempDir()
	sink := &DirSink{Root: root}
	err := sink.Put(ManifestEntry{Path: "../../etc/passwd", Size: 0, Mode: 0o644}, bytes.NewReader(nil))
	if err == nil || !strings.Contains(err.Error(), "escapes") {
		t.Fatalf("expected an escape error, got %v", err)
	}
}

func TestDirSinkStripsAbsolutePaths(t *testing.T) {
	root := t.TempDir()
	sink, err := NewDirSink(root)
	if err != nil {
		t.Fatalf("NewDirSink: %v", err)
	}
	if err := sink.Put(ManifestEntry{Path: "/home/pinting/Music/song.flac", Size: 4, Mode: 0o644}, strings.NewReader("data")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "home/pinting/Music/song.flac"))
	if err != nil {
		t.Fatalf("expected the absolute path to become relative: %v", err)
	}
	if string(got) != "data" {
		t.Fatalf("content = %q", got)
	}
}

// TestRoundTripThroughTempDirectory is the filesystem-backed counterpart of the
// in-memory tests: real files are read from disk, packed into a bundle file in
// the system temp directory, then unpacked into a second directory and compared
// byte for byte.
func TestRoundTripThroughTempDirectory(t *testing.T) {
	tmp, err := os.MkdirTemp("", "arkiv-fs-roundtrip-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(tmp) })
	t.Logf("using temp directory %s", tmp)

	srcDir := filepath.Join(tmp, "src")
	outDir := filepath.Join(tmp, "out")
	bundlePath := filepath.Join(tmp, "test.arkiv")

	// Build a small tree on disk, including a file larger than one frame.
	files := map[string][]byte{
		"notes/todo.md":        []byte("- pack\n- unpack\n"),
		"music/track01.flac":   randomBytes(t, DefaultChunkSize+7777),
		"music/cover.jpg":      randomBytes(t, 40*1024),
		"logs/empty.log":       {},
		"logs/repeated.txt":    bytes.Repeat([]byte("log line\n"), 50000),
		"deep/a/b/c/thing.bin": randomBytes(t, 1024),
	}
	modTime := time.Unix(1700000000, 0)
	for rel, data := range files {
		full := filepath.Join(srcDir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(full, data, 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		if err := os.Chtimes(full, modTime, modTime); err != nil {
			t.Fatalf("Chtimes: %v", err)
		}
	}

	// Collect them as entries, using paths relative to srcDir inside the bundle.
	var entries []Entry
	err = filepath.Walk(srcDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		entries = append(entries, FileEntry(path, rel, info, ""))
		return nil
	})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if len(entries) != len(files) {
		t.Fatalf("collected %d entries, want %d", len(entries), len(files))
	}

	key := testKey(t)

	// Pack straight to a file on disk.
	out, err := os.Create(bundlePath)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	res, err := Pack(out, entries, PackOptions{Key: key, Compression: true})
	if err != nil {
		out.Close()
		t.Fatalf("Pack: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	info, err := os.Stat(bundlePath)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Size() != res.CipherBytes {
		t.Fatalf("bundle on disk is %d bytes, Pack reported %d", info.Size(), res.CipherBytes)
	}

	// The reported checksum must match the file actually written.
	f, err := os.Open(bundlePath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	f.Close()
	if got := hex.EncodeToString(h.Sum(nil)); got != res.Checksum {
		t.Fatalf("on-disk checksum %s != reported %s", got, res.Checksum)
	}

	// Unpack the file back into a fresh directory.
	in, err := os.Open(bundlePath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer in.Close()
	sink, err := NewDirSink(outDir)
	if err != nil {
		t.Fatalf("NewDirSink: %v", err)
	}
	unpacked, err := Unpack(in, sink, UnpackOptions{Key: key})
	if err != nil {
		t.Fatalf("Unpack: %v", err)
	}
	if len(unpacked.Restored) != len(files) {
		t.Fatalf("restored %d files, want %d", len(unpacked.Restored), len(files))
	}

	for rel, want := range files {
		got, err := os.ReadFile(filepath.Join(outDir, rel))
		if err != nil {
			t.Fatalf("reading restored %q: %v", rel, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%q: restored content differs (%d vs %d bytes)", rel, len(got), len(want))
		}
		st, err := os.Stat(filepath.Join(outDir, rel))
		if err != nil {
			t.Fatalf("Stat restored %q: %v", rel, err)
		}
		if st.ModTime().Unix() != modTime.Unix() {
			t.Fatalf("%q: modtime %v, want %v", rel, st.ModTime(), modTime)
		}
	}
}
