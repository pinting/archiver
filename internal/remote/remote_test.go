package remote

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"

	"arkiv/internal/config"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

const sampleChecksum = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"

func TestPolicyAgainstAWSAlwaysSendsDeepArchiveFlags(t *testing.T) {
	p := BuildObjectPolicy(PolicyInput{
		Provider:    config.ProviderAWS,
		DeepArchive: true,
		ChecksumHex: sampleChecksum,
		BundleID:    "abc123",
	})

	if p.StorageClass != DeepArchiveClass {
		t.Fatalf("StorageClass = %q, want %q", p.StorageClass, DeepArchiveClass)
	}
	if !p.SendChecksum {
		t.Fatal("AWS uploads must carry the SHA-256 checksum headers")
	}
	if !p.Archived() {
		t.Fatal("a DEEP_ARCHIVE object should be reported as archived")
	}
	if len(p.Warnings) != 0 {
		t.Fatalf("no warning is expected when deep archive is applied, got %v", p.Warnings)
	}
	if p.Metadata["sha256"] != sampleChecksum {
		t.Fatalf("metadata sha256 = %q", p.Metadata["sha256"])
	}
	if p.Metadata["bundle-id"] != "abc123" {
		t.Fatalf("metadata bundle-id = %q", p.Metadata["bundle-id"])
	}
}

func TestPolicyAgainstMinIOSkipsDeepArchiveFlagsAndWarns(t *testing.T) {
	p := BuildObjectPolicy(PolicyInput{
		Provider:    config.ProviderMinIO,
		DeepArchive: true, // requested, but MinIO cannot honour it
		ChecksumHex: sampleChecksum,
		BundleID:    "abc123",
	})

	if p.StorageClass != "" {
		t.Fatalf("MinIO uploads must omit the storage class, got %q", p.StorageClass)
	}
	if p.SendChecksum {
		t.Fatal("MinIO uploads must omit the AWS checksum headers")
	}
	if p.Archived() {
		t.Fatal("a MinIO object is never in archival storage")
	}
	if len(p.Warnings) != 1 {
		t.Fatalf("expected exactly one warning, got %v", p.Warnings)
	}
	w := p.Warnings[0]
	if !strings.Contains(w, "MinIO") || !strings.Contains(w, "NOT") {
		t.Fatalf("warning should say plainly that the flags are not sent: %q", w)
	}
	// The checksum still has to survive, just as ordinary metadata.
	if p.Metadata["sha256"] != sampleChecksum {
		t.Fatalf("metadata sha256 = %q, want the checksum to travel as metadata", p.Metadata["sha256"])
	}
}

func TestPolicyWarnsWhenDeepArchiveIsDisabledOnAWS(t *testing.T) {
	p := BuildObjectPolicy(PolicyInput{
		Provider:    config.ProviderAWS,
		DeepArchive: false,
		ChecksumHex: sampleChecksum,
	})

	if p.StorageClass != "" {
		t.Fatalf("StorageClass = %q, want it omitted", p.StorageClass)
	}
	if len(p.Warnings) != 1 {
		t.Fatalf("expected one warning, got %v", p.Warnings)
	}
	if !strings.Contains(p.Warnings[0], "NOT being applied") {
		t.Fatalf("warning = %q", p.Warnings[0])
	}
	if !p.SendChecksum {
		t.Fatal("checksum headers are still valid against AWS without deep archive")
	}
}

func TestPolicyWarnsOnNonArchivalStorageClass(t *testing.T) {
	p := BuildObjectPolicy(PolicyInput{
		Provider:     config.ProviderAWS,
		DeepArchive:  true,
		StorageClass: "STANDARD_IA",
		ChecksumHex:  sampleChecksum,
	})
	if p.StorageClass != "STANDARD_IA" {
		t.Fatalf("StorageClass = %q", p.StorageClass)
	}
	if len(p.Warnings) != 1 || !strings.Contains(p.Warnings[0], "not an archival class") {
		t.Fatalf("expected a non-archival warning, got %v", p.Warnings)
	}
}

func TestPolicyCustomArchivalClassIsQuiet(t *testing.T) {
	p := BuildObjectPolicy(PolicyInput{
		Provider:     config.ProviderAWS,
		DeepArchive:  true,
		StorageClass: "glacier", // case and spacing are normalised
		ChecksumHex:  sampleChecksum,
	})
	if p.StorageClass != "GLACIER" {
		t.Fatalf("StorageClass = %q, want GLACIER", p.StorageClass)
	}
	if len(p.Warnings) != 0 {
		t.Fatalf("GLACIER is archival, no warning expected: %v", p.Warnings)
	}
}

