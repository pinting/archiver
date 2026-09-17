package bundle

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"time"
)

// ManifestPath is the tar member holding the bundle manifest. It is always the
// first entry in the archive, so a bundle can be listed by reading only its
// first few kilobytes instead of streaming the whole object.
const ManifestPath = ".arkiv/manifest.json"

// ManifestEntry describes one archived file inside a bundle.
type ManifestEntry struct {
	Position int    `json:"position"`
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	Mode     uint32 `json:"mode"`
	ModTime  int64  `json:"mtime"`
	SHA256   string `json:"sha256"`
}

// Manifest is the self-describing index of a bundle. It makes a bundle
// restorable on its own: given the object and its key, the catalog database is
// not needed to find out what is inside.
type Manifest struct {
	BundleID    string          `json:"bundle_id"`
	CreatedAt   time.Time       `json:"created_at"`
	Compression string          `json:"compression"`
	TotalSize   int64           `json:"total_size"`
	Entries     []ManifestEntry `json:"entries"`
}

// Entry is one input to Pack. Open may be called more than once: Pack reads an
// entry a second time when it has to compute a hash that the caller did not
// supply.
type Entry struct {
	// Path is the logical name recorded in the bundle.
	Path    string
	Size    int64
	Mode    os.FileMode
	ModTime time.Time
	// SHA256 is the expected hex digest of the content. When set, Pack
	// verifies the content against it while streaming. When empty, Pack
	// computes it up front.
	SHA256 string
	// Open returns the entry's content. Required.
	Open func() (io.ReadCloser, error)
}

// FileEntry builds an Entry reading from a file on disk. logicalPath is the
// name stored inside the bundle; when empty, srcPath is used.
func FileEntry(srcPath, logicalPath string, info os.FileInfo, sha256hex string) Entry {
	if logicalPath == "" {
		logicalPath = srcPath
	}
	return Entry{
		Path:    logicalPath,
		Size:    info.Size(),
		Mode:    info.Mode().Perm(),
		ModTime: info.ModTime(),
		SHA256:  sha256hex,
		Open: func() (io.ReadCloser, error) {
			return os.Open(srcPath)
		},
	}
}

// MemEntry builds an Entry from an in-memory buffer. It exists so packing can
// be exercised without touching the filesystem.
func MemEntry(logicalPath string, data []byte) Entry {
	buf := data
	return Entry{
		Path:    logicalPath,
		Size:    int64(len(buf)),
		Mode:    0o644,
		ModTime: time.Unix(0, 0).UTC(),
		Open: func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(buf)), nil
		},
	}
}

// NewBundleID returns a random 128-bit bundle identifier as hex.
func NewBundleID() (string, [16]byte, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", raw, err
	}
	return hex.EncodeToString(raw[:]), raw, nil
}

func bundleIDBytes(id string) ([16]byte, error) {
	var raw [16]byte
	b, err := hex.DecodeString(id)
	if err != nil {
		return raw, fmt.Errorf("bundle: invalid bundle id %q: %w", id, err)
	}
	if len(b) != 16 {
		return raw, fmt.Errorf("bundle: bundle id must be 16 bytes, got %d", len(b))
	}
	copy(raw[:], b)
	return raw, nil
}
