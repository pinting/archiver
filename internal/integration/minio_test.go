//go:build integration

package integration

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"arkiv/internal/archive"
	"arkiv/internal/catalog"
	"arkiv/internal/config"
	"arkiv/internal/remote"
	"arkiv/internal/restore"
	"arkiv/internal/scan"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// warnRecorder captures the warnings the storage layer emits.
type warnRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (w *warnRecorder) warn(format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.lines = append(w.lines, strings.TrimSpace(fmt.Sprintf(format, args...)))
}

func (w *warnRecorder) all() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.lines...)
}

// env is a complete arkiv installation wired to a live MinIO server.
type env struct {
	dir    string
	src    string
	cfg    *config.Config
	cat    *catalog.Catalog
	client *remote.Client
	warns  *warnRecorder
	server *minioServer
}

func newEnv(t *testing.T, bucket string, targetSize int64, keepLocal bool) *env {
	t.Helper()
	srv := startMinIO(t)

	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	cfg := config.Default()
	cfg.Database = filepath.Join(dir, "arkiv.db")
	cfg.Bundle.StagingDir = filepath.Join(dir, "staging")
	cfg.Bundle.TargetSize = config.ByteSize(targetSize)
	cfg.Bundle.ChunkSize = config.ByteSize(64 * 1024)
	cfg.Bundle.KeepLocal = keepLocal
	cfg.Source.Roots = []string{src}
	cfg.Scan.Workers = 2
	cfg.Storage = config.StorageConfig{
		Provider:    config.ProviderMinIO,
		Endpoint:    srv.Endpoint,
		Bucket:      bucket,
		Region:      "us-east-1",
		Prefix:      "bundles/",
		DeepArchive: true, // requested, but MinIO cannot honour it
		PartSize:    config.ByteSize(8 << 20),
		Concurrency: 4,
		MaxRetries:  3,
	}
	if err := cfg.Normalize(dir); err != nil {
		t.Fatalf("Normalize: %v", err)
	}

	cat, err := catalog.Open(cfg.Database)
	if err != nil {
		t.Fatalf("catalog.Open: %v", err)
	}
	t.Cleanup(func() { cat.Close() })

	warns := &warnRecorder{}
	opts := remote.FromConfig(cfg)
	opts.AccessKey = srv.AccessKey
	opts.SecretKey = srv.SecretKey
	opts.Warn = warns.warn

	client, err := remote.New(testContext(t), opts)
	if err != nil {
		t.Fatalf("remote.New: %v", err)
	}
	if err := client.EnsureBucket(testContext(t)); err != nil {
		t.Fatalf("EnsureBucket: %v", err)
	}

	return &env{dir: dir, src: src, cfg: cfg, cat: cat, client: client, warns: warns, server: srv}
}

func (e *env) write(t *testing.T, rel string, data []byte) string {
	t.Helper()
	full := filepath.Join(e.src, rel)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return full
}

func (e *env) scan(t *testing.T) {
	t.Helper()
	if _, err := scan.Run(e.cat, scan.Options{Roots: e.cfg.Source.Roots, Workers: 2}); err != nil {
		t.Fatalf("scan.Run: %v", err)
	}
}

func randomData(t *testing.T, n int) []byte {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return b
}

