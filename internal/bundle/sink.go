package bundle

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// MemorySink collects extracted files in memory. Tests use it to exercise the
// full pack/unpack path without touching the filesystem.
type MemorySink struct {
	mu    sync.Mutex
	Files map[string][]byte
}

// NewMemorySink returns an empty in-memory sink.
func NewMemorySink() *MemorySink {
	return &MemorySink{Files: make(map[string][]byte)}
}

// Put implements Sink.
func (m *MemorySink) Put(entry ManifestEntry, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Files[entry.Path] = data
	return nil
}

// Paths returns the collected paths in sorted order.
func (m *MemorySink) Paths() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]string, 0, len(m.Files))
	for p := range m.Files {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// DirSink writes extracted files under a directory on disk, recreating the
// archived directory structure.
type DirSink struct {
	Root string
	// Flatten writes every entry into Root using only its base name.
	Flatten bool
	// RestoreModTime applies the archived modification time to the new file.
	RestoreModTime bool
	// Overwrite allows replacing files that already exist under Root.
	Overwrite bool
}

// NewDirSink returns a DirSink rooted at dir, creating the directory.
func NewDirSink(dir string) (*DirSink, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &DirSink{Root: dir, RestoreModTime: true, Overwrite: true}, nil
}

// Put implements Sink.
func (d *DirSink) Put(entry ManifestEntry, r io.Reader) error {
	rel, err := d.target(entry.Path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(rel), 0o755); err != nil {
		return err
	}
	flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if !d.Overwrite {
		flags = os.O_CREATE | os.O_WRONLY | os.O_EXCL
	}
	mode := os.FileMode(entry.Mode).Perm()
	if mode == 0 {
		mode = 0o644
	}
	f, err := os.OpenFile(rel, flags, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if d.RestoreModTime && entry.ModTime > 0 {
		mt := time.Unix(entry.ModTime, 0)
		if err := os.Chtimes(rel, mt, mt); err != nil {
			return err
		}
	}
	return nil
}

// target resolves an archived path to a location under Root, refusing any path
// that would escape it.
func (d *DirSink) target(archived string) (string, error) {
	name := NormalizePath(archived)
	if d.Flatten {
		name = filepath.Base(name)
	}
	clean := filepath.Clean(filepath.Join(d.Root, name))
	root := filepath.Clean(d.Root)
	if clean != root && !strings.HasPrefix(clean, root+string(os.PathSeparator)) {
		return "", fmt.Errorf("bundle: entry %q escapes the output directory", archived)
	}
	return clean, nil
}
