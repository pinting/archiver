// Package archive turns pending catalog entries into encrypted bundles and
// pushes them to object storage.
package archive

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"time"

	"arkiv/internal/bundle"
	"arkiv/internal/catalog"
	"arkiv/internal/config"
	"arkiv/internal/planner"
	"arkiv/internal/remote"
)

// Archiver packs and uploads bundles.
type Archiver struct {
	cat    *catalog.Catalog
	cfg    *config.Config
	remote *remote.Client // nil when uploads are disabled
}

// New builds an Archiver. rc may be nil, in which case bundles are only staged
// locally.
func New(cat *catalog.Catalog, cfg *config.Config, rc *remote.Client) *Archiver {
	return &Archiver{cat: cat, cfg: cfg, remote: rc}
}

// RunOptions controls a packing run.
type RunOptions struct {
	// Flush emits bundles even when they did not reach the minimum size.
	Flush bool
	// MaxBundles caps how many bundles this run produces. Zero means all.
	MaxBundles int
	// Upload pushes each bundle to object storage as soon as it is packed.
	Upload bool
	// DryRun only reports the plan.
	DryRun bool
}

// BundleReport describes one bundle produced by a run.
type BundleReport struct {
	Seq          int64
	BundleID     string
	ObjectKey    string
	LocalPath    string
	Files        int
	PlainBytes   int64
	CipherBytes  int64
	Checksum     string
	Oversize     bool
	Uploaded     bool
	StorageClass string
	Skipped      []bundle.SkippedEntry
}

// RunResult summarises a packing run.
type RunResult struct {
	Planned  int
	Bundles  []BundleReport
	DryRun   bool
	Duration time.Duration
}

// Plan reports how the pending content would be grouped, without writing
// anything.
func (a *Archiver) Plan(opts RunOptions) ([]planner.Group, error) {
	pending, err := a.cat.PendingContent()
	if err != nil {
		return nil, err
	}
	return planner.Plan(pending, planner.Options{
		TargetSize: a.cfg.Bundle.TargetSize.Int64(),
		MinSize:    a.cfg.Bundle.MinSize.Int64(),
		Flush:      opts.Flush,
		MaxBundles: opts.MaxBundles,
	}), nil
}

// Run packs (and optionally uploads) every planned bundle.
func (a *Archiver) Run(ctx context.Context, opts RunOptions) (*RunResult, error) {
	start := time.Now()
	groups, err := a.Plan(opts)
	if err != nil {
		return nil, err
	}
	res := &RunResult{Planned: len(groups), DryRun: opts.DryRun}
	if len(groups) == 0 {
		res.Duration = time.Since(start)
		return res, nil
	}
	if opts.DryRun {
		res.Duration = time.Since(start)
		return res, nil
	}

	if err := os.MkdirAll(a.cfg.Bundle.StagingDir, 0o755); err != nil {
		return nil, fmt.Errorf("archive: creating staging directory: %w", err)
	}

	for i, group := range groups {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		report, err := a.packGroup(ctx, group, opts)
		if err != nil {
			return res, fmt.Errorf("archive: bundle %d/%d: %w", i+1, len(groups), err)
		}
		res.Bundles = append(res.Bundles, *report)
	}
	res.Duration = time.Since(start)
	return res, nil
}

// packGroup writes one planned group into a bundle and records it.
func (a *Archiver) packGroup(ctx context.Context, group planner.Group, opts RunOptions) (*BundleReport, error) {
	seq, err := a.cat.NextSeq()
	if err != nil {
		return nil, err
	}
	bundleID, _, err := bundle.NewBundleID()
	if err != nil {
		return nil, err
	}
	key, err := bundle.NewKey()
	if err != nil {
		return nil, err
	}
	keyB64 := base64.StdEncoding.EncodeToString(key)

	name := BundleFileName(seq, bundleID)
	localPath := filepath.Join(a.cfg.Bundle.StagingDir, name)
	objectKey := name
	if a.remote != nil {
		objectKey = a.remote.Key(name)
	}

	row := &catalog.Bundle{
		Seq:       seq,
		BundleID:  bundleID,
		KeyB64:    keyB64,
		ObjectKey: objectKey,
		Oversize:  group.Oversize,
		Compression: func() string {
			if a.cfg.Gzip() {
				return "gzip"
			}
			return "none"
		}(),
		Bucket:   a.cfg.Storage.Bucket,
		Provider: string(a.cfg.Storage.Provider),
	}
	ref, err := a.cat.CreateBundle(row)
	if err != nil {
		return nil, fmt.Errorf("recording the bundle: %w", err)
	}

	log.Printf("bundle %d: packing %d files (%s)%s", seq, len(group.Contents),
		config.HumanSize(group.TotalSize), oversizeNote(group))

	entries, err := entriesFor(group.Contents)
	if err != nil {
		return nil, err
	}

	out, err := os.Create(localPath)
	if err != nil {
		return nil, err
	}
	packed, packErr := bundle.Pack(out, entries, bundle.PackOptions{
		Key:            key,
		BundleID:       bundleID,
		Compression:    a.cfg.Gzip(),
		GzipLevel:      a.cfg.Bundle.GzipLevel,
		ChunkSize:      int(a.cfg.Bundle.ChunkSize.Int64()),
		SkipUnreadable: true,
	})
	closeErr := out.Close()
	if packErr != nil {
		os.Remove(localPath)
		return nil, fmt.Errorf("packing: %w", packErr)
	}
	if closeErr != nil {
		return nil, closeErr
	}

	// Record what actually went into the bundle, taken from its manifest
	// rather than from the plan: unreadable files are dropped along the way
	// and must stay pending.
	actual := make([]catalog.Content, 0, len(packed.Manifest.Entries))
	for _, me := range packed.Manifest.Entries {
		actual = append(actual, catalog.Content{Hash: me.SHA256, Path: me.Path, Size: me.Size})
	}
	if err := a.cat.RecordEntries(ref, actual); err != nil {
		return nil, fmt.Errorf("recording bundle contents: %w", err)
	}
	if err := a.cat.MarkPacked(ref, localPath, packed.Checksum, int64(len(actual)), packed.PlainBytes, packed.CipherBytes); err != nil {
		return nil, err
	}

	for _, s := range packed.Skipped {
		log.Printf("bundle %d: skipped %s: %s", seq, s.Path, s.Err)
	}
	log.Printf("bundle %d: packed %s -> %s (%s on disk, sha256 %s)", seq, config.HumanSize(packed.PlainBytes),
		name, config.HumanSize(packed.CipherBytes), packed.Checksum[:16])

	report := &BundleReport{
		Seq:         seq,
		BundleID:    bundleID,
		ObjectKey:   objectKey,
		LocalPath:   localPath,
		Files:       len(actual),
		PlainBytes:  packed.PlainBytes,
		CipherBytes: packed.CipherBytes,
		Checksum:    packed.Checksum,
		Oversize:    group.Oversize,
		Skipped:     packed.Skipped,
	}

	if opts.Upload && a.remote != nil {
		up, err := a.uploadBundle(ctx, ref, localPath, objectKey, packed.Checksum, bundleID)
		if err != nil {
			return report, err
		}
		report.Uploaded = true
		report.StorageClass = up.StorageClass
	}
	return report, nil
}

