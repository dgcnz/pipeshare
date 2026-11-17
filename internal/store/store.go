// Package store persists streams and dashboards in a single SQLite database.
package store

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

var nameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// ValidName reports whether s is a valid stream or dashboard name.
func ValidName(s string) bool { return nameRe.MatchString(s) && s != "." && s != ".." }

// MaxLine is the largest accepted JSONL line. Big payloads (images, files)
// belong in uploaded assets, referenced from rows by URL.
const MaxLine = 1 << 20

// tsFormat has a fixed width so timestamps sort correctly as strings.
const tsFormat = "2006-01-02T15:04:05.000000Z"

var ErrNotFound = errors.New("not found")

// ErrTooLarge means a read exceeded its byte budget.
var ErrTooLarge = errors.New("result too large")

// Row is one stored record, ready to be served.
type Row struct {
	Stream string
	Seq    int64
	TS     string
	Data   json.RawMessage // compact JSON object as pushed by the user
}

// MarshalJSON splices the server fields into the user's object.
func (r Row) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteString(`{"_stream":`)
	s, _ := json.Marshal(r.Stream)
	b.Write(s)
	fmt.Fprintf(&b, `,"_seq":%d,"_ts":"%s"`, r.Seq, r.TS)
	inner := bytes.TrimSpace(r.Data)
	inner = inner[1 : len(inner)-1] // strip { }
	if len(bytes.TrimSpace(inner)) > 0 {
		b.WriteByte(',')
		b.Write(inner)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// StreamInfo summarises a stream.
type StreamInfo struct {
	Name    string   `json:"name"`
	Rows    int64    `json:"rows"`
	LastSeq int64    `json:"last_seq"`
	LastTS  string   `json:"last_ts"`
	Fields  []string `json:"fields"`
}

// Dashboard is a stored dashboard spec.
type Dashboard struct {
	Name      string          `json:"name"`
	Spec      json.RawMessage `json:"spec"`
	UpdatedAt string          `json:"updated_at"`
}

type Store struct {
	db     *sql.DB
	mu     sync.Mutex // serialises writes
	Retain int64      // max rows per stream; <= 0 means unlimited
}

func Open(file string) (*Store, error) {
	db, err := sql.Open("sqlite", file+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(ON)")
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, Retain: 1_000_000}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS streams (
  name TEXT PRIMARY KEY,
  last_seq INTEGER NOT NULL DEFAULT 0,
  rows INTEGER NOT NULL DEFAULT 0,
  last_ts TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS records (
  stream TEXT NOT NULL REFERENCES streams(name) ON DELETE CASCADE,
  seq INTEGER NOT NULL,
  ts TEXT NOT NULL,
  data TEXT NOT NULL,
  PRIMARY KEY (stream, seq)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS fields (
  stream TEXT NOT NULL REFERENCES streams(name) ON DELETE CASCADE,
  field TEXT NOT NULL,
  PRIMARY KEY (stream, field)
) WITHOUT ROWID;
DROP TABLE IF EXISTS batches;
CREATE TABLE IF NOT EXISTS producers (
  stream TEXT NOT NULL REFERENCES streams(name) ON DELETE CASCADE,
  producer TEXT NOT NULL,
  last_batch INTEGER NOT NULL,
  last_seq INTEGER NOT NULL,
  PRIMARY KEY (stream, producer)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS dashboards (
  name TEXT PRIMARY KEY,
  spec TEXT NOT NULL,
  updated_at TEXT NOT NULL
);`)
	return err
}

// LineError reports a malformed input line.
type LineError struct {
	Line int
	Msg  string
}

func (e *LineError) Error() string { return fmt.Sprintf("line %d: %s", e.Line, e.Msg) }

// ParseLine validates one JSONL line. It returns (nil, nil) for blank lines.
func ParseLine(line []byte) (compact []byte, keys []string, err error) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return nil, nil, nil
	}
	if len(line) > MaxLine {
		return nil, nil, fmt.Errorf("line longer than %d bytes; upload large content with `pipeshare upload` and push its URL", MaxLine)
	}
	if line[0] != '{' {
		return nil, nil, errors.New("expected a JSON object (one per line)")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(line, &obj); err != nil {
		return nil, nil, fmt.Errorf("invalid JSON: %v", err)
	}
	var b bytes.Buffer
	if err := json.Compact(&b, line); err != nil {
		return nil, nil, err
	}
	for k := range obj {
		if strings.HasPrefix(k, "_") {
			return nil, nil, fmt.Errorf("field %q: names starting with _ are reserved for server fields (_stream, _seq, _ts)", k)
		}
		keys = append(keys, k)
	}
	return b.Bytes(), keys, nil
}

// ParseBody validates an NDJSON body. Any malformed line rejects the whole body.
func ParseBody(body []byte) (objs [][]byte, keys map[string]bool, err error) {
	keys = map[string]bool{}
	for i, line := range bytes.Split(body, []byte{'\n'}) {
		c, ks, err := ParseLine(line)
		if err != nil {
			return nil, nil, &LineError{Line: i + 1, Msg: err.Error()}
		}
		if c == nil {
			continue
		}
		objs = append(objs, c)
		for _, k := range ks {
			keys[k] = true
		}
	}
	return objs, keys, nil
}

// AppendResult describes the outcome of an append.
type AppendResult struct {
	Accepted  int   `json:"accepted"`
	LastSeq   int64 `json:"last_seq"`
	Duplicate bool  `json:"duplicate,omitempty"`
	Rows      []Row `json:"-"`
}

// Batch identifies a client batch for idempotent retries. A producer (one
// `pipeshare push` process) numbers its batches 0, 1, 2, ... and sends them in
// order, so remembering the highest applied number per producer is enough.
type Batch struct {
	Producer string
	N        int64
}

// Append adds objects to a stream, creating it if needed. If b is non-nil and
// that batch (or a later one) from the producer was already applied, nothing
// is inserted.
// onCommit (optional) runs with the new rows after commit while the write lock
// is still held, so live subscribers see batches in commit order.
func (s *Store) Append(stream string, objs [][]byte, keys map[string]bool, b *Batch, onCommit func([]Row)) (*AppendResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`INSERT OR IGNORE INTO streams(name) VALUES (?)`, stream); err != nil {
		return nil, err
	}
	var lastSeq int64
	if err := tx.QueryRow(`SELECT last_seq FROM streams WHERE name=?`, stream).Scan(&lastSeq); err != nil {
		return nil, err
	}
	if b != nil {
		var lastBatch, seq int64
		err := tx.QueryRow(`SELECT last_batch, last_seq FROM producers WHERE stream=? AND producer=?`, stream, b.Producer).Scan(&lastBatch, &seq)
		if err == nil && b.N <= lastBatch {
			return &AppendResult{Accepted: 0, LastSeq: seq, Duplicate: true}, nil
		} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}

	ts := time.Now().UTC().Format(tsFormat)
	ins, err := tx.Prepare(`INSERT INTO records(stream, seq, ts, data) VALUES (?,?,?,?)`)
	if err != nil {
		return nil, err
	}
	defer ins.Close()
	rows := make([]Row, 0, len(objs))
	for _, o := range objs {
		lastSeq++
		if _, err := ins.Exec(stream, lastSeq, ts, string(o)); err != nil {
			return nil, err
		}
		rows = append(rows, Row{Stream: stream, Seq: lastSeq, TS: ts, Data: o})
	}
	for k := range keys {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO fields(stream, field) VALUES (?,?)`, stream, k); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(`UPDATE streams SET last_seq=?, rows=rows+?, last_ts=CASE WHEN ?>0 THEN ? ELSE last_ts END WHERE name=?`,
		lastSeq, len(objs), len(objs), ts, stream); err != nil {
		return nil, err
	}
	if s.Retain > 0 {
		res, err := tx.Exec(`DELETE FROM records WHERE stream=? AND seq<=?`, stream, lastSeq-s.Retain)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			if _, err := tx.Exec(`UPDATE streams SET rows=rows-? WHERE name=?`, n, stream); err != nil {
				return nil, err
			}
		}
	}
	if b != nil {
		if _, err := tx.Exec(`INSERT INTO producers(stream, producer, last_batch, last_seq) VALUES (?,?,?,?)
			ON CONFLICT(stream, producer) DO UPDATE SET last_batch=excluded.last_batch, last_seq=excluded.last_seq`,
			stream, b.Producer, b.N, lastSeq); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if onCommit != nil && len(rows) > 0 {
		onCommit(rows)
	}
	return &AppendResult{Accepted: len(objs), LastSeq: lastSeq, Rows: rows}, nil
}

// Recent returns up to limit rows of a stream with seq > after, oldest first.
// With after <= 0 it returns the most recent limit rows. It fails with
// ErrTooLarge once the rows exceed maxBytes (if > 0), bounding memory.
func (s *Store) Recent(stream string, limit int, after int64, maxBytes int) ([]Row, error) {
	var q *sql.Rows
	var err error
	if after > 0 {
		q, err = s.db.Query(`SELECT seq, ts, data FROM records WHERE stream=? AND seq>? ORDER BY seq LIMIT ?`, stream, after, limit)
	} else {
		q, err = s.db.Query(`SELECT seq, ts, data FROM (SELECT seq, ts, data FROM records WHERE stream=? ORDER BY seq DESC LIMIT ?) ORDER BY seq`, stream, limit)
	}
	if err != nil {
		return nil, err
	}
	defer q.Close()
	var out []Row
	size := 0
	for q.Next() {
		r := Row{Stream: stream}
		var data string
		if err := q.Scan(&r.Seq, &r.TS, &data); err != nil {
			return nil, err
		}
		if size += len(data); maxBytes > 0 && size > maxBytes {
			return nil, ErrTooLarge
		}
		r.Data = json.RawMessage(data)
		out = append(out, r)
	}
	return out, q.Err()
}

func (s *Store) Stream(name string) (*StreamInfo, error) {
	si := &StreamInfo{Name: name}
	err := s.db.QueryRow(`SELECT rows, last_seq, last_ts FROM streams WHERE name=?`, name).Scan(&si.Rows, &si.LastSeq, &si.LastTS)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	si.Fields, err = s.Fields(name)
	return si, err
}

func (s *Store) Fields(stream string) ([]string, error) {
	q, err := s.db.Query(`SELECT field FROM fields WHERE stream=? ORDER BY field`, stream)
	if err != nil {
		return nil, err
	}
	defer q.Close()
	out := []string{}
	for q.Next() {
		var f string
		if err := q.Scan(&f); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, q.Err()
}

func (s *Store) Streams() ([]StreamInfo, error) {
	q, err := s.db.Query(`SELECT name, rows, last_seq, last_ts FROM streams ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var out []StreamInfo
	for q.Next() {
		var si StreamInfo
		if err := q.Scan(&si.Name, &si.Rows, &si.LastSeq, &si.LastTS); err != nil {
			q.Close()
			return nil, err
		}
		out = append(out, si)
	}
	q.Close()
	for i := range out {
		if out[i].Fields, err = s.Fields(out[i].Name); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Match returns the names of existing streams matching any of the patterns.
func (s *Store) Match(patterns []string) ([]string, error) {
	q, err := s.db.Query(`SELECT name FROM streams ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer q.Close()
	var out []string
	for q.Next() {
		var n string
		if err := q.Scan(&n); err != nil {
			return nil, err
		}
		if MatchAny(patterns, n) {
			out = append(out, n)
		}
	}
	return out, q.Err()
}

// MatchAny reports whether name matches any glob pattern.
func MatchAny(patterns []string, name string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, name); ok {
			return true
		}
	}
	return false
}

// DeleteStream removes a stream; onDelete runs under the write lock so no
// append to a recreated stream can be published before it.
func (s *Store) DeleteStream(name string, onDelete func()) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`DELETE FROM streams WHERE name=?`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if onDelete != nil {
		onDelete()
	}
	return nil
}

func (s *Store) PutDashboard(name string, spec []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO dashboards(name, spec, updated_at) VALUES (?,?,?)
		ON CONFLICT(name) DO UPDATE SET spec=excluded.spec, updated_at=excluded.updated_at`,
		name, string(spec), time.Now().UTC().Format(time.RFC3339))
	return err
}

func (s *Store) Dashboard(name string) (*Dashboard, error) {
	d := &Dashboard{Name: name}
	var spec string
	err := s.db.QueryRow(`SELECT spec, updated_at FROM dashboards WHERE name=?`, name).Scan(&spec, &d.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	d.Spec = json.RawMessage(spec)
	return d, nil
}

func (s *Store) Dashboards() ([]Dashboard, error) {
	q, err := s.db.Query(`SELECT name, updated_at FROM dashboards ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer q.Close()
	var out []Dashboard
	for q.Next() {
		var d Dashboard
		if err := q.Scan(&d.Name, &d.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, q.Err()
}

func (s *Store) DeleteDashboard(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	res, err := s.db.Exec(`DELETE FROM dashboards WHERE name=?`, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// FieldsFor returns, for each matching stream, its observed fields.
func (s *Store) FieldsFor(patterns []string) (map[string][]string, error) {
	names, err := s.Match(patterns)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, n := range names {
		f, err := s.Fields(n)
		if err != nil {
			return nil, err
		}
		out[n] = f
	}
	return out, nil
}
