// Package catalog stores what has been seen on disk and where each file's
// content ended up inside the archived bundles.
package catalog

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// BundleState tracks a bundle through its lifecycle.
type BundleState string

const (
	// StatePlanned means the bundle's contents were chosen but not written.
	StatePlanned BundleState = "planned"
	// StatePacked means the encrypted bundle exists locally.
	StatePacked BundleState = "packed"
	// StateUploaded means the bundle reached object storage.
	StateUploaded BundleState = "uploaded"
)

// Catalog is a handle on the arkiv database.
type Catalog struct {
	db   *sql.DB
	path string
}

// FileRow is one tracked path on disk.
type FileRow struct {
	ID    int64
	Path  string
	Size  int64
	MTime int64
	Hash  string
}

// Bundle is one archived bundle.
type Bundle struct {
	ID           int64
	Seq          int64
	BundleID     string
	KeyB64       string
	State        BundleState
	Compression  string
	ObjectKey    string
	Bucket       string
	Provider     string
	StorageClass string
	LocalPath    string
	FileCount    int64
	PlainBytes   int64
	CipherBytes  int64
	Checksum     string
	Oversize     bool
	CreatedAt    int64
	PackedAt     int64
	UploadedAt   int64
}

// Content is a unique piece of file content waiting to be archived.
type Content struct {
	Hash string
	Path string
	Size int64
}

// Open opens (creating if needed) the catalog at path and applies the schema.
func Open(path string) (*Catalog, error) {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	for _, pragma := range []string{
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = NORMAL",
		"PRAGMA foreign_keys = ON",
		"PRAGMA busy_timeout = 10000",
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("catalog: %s: %w", pragma, err)
		}
	}
	c := &Catalog{db: db, path: path}
	if err := c.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return c, nil
}

func (c *Catalog) migrate() error {
	tx, err := c.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stmt := range schema {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("catalog: applying schema: %w", err)
		}
	}
	if _, err := tx.Exec(
		`INSERT INTO meta (key, value) VALUES ('schema_version', ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		fmt.Sprint(schemaVersion),
	); err != nil {
		return err
	}
	if _, err := tx.Exec(
		`INSERT OR IGNORE INTO meta (key, value) VALUES ('created_at', ?)`,
		fmt.Sprint(time.Now().Unix()),
	); err != nil {
		return err
	}
	return tx.Commit()
}

// Close releases the database handle.
func (c *Catalog) Close() error { return c.db.Close() }

// DB exposes the underlying handle for callers that need raw access.
func (c *Catalog) DB() *sql.DB { return c.db }

// Path returns the database file path.
func (c *Catalog) Path() string { return c.path }

// Backup copies the database file next to itself with a timestamp suffix.
func (c *Catalog) Backup() (string, error) {
	if _, err := os.Stat(c.path); errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	// In WAL mode the recent writes live in the -wal sidecar, so fold them
	// into the main database file before copying it.
	if _, err := c.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return "", fmt.Errorf("catalog: checkpointing before backup: %w", err)
	}
	dst := fmt.Sprintf("%s.%d.bak", c.path, time.Now().Unix())
	in, err := os.Open(c.path)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return "", err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return "", err
	}
	return dst, out.Sync()
}

// --- scanning -------------------------------------------------------------

// Lookup returns the stored row for a path, or nil when it is unknown.
func (c *Catalog) Lookup(path string) (*FileRow, error) {
	var row FileRow
	var hash sql.NullString
	var hashedSize, hashedMTime sql.NullInt64
	err := c.db.QueryRow(
		`SELECT id, path, size, mtime, hash, hashed_size, hashed_mtime FROM files WHERE path = ?`,
		path,
	).Scan(&row.ID, &row.Path, &row.Size, &row.MTime, &hash, &hashedSize, &hashedMTime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// A stored hash only counts if it was taken from the same size and mtime
	// we are looking at now. Otherwise the file changed and must be rehashed.
	if hash.Valid && hashedSize.Valid && hashedMTime.Valid &&
		hashedSize.Int64 == row.Size && hashedMTime.Int64 == row.MTime {
		row.Hash = hash.String
	}
	return &row, nil
}

// Seen records that a path exists with the given size and mtime, without
// touching its hash. Returns the cached hash when it is still valid for this
// size/mtime pair, which is what lets the scanner skip rehashing.
func (c *Catalog) Seen(tx *sql.Tx, path string, size, mtime, now int64) (string, error) {
	var id int64
	var hash sql.NullString
	var hashedSize, hashedMTime sql.NullInt64
	err := tx.QueryRow(
		`SELECT id, hash, hashed_size, hashed_mtime FROM files WHERE path = ?`, path,
	).Scan(&id, &hash, &hashedSize, &hashedMTime)

	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err := tx.Exec(
			`INSERT INTO files (path, name_lower, size, mtime, first_seen, last_seen)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			path, strings.ToLower(filepath.Base(path)), size, mtime, now, now,
		)
		return "", err
	case err != nil:
		return "", err
	}

	if _, err := tx.Exec(
		`UPDATE files SET size = ?, mtime = ?, last_seen = ? WHERE id = ?`,
		size, mtime, now, id,
	); err != nil {
		return "", err
	}
	if hash.Valid && hashedSize.Valid && hashedMTime.Valid &&
		hashedSize.Int64 == size && hashedMTime.Int64 == mtime {
		return hash.String, nil
	}
	return "", nil
}

