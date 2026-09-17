// Package config loads and validates the arkiv configuration file.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// ByteSize is a byte count that accepts human-friendly YAML values such as
// "20GiB", "512MB" or a plain integer.
type ByteSize int64

// UnmarshalYAML implements yaml.Unmarshaler.
func (b *ByteSize) UnmarshalYAML(value *yaml.Node) error {
	var raw string
	if err := value.Decode(&raw); err != nil {
		var n int64
		if err2 := value.Decode(&n); err2 != nil {
			return err
		}
		*b = ByteSize(n)
		return nil
	}
	parsed, err := ParseByteSize(raw)
	if err != nil {
		return err
	}
	*b = ByteSize(parsed)
	return nil
}

// Int64 returns the size in bytes.
func (b ByteSize) Int64() int64 { return int64(b) }

// String renders the size using binary units.
func (b ByteSize) String() string { return HumanSize(int64(b)) }

var unitTable = []struct {
	suffix string
	mult   int64
}{
	{"KIB", 1 << 10}, {"MIB", 1 << 20}, {"GIB", 1 << 30}, {"TIB", 1 << 40},
	{"KB", 1000}, {"MB", 1000 * 1000}, {"GB", 1000 * 1000 * 1000}, {"TB", 1000 * 1000 * 1000 * 1000},
	{"K", 1 << 10}, {"M", 1 << 20}, {"G", 1 << 30}, {"T", 1 << 40},
	{"B", 1},
}

// ParseByteSize converts a size string such as "20GiB" into bytes.
func ParseByteSize(s string) (int64, error) {
	t := strings.ToUpper(strings.TrimSpace(s))
	if t == "" {
		return 0, nil
	}
	for _, u := range unitTable {
		if strings.HasSuffix(t, u.suffix) {
			num := strings.TrimSpace(strings.TrimSuffix(t, u.suffix))
			f, err := strconv.ParseFloat(num, 64)
			if err != nil {
				return 0, fmt.Errorf("config: invalid size %q: %w", s, err)
			}
			return int64(f * float64(u.mult)), nil
		}
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("config: invalid size %q", s)
	}
	return n, nil
}

// HumanSize renders a byte count with binary units.
func HumanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit && exp < 4; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}

// Provider identifies the object-storage backend.
type Provider string

const (
	// ProviderAWS is real Amazon S3, where Glacier storage classes apply.
	ProviderAWS Provider = "aws"
	// ProviderMinIO is a MinIO (or other S3-compatible) endpoint, where
	// Glacier storage classes and AWS checksum headers are not accepted.
	ProviderMinIO Provider = "minio"
)

// SourceConfig describes what to scan.
type SourceConfig struct {
	Roots          []string `yaml:"roots"`
	Exclude        []string `yaml:"exclude"`
	FollowSymlinks bool     `yaml:"follow_symlinks"`
	MinFileSize    ByteSize `yaml:"min_file_size"`
}

// BundleConfig describes how bundles are built.
type BundleConfig struct {
	// TargetSize is the size a bundle aims for. Files larger than this are
	// packed alone and the resulting bundle simply exceeds it.
	TargetSize ByteSize `yaml:"target_size"`
	// MinSize suppresses a trailing under-filled bundle unless the caller
	// asks for a flush.
	MinSize     ByteSize `yaml:"min_size"`
	Compression string   `yaml:"compression"`
	GzipLevel   int      `yaml:"gzip_level"`
	ChunkSize   ByteSize `yaml:"chunk_size"`
	StagingDir  string   `yaml:"staging_dir"`
	// KeepLocal retains the staged bundle file after a successful upload.
	KeepLocal bool `yaml:"keep_local"`
}

// StorageConfig describes the object-storage target.
type StorageConfig struct {
	Provider Provider `yaml:"provider"`
	Endpoint string   `yaml:"endpoint"`
	Bucket   string   `yaml:"bucket"`
	Region   string   `yaml:"region"`
	Prefix   string   `yaml:"prefix"`
	// DeepArchive requests the Glacier Deep Archive storage class. It is only
	// ever sent to AWS; MinIO rejects it.
	DeepArchive bool `yaml:"deep_archive"`
	// StorageClass overrides the class used when DeepArchive is true.
	StorageClass string `yaml:"storage_class"`
	// ForcePathStyle addresses buckets as /bucket/key, which MinIO needs.
	ForcePathStyle bool `yaml:"force_path_style"`
	// CreateBucket creates the bucket when it is missing. Handy against a
	// local MinIO; left off for AWS, where an unexpected bucket name should
	// be an error rather than a new bucket.
	CreateBucket bool     `yaml:"create_bucket"`
	PartSize     ByteSize `yaml:"part_size"`
	Concurrency  int      `yaml:"concurrency"`
	MaxRetries   int      `yaml:"max_retries"`
}

// ScanConfig tunes the scanner.
type ScanConfig struct {
	Workers int `yaml:"workers"`
}

