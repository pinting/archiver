// Package restore pulls bundles back out of object storage and unpacks the
// files they hold.
package restore

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"arkiv/internal/bundle"
	"arkiv/internal/catalog"
	"arkiv/internal/config"
	"arkiv/internal/remote"
)

// Fetcher locates, downloads and unpacks archived bundles.
type Fetcher struct {
	cat    *catalog.Catalog
	cfg    *config.Config
	remote *remote.Client // nil when only staged bundles are reachable
}

// New builds a Fetcher. rc may be nil, in which case only bundles still staged
// on local disk can be restored.
func New(cat *catalog.Catalog, cfg *config.Config, rc *remote.Client) *Fetcher {
	return &Fetcher{cat: cat, cfg: cfg, remote: rc}
}

// Options controls a restore.
type Options struct {
	// OutputDir is where restored files are written.
	OutputDir string
	// CacheDir is where downloaded bundles are kept while being unpacked.
	CacheDir string
	// KeepDownloads leaves downloaded bundle files in the cache directory.
	KeepDownloads bool
	// Flatten writes every restored file directly into OutputDir.
	Flatten bool
	// WholeBundle extracts every file in a matched bundle, not just the
	// files that matched the query.
	WholeBundle bool
	// AutoRestore issues a Glacier restore request for objects that are not
	// immediately readable.
	AutoRestore bool
	// RestoreDays is how long a restored copy should remain available.
	RestoreDays int32
	// Tier selects the Glacier retrieval speed.
	Tier remote.RestoreTier
	// SkipVerify disables per-file checksum verification during extraction.
	SkipVerify bool
}

// BundleOutcome reports what happened to one bundle during a restore.
type BundleOutcome struct {
	Seq       int64
	BundleID  string
	ObjectKey string
	// Source is where the bundle bytes came from: "staged", "cached" or
	// "downloaded".
	Source    string
	Extracted int
	Bytes     int64
	// NeedsRestore is set when the object is in Glacier and not yet readable.
	NeedsRestore bool
	// RestoreRequested is set when a restore was issued for it.
	RestoreRequested bool
	// RestoreInProgress is set when a restore was already running.
	RestoreInProgress bool
	Note              string
}

// Result summarises a restore.
type Result struct {
	Query    string
	Matched  int
	Bundles  []BundleOutcome
	Files    int
	Bytes    int64
	Unwanted int
}

// Locate answers "which bundles hold the files matching this name?" without
// touching object storage.
func (f *Fetcher) Locate(query string) ([]catalog.BundleHits, error) {
	return f.cat.FindBundles(query)
}

// Find returns the raw matches for a query, archived or not.
func (f *Fetcher) Find(query string, archivedOnly bool, limit int) ([]catalog.Match, error) {
	return f.cat.Find(query, archivedOnly, limit)
}

// Fetch restores every file matching query. Bundles are fetched once each,
// even when several matching files share one.
func (f *Fetcher) Fetch(ctx context.Context, query string, opts Options) (*Result, error) {
	hits, err := f.Locate(query)
	if err != nil {
		return nil, err
	}
	res := &Result{Query: query}
	for _, h := range hits {
		res.Matched += len(h.Files)
	}
	if len(hits) == 0 {
		return res, nil
	}
	if err := f.prepareDirs(&opts); err != nil {
		return nil, err
	}

	for _, hit := range hits {
		wanted := make(map[string]bool, len(hit.Files))
		for _, m := range hit.Files {
			wanted[m.ArchivedAs] = true
		}
		outcome, err := f.restoreBundle(ctx, hit.Bundle, wanted, opts)
		if err != nil {
			return res, fmt.Errorf("restore: bundle %d: %w", hit.Bundle.Seq, err)
		}
		res.Bundles = append(res.Bundles, *outcome)
		res.Files += outcome.Extracted
		res.Bytes += outcome.Bytes
	}
	return res, nil
}

// FetchBundle restores an entire bundle by its sequence number.
func (f *Fetcher) FetchBundle(ctx context.Context, seq int64, opts Options) (*BundleOutcome, error) {
	b, err := f.cat.BundleBySeq(seq)
	if err != nil {
		return nil, fmt.Errorf("restore: no bundle %d in the catalog: %w", seq, err)
	}
	if err := f.prepareDirs(&opts); err != nil {
		return nil, err
	}
	opts.WholeBundle = true
	return f.restoreBundle(ctx, b, nil, opts)
}

// Manifest reads a bundle's manifest, preferring the staged copy and otherwise
// streaming just the head of the remote object.
func (f *Fetcher) Manifest(ctx context.Context, seq int64) (*bundle.Manifest, error) {
	b, err := f.cat.BundleBySeq(seq)
	if err != nil {
		return nil, fmt.Errorf("restore: no bundle %d in the catalog: %w", seq, err)
	}
	key, err := decodeKey(b.KeyB64)
	if err != nil {
		return nil, err
	}
	if b.LocalPath != "" {
		if file, err := os.Open(b.LocalPath); err == nil {
			defer file.Close()
			return bundle.ReadManifest(file, key)
		}
	}
	if f.remote == nil {
		return nil, errors.New("restore: bundle is not staged locally and no storage is configured")
	}
	body, _, err := f.remote.Get(ctx, b.ObjectKey)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return bundle.ReadManifest(body, key)
}

