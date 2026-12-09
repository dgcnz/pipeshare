// Package store persists streams and dashboards in a single SQLite database.
package store

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

var nameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// ValidName reports whether s is a valid stream id or dashboard name.
func ValidName(s string) bool { return nameRe.MatchString(s) && s != "." && s != ".." }

var idEnc = base32.NewEncoding("abcdefghijklmnopqrstuvwxyz234567").WithPadding(base32.NoPadding)

// newID returns a random 8-character stream id (40 bits).
func newID() string {
	b := make([]byte, 5)
	rand.Read(b)
	return idEnc.EncodeToString(b)
}

// MaxLine is the largest accepted JSONL line. Big payloads (images, files)
// belong in uploaded assets, referenced from rows by URL.
const MaxLine = 1 << 20

// tsFormat has a fixed width so timestamps sort correctly as strings.
const tsFormat = "2006-01-02T15:04:05.000000Z"

var ErrNotFound = errors.New("not found")

// ErrTaken means a stream already belongs to another producer.
var ErrTaken = errors.New("stream has another producer")

// ErrVersionRequired means a dashboard exists and the write did not say
// which version it replaces.
var ErrVersionRequired = errors.New("version required")

// VersionError means a dashboard write was based on a version that is not
// the current one (Current is 0 if the dashboard does not exist).
type VersionError struct{ Current int64 }

func (e *VersionError) Error() string { return fmt.Sprintf("current version is %d", e.Current) }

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
	ID        string   `json:"id"`
	Rows      int64    `json:"rows"`
	LastSeq   int64    `json:"last_seq"`
	LastTS    string   `json:"last_ts"`   // last row
	LastSeen  string   `json:"last_seen"` // last request from its producer (rows or heartbeat)
	CreatedAt string   `json:"created_at"`
	Claimed   bool     `json:"-"`    // a push has sent to it
	Ended     bool     `json:"-"`    // its push said its input ended
	Push      string   `json:"push"` // set by the server: never, running, ended or lost
	Fields    []string `json:"fields"`
}

// Dashboard is a stored dashboard spec.
type Dashboard struct {
	Name      string          `json:"name"`
	Spec      json.RawMessage `json:"spec"`
	Version   int64           `json:"version"`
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
	if _, err := s.db.Exec(`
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
CREATE TABLE IF NOT EXISTS dashboards (
  name TEXT PRIMARY KEY,
  spec TEXT NOT NULL,
  updated_at TEXT NOT NULL
);`); err != nil {
		return err
	}
	// Streams have one producer (one `push` process) for life. Streams from
	// before that rule get the producer "closed", so nothing can push to them.
	for _, c := range []struct{ table, col, def string }{
		{"streams", "producer", "TEXT NOT NULL DEFAULT 'closed'"},
		{"streams", "last_batch", "INTEGER NOT NULL DEFAULT -1"},
		{"streams", "last_seen", "TEXT NOT NULL DEFAULT ''"},
		{"streams", "created_at", "TEXT NOT NULL DEFAULT ''"},
		{"streams", "ended", "INTEGER NOT NULL DEFAULT 0"},
		{"dashboards", "version", "INTEGER NOT NULL DEFAULT 1"},
	} {
		var n int
		if err := s.db.QueryRow(`SELECT count(*) FROM pragma_table_info(?) WHERE name=?`, c.table, c.col).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := s.db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", c.table, c.col, c.def)); err != nil {
				return err
			}
		}
	}
	_, err := s.db.Exec(`DROP TABLE IF EXISTS producers; DROP TABLE IF EXISTS batches;`)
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

// Batch identifies a client batch. A producer (one `pipeshare push` process)
// numbers its batches 0, 1, 2, ... and sends them in order, so remembering the
// highest applied number is enough to make retries idempotent.
type Batch struct {
	Producer string
	N        int64
	End      bool // the producer's last batch: it is no longer running
}

// CreateStream creates an empty stream with a new random id.
func (s *Store) CreateStream() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC().Format(tsFormat)
	for {
		id := newID()
		res, err := s.db.Exec(`INSERT OR IGNORE INTO streams(name, producer, created_at) VALUES (?, '', ?)`, id, now)
		if err != nil {
			return "", err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			return id, nil
		}
	}
}

