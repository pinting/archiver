package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParseByteSize(t *testing.T) {
	cases := map[string]int64{
		"1024":   1024,
		"1KiB":   1024,
		"1 KiB":  1024,
		"20GiB":  20 << 30,
		"1MB":    1000 * 1000,
		"2G":     2 << 30,
		"512":    512,
		"1.5MiB": 1572864,
		"":       0,
	}
	for in, want := range cases {
		got, err := ParseByteSize(in)
		if err != nil {
			t.Fatalf("ParseByteSize(%q): %v", in, err)
		}
		if got != want {
			t.Fatalf("ParseByteSize(%q) = %d, want %d", in, got, want)
		}
	}
	if _, err := ParseByteSize("banana"); err == nil {
		t.Fatal("expected an error for a nonsense size")
	}
}

func TestHumanSize(t *testing.T) {
	cases := map[int64]string{
		512:      "512 B",
		1024:     "1.00 KiB",
		20 << 30: "20.00 GiB",
		1536:     "1.50 KiB",
	}
	for in, want := range cases {
		if got := HumanSize(in); got != want {
			t.Fatalf("HumanSize(%d) = %q, want %q", in, got, want)
		}
	}
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "arkiv.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return path
}

func TestLoadAppliesDefaultsAndResolvesPaths(t *testing.T) {
	path := writeConfig(t, `
source:
  roots:
    - /tmp/data
bundle:
  target_size: 5GiB
storage:
  bucket: my-bucket
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Bundle.TargetSize.Int64() != 5<<30 {
		t.Fatalf("target_size = %d", cfg.Bundle.TargetSize.Int64())
	}
	if cfg.Database != filepath.Join(filepath.Dir(path), "arkiv.db") {
		t.Fatalf("database = %q, want it resolved next to the config", cfg.Database)
	}
	if cfg.Bundle.StagingDir != filepath.Join(filepath.Dir(path), "staging") {
		t.Fatalf("staging_dir = %q", cfg.Bundle.StagingDir)
	}
	if cfg.Storage.Provider != ProviderAWS {
		t.Fatalf("provider = %q, want aws when no endpoint is set", cfg.Storage.Provider)
	}
	if !cfg.Gzip() {
		t.Fatal("gzip should be the default compression")
	}
	if cfg.Scan.Workers == 0 || cfg.Storage.MaxRetries == 0 {
		t.Fatalf("defaults not applied: %+v", cfg)
	}
}

func TestEndpointImpliesMinIOAndPathStyle(t *testing.T) {
	path := writeConfig(t, `
storage:
  endpoint: http://127.0.0.1:9000
  bucket: test
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Storage.Provider != ProviderMinIO {
		t.Fatalf("provider = %q, want minio", cfg.Storage.Provider)
	}
	if !cfg.Storage.ForcePathStyle {
		t.Fatal("MinIO needs path-style addressing")
	}
}

func TestExplicitProviderWins(t *testing.T) {
	path := writeConfig(t, `
storage:
  provider: aws
  endpoint: http://gateway.internal:9000
  bucket: test
`)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Storage.Provider != ProviderAWS {
		t.Fatalf("an explicit provider must win, got %q", cfg.Storage.Provider)
	}
}

func TestLoadRejectsBadValues(t *testing.T) {
	for name, body := range map[string]string{
		"zero target":      "bundle:\n  target_size: 0\n",
		"bad compression":  "bundle:\n  compression: lzma\n",
		"unknown provider": "storage:\n  provider: azure\n",
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(writeConfig(t, body)); err == nil {
				t.Fatalf("expected %s to be rejected", name)
			}
		})
	}
}

func TestExampleConfigIsValid(t *testing.T) {
	cfg, err := Load(writeConfig(t, Example))
	if err != nil {
		t.Fatalf("the bundled example config must load: %v", err)
	}
	if cfg.Bundle.TargetSize.Int64() != 20<<30 {
		t.Fatalf("example target_size = %s", cfg.Bundle.TargetSize)
	}
	if !cfg.Storage.DeepArchive {
		t.Fatal("the example should request deep archive by default")
	}
	if cfg.Storage.PartSize.Int64() != 64<<20 {
		t.Fatalf("example part_size = %d", cfg.Storage.PartSize.Int64())
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(filepath.Join(t.TempDir(), "nope.yaml")); !os.IsNotExist(err) {
		t.Fatalf("expected a not-exist error, got %v", err)
	}
}