// TestMinIOFullRoundTrip is the end-to-end proof: real files are scanned,
// packed into encrypted bundles, uploaded to a live MinIO, removed from local
// disk, then located by a partial file name, downloaded again and unpacked.
func TestMinIOFullRoundTrip(t *testing.T) {
	ctx := testContext(t)
	// keepLocal=false, so the staged bundles are deleted after upload and the
	// restore has no choice but to pull them back down from MinIO.
	e := newEnv(t, "arkiv-roundtrip", 256*1024, false)

	want := map[string][]byte{
		"music/holiday-song.flac":  randomData(t, 60*1024),
		"music/another-track.flac": randomData(t, 60*1024),
		"docs/holiday-plan.txt":    []byte("fly out on the 3rd, back on the 17th"),
		"docs/receipts.pdf":        randomData(t, 40*1024),
		// Larger than the 256 KiB target: gets a bundle to itself.
		"video/holiday-clip.mkv": randomData(t, 700*1024),
	}
	paths := map[string]string{}
	for rel, data := range want {
		paths[rel] = e.write(t, rel, data)
	}
	e.scan(t)

	// --- pack and upload ----------------------------------------------------
	run, err := archive.New(e.cat, e.cfg, e.client).Run(ctx, archive.RunOptions{Flush: true, Upload: true})
	if err != nil {
		t.Fatalf("archive Run: %v", err)
	}
	if len(run.Bundles) < 2 {
		t.Fatalf("expected at least 2 bundles, got %d", len(run.Bundles))
	}
	packedFiles := 0
	for _, b := range run.Bundles {
		if !b.Uploaded {
			t.Fatalf("bundle %d was not uploaded", b.Seq)
		}
		if b.StorageClass != "" {
			t.Fatalf("bundle %d was sent with storage class %q; MinIO uploads must omit it", b.Seq, b.StorageClass)
		}
		packedFiles += b.Files
		// The staged copy must be gone, since KeepLocal is false.
		if _, err := os.Stat(b.LocalPath); !os.IsNotExist(err) {
			t.Fatalf("bundle %d is still staged at %s", b.Seq, b.LocalPath)
		}
	}
	if packedFiles != len(want) {
		t.Fatalf("packed %d files, want %d", packedFiles, len(want))
	}

	// The operator must have been told that cold storage was not applied.
	warns := e.warns.all()
	if len(warns) == 0 {
		t.Fatal("uploading to MinIO must warn that the deep-archive flags were not applied")
	}
	if !strings.Contains(warns[0], "MinIO") || !strings.Contains(warns[0], "NOT") {
		t.Fatalf("unexpected warning text: %q", warns[0])
	}

	// --- the objects really are in MinIO ------------------------------------
	objects, err := e.client.List(ctx, "bundles/")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(objects) != len(run.Bundles) {
		t.Fatalf("MinIO holds %d objects, want %d", len(objects), len(run.Bundles))
	}
	for _, b := range run.Bundles {
		info, err := e.client.Head(ctx, b.ObjectKey)
		if err != nil {
			t.Fatalf("Head(%s): %v", b.ObjectKey, err)
		}
		if info.Size != b.CipherBytes {
			t.Fatalf("%s is %d bytes in MinIO, packed %d", b.ObjectKey, info.Size, b.CipherBytes)
		}
		if remote.IsArchiveClass(info.StorageClass) {
			t.Fatalf("%s reports archival class %q from MinIO", b.ObjectKey, info.StorageClass)
		}
		if info.Archived() {
			t.Fatal("a MinIO object must never need restoring")
		}
		// The whole-object digest travels as metadata even without the AWS
		// checksum headers.
		if got := info.Metadata["sha256"]; got != b.Checksum {
			t.Fatalf("%s metadata sha256 = %q, want %q", b.ObjectKey, got, b.Checksum)
		}
	}

	// --- locate by partial name ---------------------------------------------
	hits, err := e.cat.FindBundles("holiday")
	if err != nil {
		t.Fatalf("FindBundles: %v", err)
	}
	matched := 0
	for _, h := range hits {
		matched += len(h.Files)
	}
	if matched != 3 {
		t.Fatalf("%q matched %d files, want 3", "holiday", matched)
	}

	// --- download and unpack ------------------------------------------------
	outDir := filepath.Join(e.dir, "restored")
	res, err := restore.New(e.cat, e.cfg, e.client).Fetch(ctx, "holiday", restore.Options{
		OutputDir: outDir,
		CacheDir:  filepath.Join(e.dir, "cache"),
	})
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if res.Files != 3 {
		t.Fatalf("restored %d files, want 3", res.Files)
	}
	for _, b := range res.Bundles {
		if b.Source != "downloaded" {
			t.Fatalf("bundle %d came from %q; it should have been pulled from MinIO", b.Seq, b.Source)
		}
	}

	for _, rel := range []string{"music/holiday-song.flac", "docs/holiday-plan.txt", "video/holiday-clip.mkv"} {
		restored := filepath.Join(outDir, strings.TrimPrefix(paths[rel], "/"))
		got, err := os.ReadFile(restored)
		if err != nil {
			t.Fatalf("reading restored %s: %v", rel, err)
		}
		if !bytes.Equal(got, want[rel]) {
			t.Fatalf("%s: restored content differs from the original (%d vs %d bytes)", rel, len(got), len(want[rel]))
		}
	}
	// A file that did not match must not have been written out.
	if _, err := os.Stat(filepath.Join(outDir, strings.TrimPrefix(paths["docs/receipts.pdf"], "/"))); !os.IsNotExist(err) {
		t.Fatal("a non-matching file was restored")
	}
}

