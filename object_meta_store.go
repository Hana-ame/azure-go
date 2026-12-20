package main

import (
	"database/sql"
	"encoding/json"
	"fmt"

	_ "github.com/glebarez/go-sqlite"
)

// S3ObjectMeta is the per-object metadata the chatto-compatible S3 gateway
// returns for GetObject/HeadObject/ListObjectsV2. Path is the full logical path
// including the bucket prefix (for example "chatto/attachments/AbCd").
type S3ObjectMeta struct {
	Path         string
	Size         int64
	ContentType  string
	ETag         string
	LastModified int64 // unix seconds
	UserMeta     map[string]string
}

// ObjectMetaStore persists S3ObjectMeta in SQLite so ListObjectsV2 and
// GetObject/HeadObject responses (size, ETag, Last-Modified, x-amz-meta-*)
// do not require a round-trip to p.sda1.dev per key.
type ObjectMetaStore struct {
	db *sql.DB
}

func NewObjectMetaStore(dbPath string) (*ObjectMetaStore, error) {
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open object meta db: %w", err)
	}
	db.SetMaxOpenConns(1)

	_, err = db.Exec(`CREATE TABLE IF NOT EXISTS objects (
		path TEXT PRIMARY KEY,
		size INTEGER NOT NULL,
		content_type TEXT NOT NULL,
		etag TEXT NOT NULL,
		last_modified INTEGER NOT NULL,
		user_meta TEXT NOT NULL DEFAULT '{}'
	)`)
	if err != nil {
		return nil, fmt.Errorf("create objects table: %w", err)
	}
	return &ObjectMetaStore{db: db}, nil
}

func (s *ObjectMetaStore) Put(m S3ObjectMeta) error {
	userMeta := "{}"
	if len(m.UserMeta) > 0 {
		b, err := json.Marshal(m.UserMeta)
		if err != nil {
			return fmt.Errorf("marshal user meta: %w", err)
		}
		userMeta = string(b)
	}
	_, err := s.db.Exec(
		`INSERT OR REPLACE INTO objects (path, size, content_type, etag, last_modified, user_meta) VALUES (?, ?, ?, ?, ?, ?)`,
		m.Path, m.Size, m.ContentType, m.ETag, m.LastModified, userMeta)
	return err
}

// Get returns nil, nil when no metadata row exists for path.
func (s *ObjectMetaStore) Get(path string) (*S3ObjectMeta, error) {
	row := s.db.QueryRow(
		`SELECT path, size, content_type, etag, last_modified, user_meta FROM objects WHERE path = ?`, path)
	var m S3ObjectMeta
	var userMeta string
	err := row.Scan(&m.Path, &m.Size, &m.ContentType, &m.ETag, &m.LastModified, &userMeta)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if userMeta != "" && userMeta != "{}" {
		_ = json.Unmarshal([]byte(userMeta), &m.UserMeta)
	}
	return &m, nil
}

func (s *ObjectMetaStore) Delete(path string) error {
	_, err := s.db.Exec(`DELETE FROM objects WHERE path = ?`, path)
	return err
}

// ListPrefix returns every object whose path starts with prefix, ordered by
// path. The range scan is bytewise (BINARY collation) and needs no LIKE
// escaping.
func (s *ObjectMetaStore) ListPrefix(prefix string) ([]S3ObjectMeta, error) {
	query := `SELECT path, size, content_type, etag, last_modified, user_meta FROM objects WHERE path >= ?`
	args := []any{prefix}
	if upper := pathPrefixUpperBound(prefix); upper != "" {
		query += ` AND path < ?`
		args = append(args, upper)
	}
	query += ` ORDER BY path`
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []S3ObjectMeta
	for rows.Next() {
		var m S3ObjectMeta
		var userMeta string
		if err := rows.Scan(&m.Path, &m.Size, &m.ContentType, &m.ETag, &m.LastModified, &userMeta); err != nil {
			return nil, err
		}
		if userMeta != "" && userMeta != "{}" {
			_ = json.Unmarshal([]byte(userMeta), &m.UserMeta)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// pathPrefixUpperBound returns the smallest string greater than every string
// prefixed by prefix (increment the last byte). It returns "" when no bound
// can be computed (empty prefix or trailing 0xFF), which callers treat as "no
// upper bound".
func pathPrefixUpperBound(prefix string) string {
	if prefix == "" {
		return ""
	}
	b := []byte(prefix)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xFF {
			b[i]++
			return string(b[:i+1])
		}
	}
	return ""
}