// uploadBundle pushes a staged bundle and updates the catalog.
func (a *Archiver) uploadBundle(ctx context.Context, ref int64, localPath, objectKey, checksum, bundleID string) (*remote.UploadResult, error) {
	up, err := a.remote.UploadFile(ctx, localPath, objectKey, checksum, bundleID)
	if err != nil {
		return nil, fmt.Errorf("uploading: %w", err)
	}
	if err := a.cat.MarkUploaded(ref, objectKey, a.remote.Options().Bucket,
		string(a.remote.Options().Provider), up.StorageClass); err != nil {
		return nil, err
	}
	if !a.cfg.Bundle.KeepLocal {
		if err := os.Remove(localPath); err != nil {
			log.Printf("warning: could not remove staged bundle %s: %v", localPath, err)
		} else if err := a.cat.ClearLocalPath(ref); err != nil {
			return nil, err
		}
	}
	return up, nil
}

// UploadStaged pushes every bundle that was packed but never uploaded. It is
// the resume path after an interrupted run.
func (a *Archiver) UploadStaged(ctx context.Context) ([]BundleReport, error) {
	if a.remote == nil {
		return nil, fmt.Errorf("archive: no storage configured")
	}
	pending, err := a.cat.BundlesInState(catalog.StatePacked)
	if err != nil {
		return nil, err
	}
	var out []BundleReport
	for _, b := range pending {
		if b.LocalPath == "" {
			log.Printf("bundle %d: marked packed but has no staged file; skipping", b.Seq)
			continue
		}
		if _, err := os.Stat(b.LocalPath); err != nil {
			log.Printf("bundle %d: staged file %s is gone; skipping", b.Seq, b.LocalPath)
			continue
		}
		up, err := a.uploadBundle(ctx, b.ID, b.LocalPath, b.ObjectKey, b.Checksum, b.BundleID)
		if err != nil {
			return out, err
		}
		out = append(out, BundleReport{
			Seq: b.Seq, BundleID: b.BundleID, ObjectKey: b.ObjectKey,
			Files: int(b.FileCount), PlainBytes: b.PlainBytes, CipherBytes: b.CipherBytes,
			Checksum: b.Checksum, Uploaded: true, StorageClass: up.StorageClass,
		})
	}
	return out, nil
}

// BundleFileName is the object name for a bundle.
func BundleFileName(seq int64, bundleID string) string {
	short := bundleID
	if len(short) > 8 {
		short = short[:8]
	}
	return fmt.Sprintf("%06d-%s.arkiv", seq, short)
}

// entriesFor turns catalog contents into packable entries, reading current
// file metadata from disk.
func entriesFor(contents []catalog.Content) ([]bundle.Entry, error) {
	entries := make([]bundle.Entry, 0, len(contents))
	for _, ct := range contents {
		info, err := os.Stat(ct.Path)
		if err != nil {
			// Hand it to Pack anyway: SkipUnreadable turns this into a
			// recorded skip, so the content stays pending for a later run
			// instead of silently vanishing from the plan.
			statErr := err
			entries = append(entries, bundle.Entry{
				Path:   ct.Path,
				Size:   ct.Size,
				SHA256: ct.Hash,
				Open:   func() (io.ReadCloser, error) { return nil, statErr },
			})
			continue
		}
		entries = append(entries, bundle.FileEntry(ct.Path, ct.Path, info, ct.Hash))
	}
	return entries, nil
}

func oversizeNote(g planner.Group) string {
	if g.Oversize {
		return " [oversize: single file larger than the target bundle size]"
	}
	return ""
}