// TestMinIOFetchWholeBundle pulls one whole bundle down by number.
func TestMinIOFetchWholeBundle(t *testing.T) {
	ctx := testContext(t)
	e := newEnv(t, "arkiv-wholebundle", 10<<20, false)

	want := map[string][]byte{
		"a/one.bin":   randomData(t, 8*1024),
		"b/two.bin":   randomData(t, 8*1024),
		"c/three.bin": randomData(t, 8*1024),
	}
	paths := map[string]string{}
	for rel, data := range want {
		paths[rel] = e.write(t, rel, data)
	}
	e.scan(t)

	run, err := archive.New(e.cat, e.cfg, e.client).Run(ctx, archive.RunOptions{Flush: true, Upload: true})
	if err != nil {
		t.Fatalf("archive Run: %v", err)
	}
	if len(run.Bundles) != 1 {
		t.Fatalf("expected a single bundle, got %d", len(run.Bundles))
	}
	seq := run.Bundles[0].Seq

	f := restore.New(e.cat, e.cfg, e.client)

	// The manifest can be read straight out of MinIO without a full download.
	m, err := f.Manifest(ctx, seq)
	if err != nil {
		t.Fatalf("Manifest: %v", err)
	}
	if len(m.Entries) != len(want) {
		t.Fatalf("remote manifest lists %d entries, want %d", len(m.Entries), len(want))
	}

	outDir := filepath.Join(e.dir, "whole")
	outcome, err := f.FetchBundle(ctx, seq, restore.Options{
		OutputDir: outDir,
		CacheDir:  filepath.Join(e.dir, "cache"),
	})
	if err != nil {
		t.Fatalf("FetchBundle: %v", err)
	}
	if outcome.Extracted != len(want) {
		t.Fatalf("extracted %d files, want %d", outcome.Extracted, len(want))
	}
	for rel, data := range want {
		got, err := os.ReadFile(filepath.Join(outDir, strings.TrimPrefix(paths[rel], "/")))
		if err != nil {
			t.Fatalf("reading restored %s: %v", rel, err)
		}
		if !bytes.Equal(got, data) {
			t.Fatalf("%s: content differs", rel)
		}
	}
}

// TestMinIORejectsGlacierStorageClass is the negative control behind the whole
// provider distinction: it shows that sending the deep-archive flags to MinIO
// really does fail, and that the MinIO policy really does succeed.
func TestMinIORejectsGlacierStorageClass(t *testing.T) {
	ctx := testContext(t)
	e := newEnv(t, "arkiv-policy", 10<<20, true)

	const checksum = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
	payload := []byte("test")

	t.Run("AWS policy is rejected", func(t *testing.T) {
		awsPolicy := remote.BuildObjectPolicy(remote.PolicyInput{
			Provider:    config.ProviderAWS,
			DeepArchive: true,
			ChecksumHex: checksum,
			BundleID:    "policy-test",
		})
		if awsPolicy.StorageClass != remote.DeepArchiveClass {
			t.Fatalf("expected the AWS policy to request DEEP_ARCHIVE, got %q", awsPolicy.StorageClass)
		}
		in := remote.BuildPutObjectInput(e.cfg.Storage.Bucket, "policy/aws-flags.bin",
			bytes.NewReader(payload), int64(len(payload)), awsPolicy, false)

		_, err := e.client.S3().PutObject(ctx, in)
		if err == nil {
			t.Fatal("MinIO accepted a DEEP_ARCHIVE upload; the provider split would be unnecessary if this were true")
		}
		t.Logf("MinIO rejected the Glacier flags as expected: %v", err)
	})

	t.Run("MinIO policy succeeds", func(t *testing.T) {
		minioPolicy := remote.BuildObjectPolicy(remote.PolicyInput{
			Provider:    config.ProviderMinIO,
			DeepArchive: true,
			ChecksumHex: checksum,
			BundleID:    "policy-test",
		})
		if minioPolicy.StorageClass != "" || minioPolicy.SendChecksum {
			t.Fatalf("the MinIO policy still carries AWS-only fields: %+v", minioPolicy)
		}
		in := remote.BuildPutObjectInput(e.cfg.Storage.Bucket, "policy/minio-flags.bin",
			bytes.NewReader(payload), int64(len(payload)), minioPolicy, false)

		if _, err := e.client.S3().PutObject(ctx, in); err != nil {
			t.Fatalf("MinIO rejected the MinIO-shaped upload: %v", err)
		}
		info, err := e.client.Head(ctx, "policy/minio-flags.bin")
		if err != nil {
			t.Fatalf("Head: %v", err)
		}
		if info.Metadata["sha256"] != checksum {
			t.Fatalf("metadata sha256 = %q, want %q", info.Metadata["sha256"], checksum)
		}
	})

	t.Run("storage class alone is the blocker", func(t *testing.T) {
		// Narrow the previous result down: send only the storage class, with
		// no checksum headers at all.
		_, err := e.client.S3().PutObject(ctx, &s3.PutObjectInput{
			Bucket:       aws.String(e.cfg.Storage.Bucket),
			Key:          aws.String("policy/class-only.bin"),
			Body:         bytes.NewReader(payload),
			StorageClass: types.StorageClassDeepArchive,
		})
		if err == nil {
			t.Fatal("MinIO accepted a bare DEEP_ARCHIVE storage class")
		}
		t.Logf("storage class alone is rejected: %v", err)
	})
}

