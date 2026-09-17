// Package scan walks the configured source roots and keeps the catalog's view
// of the filesystem up to date.
package scan

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"arkiv/internal/catalog"
)

// Options controls a scan.
type Options struct {
	Roots          []string
	Exclude        []string
	FollowSymlinks bool
	MinFileSize    int64
	Workers        int
	// Progress, when set, is called periodically with a human-readable line.
	Progress func(string)
}

// Result summarises a scan.
type Result struct {
	// Seen is the number of regular files visited.
	Seen int64
	// Added is the number of paths the catalog had never seen.
	Added int64
	// Hashed is the number of files whose digest was computed in this run.
	Hashed int64
	// Reused is the number of files whose stored digest was still valid, so
	// no rehashing happened.
	Reused int64
	// Errors is the number of files that could not be read.
	Errors int64
	Bytes  int64
	// HashedBytes is how much data was actually read for hashing.
	HashedBytes int64
	Duration    time.Duration
}

// candidate is a file that the walk found and the catalog could not vouch for.
type candidate struct {
	path  string
	size  int64
	mtime int64
}

type hashed struct {
	candidate
	digest string
	err    error
}

// Run performs the two phases of a scan: first build the list of files and
// update the catalog's notion of what exists, then hash only the files whose
// size or modification time changed (or that were never hashed).
func Run(cat *catalog.Catalog, opts Options) (*Result, error) {
	start := time.Now()
	if opts.Workers <= 0 {
		opts.Workers = runtime.NumCPU()
	}
	progress := opts.Progress
	if progress == nil {
		progress = func(string) {}
	}
	res := &Result{}

	// --- phase 1: enumerate -------------------------------------------------
	progress("scan: building file list")
	todo, err := enumerate(cat, opts, res, progress)
	if err != nil {
		return nil, err
	}
	progress(fmt.Sprintf("scan: %d files seen, %d already hashed, %d to hash",
		res.Seen, res.Reused, len(todo)))

	// --- phase 2: hash ------------------------------------------------------
	if len(todo) > 0 {
		if err := hashAll(cat, todo, opts, res, progress); err != nil {
			return nil, err
		}
	}

	res.Duration = time.Since(start)
	return res, nil
}

// enumerate walks the roots, records every file in the catalog and returns the
// ones that still need a digest.
func enumerate(cat *catalog.Catalog, opts Options, res *Result, progress func(string)) ([]candidate, error) {
	tx, err := cat.Begin()
	if err != nil {
		return nil, err
	}
	committed := false
	defer func() {
		if !committed {
			tx.Rollback()
		}
	}()

	now := time.Now().Unix()
	var todo []candidate
	batch := 0

	for _, root := range opts.Roots {
		walkErr := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				res.Errors++
				progress(fmt.Sprintf("scan: cannot access %s: %v", path, err))
				if info != nil && info.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if excluded(path, info, opts.Exclude) {
				if info.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if info.Mode()&os.ModeSymlink != 0 && !opts.FollowSymlinks {
				return nil
			}
			if !info.Mode().IsRegular() {
				return nil
			}
			if opts.MinFileSize > 0 && info.Size() < opts.MinFileSize {
				return nil
			}

			c := candidate{path: path, size: info.Size(), mtime: info.ModTime().Unix()}
			res.Seen++
			res.Bytes += c.size

			cached, err := cat.Seen(tx, c.path, c.size, c.mtime, now)
			if err != nil {
				return err
			}
			if cached != "" {
				// Size and mtime are unchanged since the digest was taken, so
				// the file does not need to be read again.
				res.Reused++
			} else {
				todo = append(todo, c)
			}

			batch++
			if batch%2000 == 0 {
				if err := tx.Commit(); err != nil {
					return err
				}
				newTx, err := cat.Begin()
				if err != nil {
					return err
				}
				tx = newTx
				progress(fmt.Sprintf("scan: %d files listed", res.Seen))
			}
			return nil
		})
		if walkErr != nil {
			return nil, fmt.Errorf("scan: walking %s: %w", root, walkErr)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	committed = true
	return todo, nil
}

// hashAll computes digests concurrently and writes them back in batches.
func hashAll(cat *catalog.Catalog, todo []candidate, opts Options, res *Result, progress func(string)) error {
	jobs := make(chan candidate)
	results := make(chan hashed, opts.Workers*2)

	var wg sync.WaitGroup
	for i := 0; i < opts.Workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c := range jobs {
				digest, err := HashFile(c.path)
				results <- hashed{candidate: c, digest: digest, err: err}
			}
		}()
	}
	go func() {
		for _, c := range todo {
			jobs <- c
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()

	tx, err := cat.Begin()
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			tx.Rollback()
		}
	}()

	batch := 0
	for h := range results {
		if h.err != nil {
			res.Errors++
			progress(fmt.Sprintf("scan: cannot hash %s: %v", h.path, h.err))
			continue
		}
		if err := cat.SetHash(tx, h.path, h.digest, h.size, h.mtime); err != nil {
			return err
		}
		res.Hashed++
		res.HashedBytes += h.size
		batch++
		if batch%500 == 0 {
			if err := tx.Commit(); err != nil {
				return err
			}
			if tx, err = cat.Begin(); err != nil {
				return err
			}
			progress(fmt.Sprintf("scan: hashed %d/%d files", res.Hashed, len(todo)))
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

// HashFile returns the hex SHA-256 of a file's contents.
func HashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// excluded reports whether a path matches one of the exclusion patterns. A
// pattern ending in "/" matches a directory name anywhere in the tree;
// otherwise the pattern is matched against the base name as a shell glob.
func excluded(path string, info os.FileInfo, patterns []string) bool {
	base := filepath.Base(path)
	for _, p := range patterns {
		if p == "" {
			continue
		}
		if strings.HasSuffix(p, "/") {
			if info.IsDir() && base == strings.TrimSuffix(p, "/") {
				return true
			}
			continue
		}
		if ok, _ := filepath.Match(p, base); ok {
			return true
		}
	}
	return false
}
