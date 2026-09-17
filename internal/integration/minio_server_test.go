//go:build integration

package integration

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

const (
	minioUser     = "arkivadmin"
	minioPassword = "arkivsecret"
)

// minioServer is a MinIO process started for the duration of a test.
type minioServer struct {
	Endpoint  string
	AccessKey string
	SecretKey string
	cmd       *exec.Cmd
	logPath   string
}

// findMinIO locates a MinIO server binary. ARKIV_MINIO_BIN wins, then the
// repository's own .tools/bin, then PATH.
func findMinIO(t *testing.T) string {
	t.Helper()
	if p := os.Getenv("ARKIV_MINIO_BIN"); p != "" {
		if _, err := os.Stat(p); err == nil {
			return p
		}
		t.Fatalf("ARKIV_MINIO_BIN is set to %s but that file does not exist", p)
	}
	// ../../.. from internal/integration is the arkiv module root; MinIO is
	// built one level above it, next to the repository.
	candidates := []string{
		filepath.Join("..", "..", "..", ".tools", "bin", "minio"),
		filepath.Join("..", "..", ".tools", "bin", "minio"),
	}
	for _, c := range candidates {
		if abs, err := filepath.Abs(c); err == nil {
			if _, err := os.Stat(abs); err == nil {
				return abs
			}
		}
	}
	if p, err := exec.LookPath("minio"); err == nil {
		return p
	}
	t.Skip("no MinIO server binary found; set ARKIV_MINIO_BIN or build one into .tools/bin/minio")
	return ""
}

// freePort asks the kernel for an unused TCP port.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserving a port: %v", err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// startMinIO launches a single-node MinIO against a temporary data directory
// and waits for it to report healthy.
func startMinIO(t *testing.T) *minioServer {
	t.Helper()
	bin := findMinIO(t)

	dataDir := t.TempDir()
	apiPort := freePort(t)
	consolePort := freePort(t)
	logPath := filepath.Join(dataDir, "minio.log")

	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatalf("creating the MinIO log: %v", err)
	}

	cmd := exec.Command(bin, "server",
		"--address", fmt.Sprintf("127.0.0.1:%d", apiPort),
		"--console-address", fmt.Sprintf("127.0.0.1:%d", consolePort),
		filepath.Join(dataDir, "data"),
	)
	cmd.Env = append(os.Environ(),
		"MINIO_ROOT_USER="+minioUser,
		"MINIO_ROOT_PASSWORD="+minioPassword,
		// Keep the server quiet and self-contained.
		"MINIO_UPDATE=off",
		"MINIO_BROWSER=off",
	)
	cmd.Stdout = logFile
	cmd.Stderr = logFile

	if err := cmd.Start(); err != nil {
		t.Fatalf("starting MinIO: %v", err)
	}

	srv := &minioServer{
		Endpoint:  fmt.Sprintf("http://127.0.0.1:%d", apiPort),
		AccessKey: minioUser,
		SecretKey: minioPassword,
		cmd:       cmd,
		logPath:   logPath,
	}
	t.Cleanup(func() {
		srv.stop()
		logFile.Close()
		if t.Failed() {
			if out, err := os.ReadFile(logPath); err == nil {
				t.Logf("MinIO log:\n%s", out)
			}
		}
	})

	if err := srv.waitReady(30 * time.Second); err != nil {
		if out, readErr := os.ReadFile(logPath); readErr == nil {
			t.Logf("MinIO log:\n%s", out)
		}
		t.Fatalf("MinIO did not become ready: %v", err)
	}
	t.Logf("MinIO ready at %s", srv.Endpoint)
	return srv
}

func (s *minioServer) waitReady(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: time.Second}
	url := s.Endpoint + "/minio/health/live"
	var lastErr error
	for time.Now().Before(deadline) {
		if s.cmd.ProcessState != nil && s.cmd.ProcessState.Exited() {
			return fmt.Errorf("MinIO exited early: %s", s.cmd.ProcessState)
		}
		resp, err := client.Get(url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			lastErr = fmt.Errorf("health check returned %d", resp.StatusCode)
		} else {
			lastErr = err
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting for %s: %w", url, lastErr)
}

func (s *minioServer) stop() {
	if s.cmd == nil || s.cmd.Process == nil {
		return
	}
	_ = s.cmd.Process.Kill()
	done := make(chan struct{})
	go func() {
		_, _ = s.cmd.Process.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
}

// ctx returns a context with a generous per-test deadline.
func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	return ctx
}