// SetHash stores a freshly computed digest together with the size and mtime it
// was computed from.
func (c *Catalog) SetHash(tx *sql.Tx, path, hash string, size, mtime int64) error {
	_, err := tx.Exec(
		`UPDATE files SET hash = ?, hashed_size = ?, hashed_mtime = ? WHERE path = ?`,
		hash, size, mtime, path,
	)
	return err
}

// Begin starts a transaction.
func (c *Catalog) Begin() (*sql.Tx, error) { return c.db.Begin() }

// --- planning -------------------------------------------------------------

// PendingContent lists unique file contents that are hashed but not yet part of
// any bundle, largest first. Content shared by several paths appears once.
func (c *Catalog) PendingContent() ([]Content, error) {
	rows, err := c.db.Query(`
		SELECT f.hash, MIN(f.path), MAX(f.size)
		FROM files f
		WHERE f.hash IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM bundle_entries be WHERE be.hash = f.hash)
		GROUP BY f.hash
		ORDER BY MAX(f.size) DESC, f.hash
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Content
	for rows.Next() {
		var ct Content
		if err := rows.Scan(&ct.Hash, &ct.Path, &ct.Size); err != nil {
			return nil, err
		}
		out = append(out, ct)
	}
	return out, rows.Err()
}

// NextSeq returns the next human-friendly bundle number.
func (c *Catalog) NextSeq() (int64, error) {
	var maxSeq sql.NullInt64
	if err := c.db.QueryRow(`SELECT MAX(seq) FROM bundles`).Scan(&maxSeq); err != nil {
		return 0, err
	}
	if !maxSeq.Valid {
		return 1, nil
	}
	return maxSeq.Int64 + 1, nil
}

// CreateBundle inserts a bundle row in the planned state and returns its id.
func (c *Catalog) CreateBundle(b *Bundle) (int64, error) {
	res, err := c.db.Exec(`
		INSERT INTO bundles (seq, bundle_id, key_b64, state, compression, object_key,
		                     bucket, provider, storage_class, oversize, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		b.Seq, b.BundleID, b.KeyB64, string(StatePlanned), b.Compression, b.ObjectKey,
		b.Bucket, b.Provider, b.StorageClass, boolToInt(b.Oversize), time.Now().Unix(),
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// RecordEntries writes the bundle's actual contents, taken from the manifest of
// the bundle that was really produced.
func (c *Catalog) RecordEntries(bundleRef int64, entries []Content) error {
	tx, err := c.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO bundle_entries (bundle_ref, position, hash, path, size) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for i, e := range entries {
		if _, err := stmt.Exec(bundleRef, i, e.Hash, e.Path, e.Size); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MarkPacked records the result of writing a bundle to local storage.
func (c *Catalog) MarkPacked(bundleRef int64, localPath, checksum string, fileCount, plainBytes, cipherBytes int64) error {
	_, err := c.db.Exec(`
		UPDATE bundles
		SET state = ?, local_path = ?, checksum = ?, file_count = ?,
		    plain_bytes = ?, cipher_bytes = ?, packed_at = ?
		WHERE id = ?`,
		string(StatePacked), localPath, checksum, fileCount, plainBytes, cipherBytes, time.Now().Unix(), bundleRef,
	)
	return err
}

// MarkUploaded records a successful upload.
func (c *Catalog) MarkUploaded(bundleRef int64, objectKey, bucket, provider, storageClass string) error {
	_, err := c.db.Exec(`
		UPDATE bundles
		SET state = ?, object_key = ?, bucket = ?, provider = ?, storage_class = ?, uploaded_at = ?
		WHERE id = ?`,
		string(StateUploaded), objectKey, bucket, provider, storageClass, time.Now().Unix(), bundleRef,
	)
	return err
}

// ClearLocalPath forgets the staged file after it has been removed.
func (c *Catalog) ClearLocalPath(bundleRef int64) error {
	_, err := c.db.Exec(`UPDATE bundles SET local_path = NULL WHERE id = ?`, bundleRef)
	return err
}

const bundleColumns = `id, seq, bundle_id, key_b64, state, compression,
	COALESCE(object_key,''), COALESCE(bucket,''), COALESCE(provider,''),
	COALESCE(storage_class,''), COALESCE(local_path,''), file_count,
	plain_bytes, cipher_bytes, COALESCE(checksum,''), oversize,
	created_at, COALESCE(packed_at,0), COALESCE(uploaded_at,0)`

func scanBundle(s interface{ Scan(...any) error }) (*Bundle, error) {
	var b Bundle
	var state string
	var oversize int
	err := s.Scan(&b.ID, &b.Seq, &b.BundleID, &b.KeyB64, &state, &b.Compression,
		&b.ObjectKey, &b.Bucket, &b.Provider, &b.StorageClass, &b.LocalPath, &b.FileCount,
		&b.PlainBytes, &b.CipherBytes, &b.Checksum, &oversize,
		&b.CreatedAt, &b.PackedAt, &b.UploadedAt)
	if err != nil {
		return nil, err
	}
	b.State = BundleState(state)
	b.Oversize = oversize != 0
	return &b, nil
}

// Bundles returns every bundle, oldest first.
func (c *Catalog) Bundles() ([]*Bundle, error) {
	rows, err := c.db.Query(`SELECT ` + bundleColumns + ` FROM bundles ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Bundle
	for rows.Next() {
		b, err := scanBundle(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// BundlesInState returns bundles matching a state, oldest first.
func (c *Catalog) BundlesInState(state BundleState) ([]*Bundle, error) {
	rows, err := c.db.Query(`SELECT `+bundleColumns+` FROM bundles WHERE state = ? ORDER BY seq`, string(state))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Bundle
	for rows.Next() {
		b, err := scanBundle(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// BundleBySeq looks a bundle up by its number.
func (c *Catalog) BundleBySeq(seq int64) (*Bundle, error) {
	return scanBundle(c.db.QueryRow(`SELECT `+bundleColumns+` FROM bundles WHERE seq = ?`, seq))
}

// BundleByID looks a bundle up by its hex identifier.
func (c *Catalog) BundleByID(id string) (*Bundle, error) {
	return scanBundle(c.db.QueryRow(`SELECT `+bundleColumns+` FROM bundles WHERE bundle_id = ?`, id))
}

// BundleEntries lists the contents of a bundle in packing order.
func (c *Catalog) BundleEntries(bundleRef int64) ([]Content, error) {
	rows, err := c.db.Query(`SELECT hash, path, size FROM bundle_entries WHERE bundle_ref = ? ORDER BY position`, bundleRef)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Content
	for rows.Next() {
		var ct Content
		if err := rows.Scan(&ct.Hash, &ct.Path, &ct.Size); err != nil {
			return nil, err
		}
		out = append(out, ct)
	}
	return out, rows.Err()
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