func (f *Fetcher) prepareDirs(opts *Options) error {
	if opts.OutputDir == "" {
		opts.OutputDir = "restored"
	}
	if opts.CacheDir == "" {
		opts.CacheDir = filepath.Join(f.cfg.Bundle.StagingDir, "downloads")
	}
	if err := os.MkdirAll(opts.OutputDir, 0o755); err != nil {
		return err
	}
	return os.MkdirAll(opts.CacheDir, 0o755)
}

// restoreBundle obtains one bundle's bytes and extracts the wanted files.
func (f *Fetcher) restoreBundle(ctx context.Context, b *catalog.Bundle, wanted map[string]bool, opts Options) (*BundleOutcome, error) {
	outcome := &BundleOutcome{Seq: b.Seq, BundleID: b.BundleID, ObjectKey: b.ObjectKey}

	key, err := decodeKey(b.KeyB64)
	if err != nil {
		return nil, err
	}

	localPath, source, err := f.materialize(ctx, b, opts, outcome)
	if err != nil {
		return nil, err
	}
	if localPath == "" {
		// Not available yet; outcome explains why.
		return outcome, nil
	}
	outcome.Source = source

	if !opts.KeepDownloads && source == "downloaded" {
		defer os.Remove(localPath)
	}

	file, err := os.Open(localPath)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	sink := &bundle.DirSink{
		Root:           opts.OutputDir,
		Flatten:        opts.Flatten,
		RestoreModTime: true,
		Overwrite:      true,
	}
	unpackOpts := bundle.UnpackOptions{Key: key, SkipVerify: opts.SkipVerify}
	if !opts.WholeBundle && len(wanted) > 0 {
		unpackOpts.Filter = func(e bundle.ManifestEntry) bool { return wanted[e.Path] }
	}

	out, err := bundle.Unpack(file, sink, unpackOpts)
	if err != nil {
		return nil, fmt.Errorf("unpacking: %w", err)
	}
	outcome.Extracted = len(out.Restored)
	outcome.Bytes = out.Bytes
	log.Printf("bundle %d: restored %d files (%s) from %s", b.Seq, outcome.Extracted,
		config.HumanSize(outcome.Bytes), source)
	return outcome, nil
}

// materialize makes the bundle's bytes available on local disk, downloading it
// when necessary. It returns an empty path when the object is in Glacier and
// not readable yet.
func (f *Fetcher) materialize(ctx context.Context, b *catalog.Bundle, opts Options, outcome *BundleOutcome) (string, string, error) {
	// Still staged from packing: nothing to download.
	if b.LocalPath != "" {
		if _, err := os.Stat(b.LocalPath); err == nil {
			return b.LocalPath, "staged", nil
		}
	}
	cached := filepath.Join(opts.CacheDir, filepath.Base(b.ObjectKey))
	if info, err := os.Stat(cached); err == nil && info.Size() > 0 {
		if b.CipherBytes == 0 || info.Size() == b.CipherBytes {
			return cached, "cached", nil
		}
		// A partial download from an earlier run: start over.
		os.Remove(cached)
	}

	if f.remote == nil {
		return "", "", errors.New("bundle is not available locally and no storage is configured")
	}

	state, err := f.remote.RestoreState(ctx, b.ObjectKey)
	if err != nil {
		return "", "", err
	}
	switch {
	case state.NeedsRestore:
		outcome.NeedsRestore = true
		if opts.AutoRestore {
			if err := f.remote.RequestRestore(ctx, b.ObjectKey, opts.RestoreDays, opts.Tier); err != nil {
				return "", "", err
			}
			outcome.RestoreRequested = true
			outcome.Note = fmt.Sprintf("object is in %s; a restore was requested. Retry once it completes.", state.StorageClass)
		} else {
			outcome.Note = fmt.Sprintf("object is in %s and must be restored first (use --restore to request it).", state.StorageClass)
		}
		log.Printf("bundle %d: %s", b.Seq, outcome.Note)
		return "", "", nil
	case state.InProgress:
		outcome.NeedsRestore = true
		outcome.RestoreInProgress = true
		outcome.Note = "a restore of this object is already in progress; retry later."
		log.Printf("bundle %d: %s", b.Seq, outcome.Note)
		return "", "", nil
	}

	log.Printf("bundle %d: downloading %s", b.Seq, b.ObjectKey)
	checksum, n, err := f.remote.DownloadFile(ctx, b.ObjectKey, cached)
	if err != nil {
		os.Remove(cached)
		return "", "", err
	}
	if b.Checksum != "" && checksum != b.Checksum {
		os.Remove(cached)
		return "", "", fmt.Errorf("downloaded bundle checksum %s does not match the catalog's %s", checksum, b.Checksum)
	}
	log.Printf("bundle %d: downloaded %s (%s), checksum verified", b.Seq, b.ObjectKey, config.HumanSize(n))
	return cached, "downloaded", nil
}

func decodeKey(b64 string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("restore: decoding the bundle key: %w", err)
	}
	if len(key) != bundle.KeySize {
		return nil, fmt.Errorf("restore: bundle key is %d bytes, want %d", len(key), bundle.KeySize)
	}
	return key, nil
}