// Append adds objects to an existing stream. The first producer to append
// owns the stream; others get ErrTaken. A batch the producer already applied
// is not inserted again. An empty batch is a heartbeat: it only marks the
// producer as alive.
// onCommit (optional) runs with the new rows after commit while the write lock
// is still held, so live subscribers see batches in commit order.
func (s *Store) Append(stream string, objs [][]byte, keys map[string]bool, b Batch, onCommit func([]Row)) (*AppendResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var lastSeq, lastBatch int64
	var producer string
	err = tx.QueryRow(`SELECT last_seq, producer, last_batch FROM streams WHERE name=?`, stream).Scan(&lastSeq, &producer, &lastBatch)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	if producer != "" && producer != b.Producer {
		return nil, ErrTaken
	}
	now := time.Now().UTC().Format(tsFormat)
	if b.N <= lastBatch {
		return &AppendResult{LastSeq: lastSeq, Duplicate: true}, nil
	}

	ins, err := tx.Prepare(`INSERT INTO records(stream, seq, ts, data) VALUES (?,?,?,?)`)
	if err != nil {
		return nil, err
	}
	defer ins.Close()
	rows := make([]Row, 0, len(objs))
	for _, o := range objs {
		lastSeq++
		if _, err := ins.Exec(stream, lastSeq, now, string(o)); err != nil {
			return nil, err
		}
		rows = append(rows, Row{Stream: stream, Seq: lastSeq, TS: now, Data: o})
	}
	for k := range keys {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO fields(stream, field) VALUES (?,?)`, stream, k); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(`UPDATE streams SET producer=?, last_batch=?, last_seen=?, ended=?, last_seq=?, rows=rows+?,
		last_ts=CASE WHEN ?>0 THEN ? ELSE last_ts END WHERE name=?`,
		b.Producer, b.N, now, b.End, lastSeq, len(objs), len(objs), now, stream); err != nil {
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
	si := &StreamInfo{ID: name}
	err := s.db.QueryRow(`SELECT rows, last_seq, last_ts, last_seen, created_at, producer!='', producer='closed' OR ended=1 OR (producer!='' AND last_seen='') FROM streams WHERE name=?`, name).
		Scan(&si.Rows, &si.LastSeq, &si.LastTS, &si.LastSeen, &si.CreatedAt, &si.Claimed, &si.Ended)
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
	q, err := s.db.Query(`SELECT name, rows, last_seq, last_ts, last_seen, created_at, producer!='', producer='closed' OR ended=1 OR (producer!='' AND last_seen='') FROM streams ORDER BY name`)
	if err != nil {
		return nil, err
	}
	var out []StreamInfo
	for q.Next() {
		var si StreamInfo
		if err := q.Scan(&si.ID, &si.Rows, &si.LastSeq, &si.LastTS, &si.LastSeen, &si.CreatedAt, &si.Claimed, &si.Ended); err != nil {
			q.Close()
			return nil, err
		}
		out = append(out, si)
	}
	q.Close()
	for i := range out {
		if out[i].Fields, err = s.Fields(out[i].ID); err != nil {
			return nil, err
		}
	}
	return out, nil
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

// PutDashboard creates or replaces a dashboard and returns its new version.
// Replacing requires the version being replaced (ifVersion > 0): a writer
// that has not seen the latest version gets an error instead of silently
// overwriting someone else's change. Creating requires ifVersion == 0.
func (s *Store) PutDashboard(name string, spec []byte, ifVersion int64, dryRun bool) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var cur int64
	err := s.db.QueryRow(`SELECT version FROM dashboards WHERE name=?`, name).Scan(&cur)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	switch {
	case cur > 0 && ifVersion == 0:
		return 0, ErrVersionRequired
	case ifVersion != cur:
		return 0, &VersionError{Current: cur}
	}
	if dryRun {
		return cur, nil
	}
	_, err = s.db.Exec(`INSERT INTO dashboards(name, spec, updated_at, version) VALUES (?,?,?,1)
		ON CONFLICT(name) DO UPDATE SET spec=excluded.spec, updated_at=excluded.updated_at, version=version+1`,
		name, string(spec), time.Now().UTC().Format(time.RFC3339))
	return cur + 1, err
}

// RewriteDashboards applies fn to every dashboard spec in one transaction and
// stores (with a new version) those it changed. It returns their names.
func (s *Store) RewriteDashboards(fn func(spec []byte) ([]byte, bool, error)) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	q, err := tx.Query(`SELECT name, spec FROM dashboards ORDER BY name`)
	if err != nil {
		return nil, err
	}
	type upd struct{ name, spec string }
	var ups []upd
	for q.Next() {
		var name, spec string
		if err := q.Scan(&name, &spec); err != nil {
			q.Close()
			return nil, err
		}
		out, changed, err := fn([]byte(spec))
		if err != nil {
			q.Close()
			return nil, fmt.Errorf("dashboard %s: %w", name, err)
		}
		if changed {
			ups = append(ups, upd{name, string(out)})
		}
	}
	q.Close()
	var names []string
	now := time.Now().UTC().Format(time.RFC3339)
	for _, u := range ups {
		if _, err := tx.Exec(`UPDATE dashboards SET spec=?, updated_at=?, version=version+1 WHERE name=?`, u.spec, now, u.name); err != nil {
			return nil, err
		}
		names = append(names, u.name)
	}
	return names, tx.Commit()
}

func (s *Store) Dashboard(name string) (*Dashboard, error) {
	d := &Dashboard{Name: name}
	var spec string
	err := s.db.QueryRow(`SELECT spec, version, updated_at FROM dashboards WHERE name=?`, name).Scan(&spec, &d.Version, &d.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	d.Spec = json.RawMessage(spec)
	return d, nil
}

func (s *Store) Dashboards() ([]Dashboard, error) {
	q, err := s.db.Query(`SELECT name, spec, version, updated_at FROM dashboards ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer q.Close()
	var out []Dashboard
	for q.Next() {
		var d Dashboard
		var spec string
		if err := q.Scan(&d.Name, &spec, &d.Version, &d.UpdatedAt); err != nil {
			return nil, err
		}
		d.Spec = json.RawMessage(spec)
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

// FieldsFor returns the observed fields of each existing stream in ids.
func (s *Store) FieldsFor(ids []string) (map[string][]string, error) {
	out := map[string][]string{}
	for _, id := range ids {
		var n int
		if err := s.db.QueryRow(`SELECT count(*) FROM streams WHERE name=?`, id).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			continue
		}
		f, err := s.Fields(id)
		if err != nil {
			return nil, err
		}
		out[id] = f
	}
	return out, nil
}
