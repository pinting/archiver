package bundle

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
)

// PackOptions controls how a bundle is produced.
type PackOptions struct {
	// Key is the AES-256 key. Required.
	Key []byte
	// BundleID is the hex identifier to stamp into the bundle. Generated when empty.
	BundleID string
	// ChunkSize is the plaintext size of an encrypted frame. DefaultChunkSize when 0.
	ChunkSize int
	// Compression enables gzip between the tar and the cipher.
	Compression bool
	// GzipLevel is a compress/gzip level. gzip.DefaultCompression when 0.
	GzipLevel int
	// SkipUnreadable drops entries that cannot be opened instead of failing
	// the whole bundle. Dropped entries are reported in PackResult.Skipped.
	SkipUnreadable bool
	// Now overrides the manifest timestamp. Used by tests.
	Now func() time.Time
}

// SkippedEntry records an input that did not make it into the bundle.
type SkippedEntry struct {
	Path string
	Err  string
}

// PackResult reports what a Pack call produced.
type PackResult struct {
	BundleID string
	Manifest Manifest
	// PlainBytes is the total size of the archived file content.
	PlainBytes int64
	// CipherBytes is the number of bytes written to the output writer.
	CipherBytes int64
	// Checksum is the SHA-256 of the produced bundle stream, hex encoded.
	// It is what gets uploaded and verified against object storage.
	Checksum string
	Skipped  []SkippedEntry
}

type countingHashWriter struct {
	w io.Writer
	h interface {
		io.Writer
		Sum([]byte) []byte
	}
	n int64
}

func (c *countingHashWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if n > 0 {
		c.h.Write(p[:n])
		c.n += int64(n)
	}
	return n, err
}

// Pack writes entries into a single encrypted (and optionally gzipped) bundle
// stream on w. It never buffers the whole bundle: content is streamed straight
// through tar, gzip and the AEAD framing.
//
// Unpack is the exact inverse of this function.
func Pack(w io.Writer, entries []Entry, opts PackOptions) (*PackResult, error) {
	if len(opts.Key) != KeySize {
		return nil, fmt.Errorf("bundle: key must be %d bytes, got %d", KeySize, len(opts.Key))
	}
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}

	bundleID := opts.BundleID
	var idRaw [16]byte
	var err error
	if bundleID == "" {
		bundleID, idRaw, err = NewBundleID()
		if err != nil {
			return nil, err
		}
	} else if idRaw, err = bundleIDBytes(bundleID); err != nil {
		return nil, err
	}

	// Phase 1: resolve the manifest. Entries whose digest the caller already
	// knows (the catalog usually does) are not re-read here; the rest are
	// hashed now so the manifest can be the first member of the archive.
	result := &PackResult{BundleID: bundleID}
	manifest := Manifest{
		BundleID:    bundleID,
		CreatedAt:   now().UTC(),
		Compression: "none",
	}
	if opts.Compression {
		manifest.Compression = "gzip"
	}

	usable := make([]Entry, 0, len(entries))
	for _, e := range entries {
		if e.Open == nil {
			return nil, fmt.Errorf("bundle: entry %q has no Open function", e.Path)
		}
		digest := e.SHA256
		var probeErr error
		if digest == "" {
			digest, probeErr = hashEntry(e)
		} else {
			probeErr = probeEntry(e)
		}
		if probeErr != nil {
			if opts.SkipUnreadable {
				result.Skipped = append(result.Skipped, SkippedEntry{Path: e.Path, Err: probeErr.Error()})
				continue
			}
			return nil, fmt.Errorf("bundle: cannot read %q: %w", e.Path, probeErr)
		}
		e.SHA256 = digest
		mode := uint32(e.Mode.Perm())
		if mode == 0 {
			mode = 0o644
		}
		manifest.Entries = append(manifest.Entries, ManifestEntry{
			Position: len(usable),
			Path:     e.Path,
			Size:     e.Size,
			Mode:     mode,
			ModTime:  e.ModTime.Unix(),
			SHA256:   digest,
		})
		manifest.TotalSize += e.Size
		usable = append(usable, e)
	}

	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}

	// Phase 2: stream. tar -> gzip -> AES-256-GCM frames -> sha256 -> w.
	sink := &countingHashWriter{w: w, h: sha256.New()}
	enc, err := newEncWriter(sink, opts.Key, opts.ChunkSize, opts.Compression, idRaw)
	if err != nil {
		return nil, err
	}

	var tarTarget io.Writer = enc
	var gz *gzip.Writer
	if opts.Compression {
		level := opts.GzipLevel
		if level == 0 {
			level = gzip.DefaultCompression
		}
		gz, err = gzip.NewWriterLevel(enc, level)
		if err != nil {
			return nil, err
		}
		tarTarget = gz
	}
	tw := tar.NewWriter(tarTarget)

	if err := writeTarFile(tw, ManifestPath, int64(len(manifestJSON)), 0o600, manifest.CreatedAt, manifestJSON); err != nil {
		return nil, err
	}

	for i, e := range usable {
		me := manifest.Entries[i]
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     e.Path,
			Size:     e.Size,
			Mode:     int64(me.Mode),
			ModTime:  e.ModTime,
			Format:   tar.FormatPAX,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, fmt.Errorf("bundle: tar header for %q: %w", e.Path, err)
		}
		written, digest, err := copyEntry(tw, e)
		if err != nil {
			return nil, fmt.Errorf("bundle: packing %q: %w", e.Path, err)
		}
		if written != e.Size {
			return nil, fmt.Errorf("bundle: %q changed size during packing (expected %d, read %d)", e.Path, e.Size, written)
		}
		if digest != me.SHA256 {
			return nil, fmt.Errorf("bundle: %q changed content during packing (expected %s, got %s)", e.Path, me.SHA256, digest)
		}
		result.PlainBytes += written
	}

	if err := tw.Close(); err != nil {
		return nil, err
	}
	if gz != nil {
		if err := gz.Close(); err != nil {
			return nil, err
		}
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}

	result.Manifest = manifest
	result.CipherBytes = sink.n
	result.Checksum = hex.EncodeToString(sink.h.Sum(nil))
	return result, nil
}

func writeTarFile(tw *tar.Writer, name string, size int64, mode int64, mod time.Time, data []byte) error {
	hdr := &tar.Header{
		Typeflag: tar.TypeReg,
		Name:     name,
		Size:     size,
		Mode:     mode,
		ModTime:  mod,
		Format:   tar.FormatPAX,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

// copyEntry streams one entry into w while computing its digest.
func copyEntry(w io.Writer, e Entry) (int64, string, error) {
	rc, err := e.Open()
	if err != nil {
		return 0, "", err
	}
	defer rc.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), rc)
	if err != nil {
		return n, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func hashEntry(e Entry) (string, error) {
	rc, err := e.Open()
	if err != nil {
		return "", err
	}
	defer rc.Close()
	h := sha256.New()
	if _, err := io.Copy(h, rc); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// probeEntry confirms an entry is readable without reading it end to end, so
// SkipUnreadable can drop vanished or permission-denied files before the
// manifest is written.
func probeEntry(e Entry) error {
	rc, err := e.Open()
	if err != nil {
		return err
	}
	return rc.Close()
}

// NormalizePath strips a leading separator and any drive-style prefix so that
// absolute source paths become bundle-relative names on extraction.
func NormalizePath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	return strings.TrimLeft(p, "/")
}
