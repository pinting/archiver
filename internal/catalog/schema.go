package catalog

// schemaVersion is bumped whenever the statements below change shape.
const schemaVersion = 1

// schema is intentionally append-only: nothing in arkiv ever deletes a file
// row or a bundle entry. A file that disappears from disk keeps its row (and
// stays restorable from whichever bundle holds its content); re-appearing
// content is recognised by hash and is never archived twice.
var schema = []string{
	`CREATE TABLE IF NOT EXISTS meta (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`,

	`CREATE TABLE IF NOT EXISTS files (
		id           INTEGER PRIMARY KEY AUTOINCREMENT,
		path         TEXT    NOT NULL UNIQUE,
		name_lower   TEXT    NOT NULL,
		size         INTEGER NOT NULL,
		mtime        INTEGER NOT NULL,
		hash         TEXT,
		hashed_size  INTEGER,
		hashed_mtime INTEGER,
		first_seen   INTEGER NOT NULL,
		last_seen    INTEGER NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_files_hash ON files(hash)`,
	`CREATE INDEX IF NOT EXISTS idx_files_name_lower ON files(name_lower)`,

	`CREATE TABLE IF NOT EXISTS bundles (
		id            INTEGER PRIMARY KEY AUTOINCREMENT,
		seq           INTEGER NOT NULL UNIQUE,
		bundle_id     TEXT    NOT NULL UNIQUE,
		key_b64       TEXT    NOT NULL,
		state         TEXT    NOT NULL,
		compression   TEXT    NOT NULL DEFAULT 'gzip',
		object_key    TEXT,
		bucket        TEXT,
		provider      TEXT,
		storage_class TEXT,
		local_path    TEXT,
		file_count    INTEGER NOT NULL DEFAULT 0,
		plain_bytes   INTEGER NOT NULL DEFAULT 0,
		cipher_bytes  INTEGER NOT NULL DEFAULT 0,
		checksum      TEXT,
		oversize      INTEGER NOT NULL DEFAULT 0,
		created_at    INTEGER NOT NULL,
		packed_at     INTEGER,
		uploaded_at   INTEGER
	)`,

	`CREATE TABLE IF NOT EXISTS bundle_entries (
		bundle_ref INTEGER NOT NULL REFERENCES bundles(id),
		position   INTEGER NOT NULL,
		hash       TEXT    NOT NULL,
		path       TEXT    NOT NULL,
		size       INTEGER NOT NULL,
		PRIMARY KEY (bundle_ref, position)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_entries_hash ON bundle_entries(hash)`,
	`CREATE INDEX IF NOT EXISTS idx_entries_path ON bundle_entries(path)`,
}