// TestMinIOResumeUploadOfStagedBundle covers the crash-recovery path: a bundle
// that was packed but never uploaded is picked up by a later run.
func TestMinIOResumeUploadOfStagedBundle(t *testing.T) {
	ctx := testContext(t)
	e := newEnv(t, "arkiv-resume", 10<<20, false)
	e.write(t, "data/file.bin", randomData(t, 32*1024))
	e.scan(t)

	a := archive.New(e.cat, e.cfg, e.client)

	// Pack without uploading, as an interrupted run would leave things.
	run, err := a.Run(ctx, archive.RunOptions{Flush: true, Upload: false})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(run.Bundles) != 1 || run.Bundles[0].Uploaded {
		t.Fatalf("expected one packed-but-not-uploaded bundle, got %+v", run.Bundles)
	}
	staged, err := e.cat.BundlesInState(catalog.StatePacked)
	if err != nil {
		t.Fatalf("BundlesInState: %v", err)
	}
	if len(staged) != 1 {
		t.Fatalf("%d bundles in the packed state, want 1", len(staged))
	}

	// Now resume.
	reports, err := a.UploadStaged(ctx)
	if err != nil {
		t.Fatalf("UploadStaged: %v", err)
	}
	if len(reports) != 1 {
		t.Fatalf("uploaded %d bundles, want 1", len(reports))
	}
	uploaded, err := e.cat.BundlesInState(catalog.StateUploaded)
	if err != nil {
		t.Fatalf("BundlesInState: %v", err)
	}
	if len(uploaded) != 1 {
		t.Fatalf("%d bundles uploaded, want 1", len(uploaded))
	}
	if _, err := e.client.Head(ctx, uploaded[0].ObjectKey); err != nil {
		t.Fatalf("the resumed bundle is not in MinIO: %v", err)
	}
}