func TestIsArchiveClass(t *testing.T) {
	for class, want := range map[string]bool{
		"DEEP_ARCHIVE": true,
		"deep_archive": true,
		"GLACIER":      true,
		"GLACIER_IR":   false,
		"STANDARD":     false,
		"STANDARD_IA":  false,
		"":             false,
	} {
		if got := IsArchiveClass(class); got != want {
			t.Fatalf("IsArchiveClass(%q) = %v, want %v", class, got, want)
		}
	}
}

func TestBuildPutObjectInputForAWS(t *testing.T) {
	p := BuildObjectPolicy(PolicyInput{
		Provider: config.ProviderAWS, DeepArchive: true, ChecksumHex: sampleChecksum, BundleID: "b1",
	})

	t.Run("single part", func(t *testing.T) {
		in := BuildPutObjectInput("bucket", "bundles/1.arkiv", strings.NewReader("x"), 1, p, false)

		if in.StorageClass != types.StorageClassDeepArchive {
			t.Fatalf("StorageClass = %q, want DEEP_ARCHIVE", in.StorageClass)
		}
		if in.ChecksumAlgorithm != types.ChecksumAlgorithmSha256 {
			t.Fatalf("ChecksumAlgorithm = %q, want SHA256", in.ChecksumAlgorithm)
		}
		if in.ChecksumSHA256 == nil {
			t.Fatal("a single-part AWS upload must carry the whole-object checksum")
		}
		raw, err := base64.StdEncoding.DecodeString(*in.ChecksumSHA256)
		if err != nil {
			t.Fatalf("ChecksumSHA256 is not base64: %v", err)
		}
		if hex.EncodeToString(raw) != sampleChecksum {
			t.Fatalf("ChecksumSHA256 decodes to %s, want %s", hex.EncodeToString(raw), sampleChecksum)
		}
		if in.Metadata["sha256"] != sampleChecksum {
			t.Fatalf("metadata sha256 = %q", in.Metadata["sha256"])
		}
	})

	t.Run("multipart", func(t *testing.T) {
		in := BuildPutObjectInput("bucket", "bundles/1.arkiv", strings.NewReader("x"), 1<<30, p, true)

		if in.ChecksumAlgorithm != types.ChecksumAlgorithmSha256 {
			t.Fatalf("ChecksumAlgorithm = %q, want SHA256", in.ChecksumAlgorithm)
		}
		// S3 expects a checksum-of-checksums for multipart uploads, so the
		// whole-object digest must not be sent here.
		if in.ChecksumSHA256 != nil {
			t.Fatalf("multipart uploads must not set ChecksumSHA256, got %q", *in.ChecksumSHA256)
		}
		if in.Metadata["sha256"] != sampleChecksum {
			t.Fatal("the whole-object digest must still travel as metadata")
		}
	})
}

func TestBuildPutObjectInputForMinIOOmitsEverythingGlacier(t *testing.T) {
	p := BuildObjectPolicy(PolicyInput{
		Provider: config.ProviderMinIO, DeepArchive: true, ChecksumHex: sampleChecksum, BundleID: "b1",
	})
	in := BuildPutObjectInput("bucket", "bundles/1.arkiv", strings.NewReader("x"), 1, p, false)

	if in.StorageClass != "" {
		t.Fatalf("StorageClass = %q; MinIO rejects Glacier classes so the field must be absent", in.StorageClass)
	}
	if in.ChecksumAlgorithm != "" {
		t.Fatalf("ChecksumAlgorithm = %q; must be absent for MinIO", in.ChecksumAlgorithm)
	}
	if in.ChecksumSHA256 != nil {
		t.Fatalf("ChecksumSHA256 = %q; must be absent for MinIO", *in.ChecksumSHA256)
	}
	if in.Metadata["sha256"] != sampleChecksum {
		t.Fatal("the checksum must still be recorded as metadata")
	}
	if *in.Bucket != "bucket" || *in.Key != "bundles/1.arkiv" {
		t.Fatalf("bucket/key = %q/%q", *in.Bucket, *in.Key)
	}
}

// warnCollector captures the warnings a Client prints.
type warnCollector struct{ lines []string }

func (w *warnCollector) warn(format string, args ...any) {
	w.lines = append(w.lines, strings.TrimSpace(fmt.Sprintf(format, args...)))
}

