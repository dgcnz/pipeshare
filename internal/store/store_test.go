package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// appendKey appends body as batch key ("producer:n") to stream.
func appendKey(s *Store, stream, body, key string) (*AppendResult, error) {
	objs, keys, err := ParseBody([]byte(body))
	if err != nil {
		return nil, err
	}
	var n int64
	prod, num, _ := strings.Cut(key, ":")
	fmt.Sscan(num, &n)
	return s.Append(stream, objs, keys, Batch{Producer: prod, N: n}, nil)
}

// newStream creates a stream and returns a push func that sends successive
// batches from one producer.
func newStream(t *testing.T, s *Store) (string, func(body string) *AppendResult) {
	t.Helper()
	id, err := s.CreateStream()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	return id, func(body string) *AppendResult {
		t.Helper()
		res, err := appendKey(s, id, body, fmt.Sprintf("p:%d", n))
		if err != nil {
			t.Fatal(err)
		}
		n++
		return res
	}
}

func TestParseBodyRejectsWholeBody(t *testing.T) {
	_, _, err := ParseBody([]byte("{\"a\":1}\n\n[1,2]\n"))
	le, ok := err.(*LineError)
	if !ok || le.Line != 3 {
		t.Fatalf("want LineError on line 3, got %v", err)
	}
}

func TestAppendRecentAndFields(t *testing.T) {
	s := open(t)
	a, push := newStream(t, s)
	push(`{"x":1}` + "\n" + `{"x":2,"y":"b"}`)
	rows, err := s.Recent(a, 10, 0, 0)
	if err != nil || len(rows) != 2 || rows[1].Seq != 2 {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	var m map[string]any
	b, _ := json.Marshal(rows[1])
	if err := json.Unmarshal(b, &m); err != nil || m["_stream"] != a || m["y"] != "b" || m["_seq"].(float64) != 2 {
		t.Fatalf("bad row json %s", b)
	}
	info, _ := s.Stream(a)
	if info.Rows != 2 || len(info.Fields) != 2 {
		t.Fatalf("info=%+v", info)
	}
}

func TestEmptyObjectRow(t *testing.T) {
	b, _ := json.Marshal(Row{Stream: "s", Seq: 1, TS: "t", Data: json.RawMessage("{}")})
	if !json.Valid(b) {
		t.Fatalf("invalid json %s", b)
	}
}

func TestIdempotentBatch(t *testing.T) {
	s := open(t)
	a, _ := newStream(t, s)
	appendKey(s, a, `{"x":1}`, "p:0")
	if r, _ := appendKey(s, a, `{"x":1}`, "p:0"); !r.Duplicate {
		t.Fatal("expected duplicate")
	}
	appendKey(s, a, `{"x":2}`, "p:1")
	if info, _ := s.Stream(a); info.Rows != 2 {
		t.Fatalf("rows=%d", info.Rows)
	}
}

func TestOneProducerPerStream(t *testing.T) {
	s := open(t)
	a, _ := newStream(t, s)
	if _, err := appendKey(s, "nope", `{"x":1}`, "p:0"); err != ErrNotFound {
		t.Fatalf("push to unknown stream: %v", err)
	}
	if _, err := appendKey(s, a, "", "p:0"); err != nil { // heartbeat claims the stream
		t.Fatal(err)
	}
	if _, err := appendKey(s, a, `{"x":1}`, "q:0"); err != ErrTaken {
		t.Fatalf("second producer: %v", err)
	}
	info, _ := s.Stream(a)
	if info.Rows != 0 || info.LastSeen == "" || info.LastTS != "" {
		t.Fatalf("heartbeat: %+v", info)
	}
}

func TestPushEndIsRecorded(t *testing.T) {
	s := open(t)
	a, _ := newStream(t, s)
	if info, _ := s.Stream(a); info.Claimed || info.Ended {
		t.Fatalf("fresh stream: %+v", info)
	}
	appendKey(s, a, `{"x":1}`, "p:0")
	if info, _ := s.Stream(a); !info.Claimed || info.Ended {
		t.Fatalf("pushing: %+v", info)
	}
	if _, err := s.Append(a, nil, nil, Batch{Producer: "p", N: 1, End: true}, nil); err != nil {
		t.Fatal(err)
	}
	if info, _ := s.Stream(a); !info.Ended || info.LastSeen == "" {
		t.Fatalf("ended push keeps when it was last heard: %+v", info)
	}
}

func TestRetention(t *testing.T) {
	s := open(t)
	s.Retain = 3
	a, push := newStream(t, s)
	for i := 0; i < 5; i++ {
		push(`{"x":1}`)
	}
	rows, _ := s.Recent(a, 10, 0, 0)
	info, _ := s.Stream(a)
	if len(rows) != 3 || rows[0].Seq != 3 || info.Rows != 3 {
		t.Fatalf("rows=%d first=%d count=%d", len(rows), rows[0].Seq, info.Rows)
	}
}

func TestDashboardVersions(t *testing.T) {
	s := open(t)
	if v, err := s.PutDashboard("d", []byte(`{}`), 0, false); err != nil || v != 1 {
		t.Fatalf("create: v=%d err=%v", v, err)
	}
	if _, err := s.PutDashboard("d", []byte(`{}`), 0, false); err != ErrVersionRequired {
		t.Fatalf("blind overwrite: %v", err)
	}
	if v, err := s.PutDashboard("d", []byte(`{}`), 1, false); err != nil || v != 2 {
		t.Fatalf("update: v=%d err=%v", v, err)
	}
	var ve *VersionError
	if _, err := s.PutDashboard("d", []byte(`{}`), 1, false); !errors.As(err, &ve) || ve.Current != 2 {
		t.Fatalf("stale update: %v", err)
	}
	if _, err := s.PutDashboard("new", []byte(`{}`), 3, false); !errors.As(err, &ve) || ve.Current != 0 {
		t.Fatalf("update of missing dashboard: %v", err)
	}
}

func TestReservedAndLongLines(t *testing.T) {
	if _, _, err := ParseLine([]byte(`{"_seq":1,"v":2}`)); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("want reserved-field error, got %v", err)
	}
	long := `{"v":"` + strings.Repeat("x", MaxLine) + `"}`
	if _, _, err := ParseLine([]byte(long)); err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Fatalf("want long-line error, got %v", err)
	}
}

func TestFixedWidthTimestamps(t *testing.T) {
	s := open(t)
	a, push := newStream(t, s)
	for i := 0; i < 20; i++ {
		push(`{"x":1}`)
	}
	rows, _ := s.Recent(a, 100, 0, 0)
	for _, r := range rows {
		if len(r.TS) != len(tsFormat) {
			t.Fatalf("variable-width ts %q", r.TS)
		}
	}
}

func TestRecentByteBudget(t *testing.T) {
	s := open(t)
	a, push := newStream(t, s)
	push(`{"x":"0123456789"}` + "\n" + `{"x":"0123456789"}`)
	if _, err := s.Recent(a, 10, 0, 30); err != ErrTooLarge {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
}