// Config is the whole configuration file.
type Config struct {
	Database string        `yaml:"database"`
	Source   SourceConfig  `yaml:"source"`
	Bundle   BundleConfig  `yaml:"bundle"`
	Storage  StorageConfig `yaml:"storage"`
	Scan     ScanConfig    `yaml:"scan"`
}

// Default returns a configuration with every field set to a usable value.
func Default() *Config {
	return &Config{
		Database: "arkiv.db",
		Source: SourceConfig{
			Exclude: []string{".git/", "*.tmp", "*.part"},
		},
		Bundle: BundleConfig{
			TargetSize:  ByteSize(20 << 30),
			MinSize:     0,
			Compression: "gzip",
			GzipLevel:   6,
			ChunkSize:   ByteSize(1 << 20),
			StagingDir:  "staging",
		},
		Storage: StorageConfig{
			// Provider is deliberately left empty: Normalize infers it from
			// whether an endpoint was configured, and an explicit value in
			// the file always wins.
			Region:       "us-east-1",
			Prefix:       "bundles/",
			DeepArchive:  true,
			StorageClass: "DEEP_ARCHIVE",
			PartSize:     ByteSize(64 << 20),
			Concurrency:  8,
			MaxRetries:   5,
		},
		Scan: ScanConfig{Workers: 8},
	}
}

// Load reads a YAML configuration file, filling unset fields from Default.
func Load(path string) (*Config, error) {
	cfg := Default()
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("config: parsing %s: %w", path, err)
	}
	if err := cfg.Normalize(filepath.Dir(path)); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Normalize resolves relative paths against base and validates the result.
func (c *Config) Normalize(base string) error {
	if c.Database == "" {
		c.Database = "arkiv.db"
	}
	if !filepath.IsAbs(c.Database) {
		c.Database = filepath.Join(base, c.Database)
	}
	if c.Bundle.StagingDir == "" {
		c.Bundle.StagingDir = "staging"
	}
	if !filepath.IsAbs(c.Bundle.StagingDir) {
		c.Bundle.StagingDir = filepath.Join(base, c.Bundle.StagingDir)
	}
	for i, r := range c.Source.Roots {
		abs, err := filepath.Abs(r)
		if err != nil {
			return err
		}
		c.Source.Roots[i] = abs
	}
	if c.Storage.Provider == "" {
		// An explicit endpoint almost always means a local MinIO.
		if c.Storage.Endpoint != "" {
			c.Storage.Provider = ProviderMinIO
		} else {
			c.Storage.Provider = ProviderAWS
		}
	}
	if c.Storage.Provider == ProviderMinIO {
		c.Storage.ForcePathStyle = true
	}
	if c.Storage.StorageClass == "" {
		c.Storage.StorageClass = "DEEP_ARCHIVE"
	}
	if c.Scan.Workers <= 0 {
		c.Scan.Workers = 8
	}
	if c.Bundle.TargetSize <= 0 {
		return fmt.Errorf("config: bundle.target_size must be positive")
	}
	switch c.Bundle.Compression {
	case "", "none", "gzip":
	default:
		return fmt.Errorf("config: bundle.compression must be gzip or none, got %q", c.Bundle.Compression)
	}
	switch c.Storage.Provider {
	case ProviderAWS, ProviderMinIO:
	default:
		return fmt.Errorf("config: storage.provider must be aws or minio, got %q", c.Storage.Provider)
	}
	return nil
}

// Gzip reports whether bundles should be compressed.
func (c *Config) Gzip() bool { return c.Bundle.Compression != "none" }

// Example is a documented configuration file used by `arkiv init-config`.
const Example = `# arkiv configuration
database: arkiv.db

source:
  roots:
    - /home/you/Music
  exclude:
    - ".git/"
    - "*.tmp"
    - "*.part"
  follow_symlinks: false
  min_file_size: 0

bundle:
  # Bundles aim for this size. A single file larger than the target is packed
  # on its own and the bundle simply exceeds it: files are never split.
  target_size: 20GiB
  # Do not emit a trailing under-filled bundle below this size unless --flush.
  min_size: 0
  compression: gzip   # gzip | none
  gzip_level: 6
  chunk_size: 1MiB
  staging_dir: staging
  keep_local: false

storage:
  provider: aws       # aws | minio
  endpoint: ""        # e.g. http://127.0.0.1:9000 for MinIO
  bucket: my-archive-bucket
  region: us-east-1
  prefix: bundles/
  # Glacier Deep Archive is only ever requested from AWS. Against MinIO these
  # fields are omitted, and arkiv prints a warning when they are not applied.
  deep_archive: true
  storage_class: DEEP_ARCHIVE
  force_path_style: false
  # Create the bucket if it does not exist. Useful against a local MinIO;
  # leave it off for AWS so that a typo does not silently make a new bucket.
  create_bucket: false
  part_size: 64MiB
  concurrency: 8
  max_retries: 5

scan:
  workers: 8
`
