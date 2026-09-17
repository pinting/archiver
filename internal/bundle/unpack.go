package bundle

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Sink receives files as they are extracted from a bundle. Implementations
// decide where the bytes land: an in-memory map, a directory on disk, a
// verification black hole.
type Sink interface {
	// Put consumes exactly one entry. r yields the entry's content.
	Put(entry ManifestEntry, r io.Reader) error
}

// SinkFunc adapts a function to the Sink interface.
type SinkFunc func(entry ManifestEntry, r io.Reader) error

// Put implements Sink.
func (f SinkFunc) Put(entry ManifestEntry, r io.Reader) error { return f(entry, r) }

// UnpackOptions controls extraction.
type UnpackOptions struct {
	// Key is the AES-256 key the bundle was packed with. Required.
	Key []byte
	// SkipVerify disables per-file SHA-256 verification against the manifest.
	SkipVerify bool
	// Filter selects which entries to extract. All entries when nil.
	// Entries that are filtered out are still streamed past, but discarded.
	Filter func(ManifestEntry) bool
}

// UnpackResult reports what an Unpack call produced.
type UnpackResult struct {
	Manifest Manifest
	Restored []ManifestEntry
	Bytes    int64
}

// openStream peels the cipher and (optional) gzip layers off r, returning the
// tar-level reader plus the parsed container header.
func openStream(r io.Reader, key []byte) (io.Reader, *header, func(), error) {
	dec, err := newDecReader(r, key)
	if err != nil {
		return nil, nil, nil, err
	}
	closeFn := func() {}
	var stream io.Reader = dec
	if dec.hdr.gzip() {
		gz, err := gzip.NewReader(dec)
		if err != nil {
			// A bad key usually surfaces here as an auth failure from the
			// frame below; surface that instead of a confusing gzip error.
			if errors.Is(err, ErrAuth) || errors.Is(dec.err, ErrAuth) {
				return nil, nil, nil, ErrAuth
			}
			return nil, nil, nil, fmt.Errorf("bundle: gzip: %w", err)
		}
		stream = gz
		closeFn = func() { gz.Close() }
	}
	return stream, dec.hdr, closeFn, nil
}

func readManifestFrom(tr *tar.Reader) (*Manifest, error) {
	hdr, err := tr.Next()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("bundle: empty archive, manifest missing")
		}
		return nil, err
	}
	if hdr.Name != ManifestPath {
		return nil, fmt.Errorf("bundle: expected %s as first member, got %q", ManifestPath, hdr.Name)
	}
	raw, err := io.ReadAll(tr)
	if err != nil {
		return nil, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("bundle: malformed manifest: %w", err)
	}
	return &m, nil
}

// ReadManifest returns a bundle's manifest without extracting anything. Only
// the head of the stream is consumed, so it is cheap over the network.
func ReadManifest(r io.Reader, key []byte) (*Manifest, error) {
	stream, _, closeFn, err := openStream(r, key)
	if err != nil {
		return nil, err
	}
	defer closeFn()
	return readManifestFrom(tar.NewReader(stream))
}

// Unpack reverses Pack: it decrypts, decompresses and untars the stream,
// handing each file to sink and verifying it against the bundle manifest.
func Unpack(r io.Reader, sink Sink, opts UnpackOptions) (*UnpackResult, error) {
	if len(opts.Key) != KeySize {
		return nil, fmt.Errorf("bundle: key must be %d bytes, got %d", KeySize, len(opts.Key))
	}
	stream, _, closeFn, err := openStream(r, opts.Key)
	if err != nil {
		return nil, err
	}
	defer closeFn()

	tr := tar.NewReader(stream)
	manifest, err := readManifestFrom(tr)
	if err != nil {
		return nil, err
	}
	res := &UnpackResult{Manifest: *manifest}

	index := 0
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("bundle: reading archive: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		if index >= len(manifest.Entries) {
			return nil, fmt.Errorf("bundle: archive holds more files than the manifest lists (%d)", len(manifest.Entries))
		}
		me := manifest.Entries[index]
		index++
		if me.Path != hdr.Name {
			return nil, fmt.Errorf("bundle: manifest/archive mismatch at position %d: %q vs %q", me.Position, me.Path, hdr.Name)
		}

		if opts.Filter != nil && !opts.Filter(me) {
			// Still consume the member so the tar stream stays aligned.
			if _, err := io.Copy(io.Discard, tr); err != nil {
				return nil, err
			}
			continue
		}

		var src io.Reader = tr
		var h = sha256.New()
		if !opts.SkipVerify {
			src = io.TeeReader(tr, h)
		}
		counter := &countReader{r: src}
		if err := sink.Put(me, counter); err != nil {
			return nil, fmt.Errorf("bundle: writing %q: %w", me.Path, err)
		}
		// Drain anything the sink chose not to read so the stream stays aligned
		// and the digest covers the whole member.
		if _, err := io.Copy(io.Discard, counter); err != nil {
			return nil, err
		}
		if counter.n != me.Size {
			return nil, fmt.Errorf("bundle: %q size mismatch: manifest %d, archive %d", me.Path, me.Size, counter.n)
		}
		if !opts.SkipVerify {
			got := hex.EncodeToString(h.Sum(nil))
			if got != me.SHA256 {
				return nil, fmt.Errorf("bundle: %q checksum mismatch: manifest %s, archive %s", me.Path, me.SHA256, got)
			}
		}
		res.Restored = append(res.Restored, me)
		res.Bytes += counter.n
	}

	if opts.Filter == nil && index != len(manifest.Entries) {
		return nil, fmt.Errorf("bundle: manifest lists %d files but archive holds %d", len(manifest.Entries), index)
	}
	return res, nil
}

type countReader struct {
	r io.Reader
	n int64
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// Verify streams a bundle end to end without writing anything, confirming that
// every file matches the manifest and that the container authenticates.
func Verify(r io.Reader, key []byte) (*UnpackResult, error) {
	return Unpack(r, SinkFunc(func(ManifestEntry, io.Reader) error { return nil }), UnpackOptions{Key: key})
}