// TestMinIOMultipartUpload exercises the multipart path, where the whole-object
// checksum must travel as metadata rather than as a checksum header.
func TestMinIOMultipartUpload(t *testing.T) {
	ctx := testContext(t)
	e := newEnv(t, "arkiv-multipart", 64<<20, false)
	// Force multipart by shrinking the part size below the bundle size.
	e.cfg.Storage.PartSize = config.ByteSize(5 << 20)

	opts := remote.FromConfig(e.cfg)
	opts.AccessKey = e.server.AccessKey
	opts.SecretKey = e.server.SecretKey
	opts.Warn = e.warns.warn
	client, err := remote.New(ctx, opts)
	if err != nil {
		t.Fatalf("remote.New: %v", err)
	}

	// Incompressible data, so the bundle really does exceed one part.
	e.write(t, "big/blob.bin", randomData(t, 12<<20))
	e.scan(t)

	run, err := archive.New(e.cat, e.cfg, client).Run(ctx, archive.RunOptions{Flush: true, Upload: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(run.Bundles) != 1 {
		t.Fatalf("expected one bundle, got %d", len(run.Bundles))
	}
	b := run.Bundles[0]
	if b.CipherBytes <= 5<<20 {
		t.Fatalf("bundle is %d bytes; the test needs it above the 5 MiB part size", b.CipherBytes)
	}

	info, err := client.Head(ctx, b.ObjectKey)
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if info.Size != b.CipherBytes {
		t.Fatalf("uploaded size %d, packed %d", info.Size, b.CipherBytes)
	}

	// And it still round trips.
	outDir := filepath.Join(e.dir, "out")
	outcome, err := restore.New(e.cat, e.cfg, client).FetchBundle(ctx, b.Seq, restore.Options{
		OutputDir: outDir,
		CacheDir:  filepath.Join(e.dir, "cache"),
	})
	if err != nil {
		t.Fatalf("FetchBundle: %v", err)
	}
	if outcome.Extracted != 1 {
		t.Fatalf("extracted %d files, want 1", outcome.Extracted)
	}
}

// TestMinIOCorruptedObjectIsDetected confirms that a damaged bundle is caught
// rather than silently restored.
func TestMinIOCorruptedObjectIsDetected(t *testing.T) {
	ctx := testContext(t)
	e := newEnv(t, "arkiv-corrupt", 10<<20, false)
	e.write(t, "data/file.bin", randomData(t, 32*1024))
	e.scan(t)

	run, err := archive.New(e.cat, e.cfg, e.client).Run(ctx, archive.RunOptions{Flush: true, Upload: true})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	key := run.Bundles[0].ObjectKey

	// Overwrite the stored object with rubbish of the same length.
	body, size, err := e.client.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	body.Close()
	if _, err := e.client.S3().PutObject(ctx, &s3.PutObjectInput{
		Bucket: aws.String(e.cfg.Storage.Bucket),
		Key:    aws.String(key),
		Body:   bytes.NewReader(randomData(t, int(size))),
	}); err != nil {
		t.Fatalf("overwriting the object: %v", err)
	}

	_, err = restore.New(e.cat, e.cfg, e.client).FetchBundle(ctx, run.Bundles[0].Seq, restore.Options{
		OutputDir: filepath.Join(e.dir, "out"),
		CacheDir:  filepath.Join(e.dir, "cache"),
	})
	if err == nil {
		t.Fatal("restoring a corrupted bundle should have failed")
	}
	if !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("expected a checksum mismatch, got %v", err)
	}
}

// TestMinIOMissingBucketFailsFast confirms that a missing bucket is reported
// immediately instead of being retried, and that CheckBucket names it clearly.
func TestMinIOMissingBucketFailsFast(t *testing.T) {
	ctx := testContext(t)
	e := newEnv(t, "arkiv-exists", 10<<20, true)

	opts := remote.FromConfig(e.cfg)
	opts.Bucket = "definitely-not-created"
	opts.AccessKey = e.server.AccessKey
	opts.SecretKey = e.server.SecretKey
	opts.Warn = e.warns.warn
	client, err := remote.New(ctx, opts)
	if err != nil {
		t.Fatalf("remote.New: %v", err)
	}

	if err := client.CheckBucket(ctx); err == nil {
		t.Fatal("CheckBucket should fail for a bucket that does not exist")
	} else if !errors.Is(err, remote.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// An upload must give up after a single attempt.
	staged := filepath.Join(e.dir, "payload.bin")
	if err := os.WriteFile(staged, randomData(t, 1024), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	start := time.Now()
	_, err = client.UploadFile(ctx, staged, "bundles/x.arkiv", "", "b1")
	if err == nil {
		t.Fatal("uploading into a missing bucket should fail")
	}
	if !remote.IsPermanent(errors.Unwrap(err)) && !strings.Contains(err.Error(), "NoSuchBucket") {
		t.Fatalf("expected a NoSuchBucket failure, got %v", err)
	}
	// With five retries and exponential backoff this would take 15+ seconds.
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("a permanent error took %s to surface; retries were not skipped", elapsed)
	}

	// EnsureBucket then makes it work.
	if err := client.EnsureBucket(ctx); err != nil {
		t.Fatalf("EnsureBucket: %v", err)
	}
	if err := client.CheckBucket(ctx); err != nil {
		t.Fatalf("CheckBucket after create: %v", err)
	}
	if _, err := client.UploadFile(ctx, staged, "bundles/x.arkiv", "", "b1"); err != nil {
		t.Fatalf("UploadFile after creating the bucket: %v", err)
	}
}