func TestClientWarnsOncePerRunForMinIO(t *testing.T) {
	w := &warnCollector{}
	c, err := New(context.Background(), Options{
		Provider:  config.ProviderMinIO,
		Endpoint:  "http://127.0.0.1:9000",
		Bucket:    "test",
		Region:    "us-east-1",
		AccessKey: "a", SecretKey: "b",
		DeepArchive: true,
		Warn:        w.warn,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	for i := 0; i < 3; i++ {
		p := c.policyFor(sampleChecksum, "b1")
		if p.StorageClass != "" || p.SendChecksum {
			t.Fatalf("MinIO policy leaked Glacier fields: %+v", p)
		}
	}
	if len(w.lines) != 1 {
		t.Fatalf("expected the warning once per run, got %d: %v", len(w.lines), w.lines)
	}
	if !strings.Contains(w.lines[0], "MinIO") {
		t.Fatalf("warning = %q", w.lines[0])
	}
}

func TestClientDoesNotWarnForAWSDeepArchive(t *testing.T) {
	w := &warnCollector{}
	c, err := New(context.Background(), Options{
		Provider:  config.ProviderAWS,
		Bucket:    "test",
		Region:    "eu-central-1",
		AccessKey: "a", SecretKey: "b",
		DeepArchive: true,
		Warn:        w.warn,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p := c.policyFor(sampleChecksum, "b1")
	if p.StorageClass != DeepArchiveClass || !p.SendChecksum {
		t.Fatalf("AWS policy = %+v", p)
	}
	if len(w.lines) != 0 {
		t.Fatalf("no warning expected, got %v", w.lines)
	}
}

func TestClientKeyBuildsPrefixedObjectNames(t *testing.T) {
	for _, tc := range []struct{ prefix, name, want string }{
		{"bundles/", "1.arkiv", "bundles/1.arkiv"},
		{"bundles", "1.arkiv", "bundles/1.arkiv"},
		{"", "1.arkiv", "1.arkiv"},
		{"a/b/", "1.arkiv", "a/b/1.arkiv"},
	} {
		c := &Client{opts: Options{Prefix: tc.prefix}}
		if got := c.Key(tc.name); got != tc.want {
			t.Fatalf("Key(%q) with prefix %q = %q, want %q", tc.name, tc.prefix, got, tc.want)
		}
	}
}

func TestObjectInfoArchivedState(t *testing.T) {
	cases := []struct {
		name     string
		info     ObjectInfo
		archived bool
	}{
		{"standard", ObjectInfo{StorageClass: "STANDARD"}, false},
		{"deep archive, untouched", ObjectInfo{StorageClass: "DEEP_ARCHIVE"}, true},
		{"deep archive, restoring", ObjectInfo{StorageClass: "DEEP_ARCHIVE", Restore: `ongoing-request="true"`}, true},
		{"deep archive, restored", ObjectInfo{StorageClass: "DEEP_ARCHIVE", Restore: `ongoing-request="false", expiry-date="Fri, 01 Jan 2027 00:00:00 GMT"`}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.info.Archived(); got != tc.archived {
				t.Fatalf("Archived() = %v, want %v", got, tc.archived)
			}
		})
	}
}

func TestOptionsDefaults(t *testing.T) {
	o := Options{Endpoint: "http://localhost:9000", Bucket: "b"}
	o.applyDefaults()
	if o.Provider != config.ProviderMinIO {
		t.Fatalf("an endpoint should imply MinIO, got %q", o.Provider)
	}
	if !o.ForcePathStyle {
		t.Fatal("MinIO needs path-style addressing")
	}
	if o.Region == "" || o.PartSize == 0 || o.Concurrency == 0 || o.MaxRetries == 0 {
		t.Fatalf("defaults not filled: %+v", o)
	}

	aws := Options{Bucket: "b"}
	aws.applyDefaults()
	if aws.Provider != config.ProviderAWS {
		t.Fatalf("no endpoint should imply AWS, got %q", aws.Provider)
	}
	if aws.StorageClass != DeepArchiveClass {
		t.Fatalf("default storage class = %q", aws.StorageClass)
	}
}

func TestIsPermanentClassifiesErrors(t *testing.T) {
	cases := map[string]bool{
		"NoSuchBucket":        true,
		"InvalidStorageClass": true,
		"AccessDenied":        true,
		"SlowDown":            false,
		"RequestTimeout":      false,
		"InternalError":       false,
	}
	for code, want := range cases {
		err := &smithy.GenericAPIError{Code: code, Message: code}
		if got := IsPermanent(err); got != want {
			t.Fatalf("IsPermanent(%s) = %v, want %v", code, got, want)
		}
	}
	if IsPermanent(nil) {
		t.Fatal("IsPermanent(nil) must be false")
	}
	if IsPermanent(errors.New("plain error")) {
		t.Fatal("a non-API error is not permanent")
	}
}
