package catalog

import (
	"database/sql"
	"strings"
)

// Match is one file found by a search, together with the bundle holding its
// content (when it has been archived).
type Match struct {
	Path string
	Size int64
	Hash string

	// Archived reports whether this file's content is inside a bundle.
	Archived bool
	// BundleRef is the internal bundle row id, zero when not archived.
	BundleRef int64
	// BundleSeq is the human-facing bundle number.
	BundleSeq int64
	// BundleID is the bundle's hex identifier.
	BundleID string
	// ObjectKey is the object-storage key of the bundle.
	ObjectKey string
	// BundleState is the bundle's lifecycle state.
	BundleState BundleState
	// ArchivedAs is the path recorded inside the bundle. It differs from Path
	// when several paths share the same content and only one copy was packed.
	ArchivedAs string
	// Position is the file's index inside the bundle.
	Position int
}

// BundleHits groups search matches by the bundle that holds them.
type BundleHits struct {
	Bundle *Bundle
	Files  []Match
}

// likePattern turns a user query into a SQL LIKE pattern. Shell-style '*' and
// '?' are honoured; a query with no wildcard at all matches as a substring, so
// a partial file name is enough.
func likePattern(query string) string {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return "%"
	}
	if strings.ContainsAny(q, "*?") {
		q = strings.ReplaceAll(q, "%", `\%`)
		q = strings.ReplaceAll(q, "_", `\_`)
		q = strings.ReplaceAll(q, "*", "%")
		q = strings.ReplaceAll(q, "?", "_")
		return q
	}
	q = strings.ReplaceAll(q, "%", `\%`)
	q = strings.ReplaceAll(q, "_", `\_`)
	return "%" + q + "%"
}

const findSQL = `
	SELECT f.path, f.size, COALESCE(f.hash, ''),
	       COALESCE(b.id, 0), COALESCE(b.seq, 0), COALESCE(b.bundle_id, ''),
	       COALESCE(b.object_key, ''), COALESCE(b.state, ''),
	       COALESCE(be.path, ''), COALESCE(be.position, -1)
	FROM files f
	LEFT JOIN bundle_entries be ON be.hash = f.hash
	LEFT JOIN bundles b ON b.id = be.bundle_ref
	WHERE (f.name_lower LIKE ?1 ESCAPE '\' OR lower(f.path) LIKE ?1 ESCAPE '\')
`

// Find returns files whose name or path matches the query. The lookup goes
// through the content hash, so a file is reported as archived whenever its
// content sits in some bundle, even if a different path was the one packed.
func Find(c *Catalog, query string, archivedOnly bool, limit int) ([]Match, error) {
	sqlText := findSQL
	if archivedOnly {
		sqlText += " AND b.id IS NOT NULL"
	}
	sqlText += " ORDER BY f.path, b.seq"
	if limit > 0 {
		sqlText += " LIMIT " + itoa(limit)
	}

	rows, err := c.db.Query(sqlText, likePattern(query))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Match
	for rows.Next() {
		var m Match
		var state string
		if err := rows.Scan(&m.Path, &m.Size, &m.Hash, &m.BundleRef, &m.BundleSeq,
			&m.BundleID, &m.ObjectKey, &state, &m.ArchivedAs, &m.Position); err != nil {
			return nil, err
		}
		m.Archived = m.BundleRef != 0
		m.BundleState = BundleState(state)
		out = append(out, m)
	}
	return out, rows.Err()
}

// Find is the method form of the package-level Find.
func (c *Catalog) Find(query string, archivedOnly bool, limit int) ([]Match, error) {
	return Find(c, query, archivedOnly, limit)
}

// FindBundles answers the question "which bundles do I need in order to get the
// files matching this name?". Matches are grouped by bundle so a restore can
// fetch each bundle exactly once.
func (c *Catalog) FindBundles(query string) ([]BundleHits, error) {
	matches, err := c.Find(query, true, 0)
	if err != nil {
		return nil, err
	}
	order := make([]int64, 0, 8)
	grouped := make(map[int64]*BundleHits, 8)
	for _, m := range matches {
		hits, ok := grouped[m.BundleRef]
		if !ok {
			b, err := scanBundle(c.db.QueryRow(`SELECT `+bundleColumns+` FROM bundles WHERE id = ?`, m.BundleRef))
			if err != nil {
				return nil, err
			}
			hits = &BundleHits{Bundle: b}
			grouped[m.BundleRef] = hits
			order = append(order, m.BundleRef)
		}
		hits.Files = append(hits.Files, m)
	}
	out := make([]BundleHits, 0, len(order))
	for _, ref := range order {
		out = append(out, *grouped[ref])
	}
	return out, nil
}

// Stats summarises the catalog.
type Stats struct {
	Files          int64
	FileBytes      int64
	Hashed         int64
	UniqueContents int64
	ArchivedFiles  int64
	PendingFiles   int64
	PendingBytes   int64
	Bundles        int64
	Uploaded       int64
	BundleBytes    int64
}

// Stats computes a summary of the catalog's current contents.
func (c *Catalog) Stats() (*Stats, error) {
	var s Stats
	q := func(dest any, query string) error {
		return c.db.QueryRow(query).Scan(dest)
	}
	var fileBytes sql.NullInt64
	if err := q(&s.Files, `SELECT COUNT(*) FROM files`); err != nil {
		return nil, err
	}
	if err := q(&fileBytes, `SELECT SUM(size) FROM files`); err != nil {
		return nil, err
	}
	s.FileBytes = fileBytes.Int64
	if err := q(&s.Hashed, `SELECT COUNT(*) FROM files WHERE hash IS NOT NULL`); err != nil {
		return nil, err
	}
	if err := q(&s.UniqueContents, `SELECT COUNT(DISTINCT hash) FROM files WHERE hash IS NOT NULL`); err != nil {
		return nil, err
	}
	if err := q(&s.ArchivedFiles, `
		SELECT COUNT(*) FROM files f
		WHERE f.hash IS NOT NULL
		  AND EXISTS (SELECT 1 FROM bundle_entries be WHERE be.hash = f.hash)`); err != nil {
		return nil, err
	}
	var pendingBytes sql.NullInt64
	if err := q(&s.PendingFiles, `
		SELECT COUNT(*) FROM files f
		WHERE f.hash IS NOT NULL
		  AND NOT EXISTS (SELECT 1 FROM bundle_entries be WHERE be.hash = f.hash)`); err != nil {
		return nil, err
	}
	if err := q(&pendingBytes, `
		SELECT SUM(size) FROM (
			SELECT MAX(f.size) AS size FROM files f
			WHERE f.hash IS NOT NULL
			  AND NOT EXISTS (SELECT 1 FROM bundle_entries be WHERE be.hash = f.hash)
			GROUP BY f.hash)`); err != nil {
		return nil, err
	}
	s.PendingBytes = pendingBytes.Int64
	if err := q(&s.Bundles, `SELECT COUNT(*) FROM bundles`); err != nil {
		return nil, err
	}
	if err := q(&s.Uploaded, `SELECT COUNT(*) FROM bundles WHERE state = 'uploaded'`); err != nil {
		return nil, err
	}
	var bundleBytes sql.NullInt64
	if err := q(&bundleBytes, `SELECT SUM(cipher_bytes) FROM bundles`); err != nil {
		return nil, err
	}
	s.BundleBytes = bundleBytes.Int64
	return &s, nil
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
