package store

import (
	"encoding/json"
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

func push(t *testing.T, s *Store, stream, body, key string) *AppendResult {
	t.Helper()
	objs, keys, err := ParseBody([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	var b *Batch
	if key != "" {
		var n int64
		prod, num, _ := strings.Cut(key, ":")
		fmt.Sscan(num, &n)
		b = &Batch{Producer: prod, N: n}
	}
	res, err := s.Append(stream, objs, keys, b, nil)
	if err != nil {
		t.Fatal(err)
	}
	return res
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
	push(t, s, "a", `{"x":1}`+"\n"+`{"x":2,"y":"b"}`, "")
	rows, err := s.Recent("a", 10, 0, 0)
	if err != nil || len(rows) != 2 || rows[1].Seq != 2 {
		t.Fatalf("rows=%v err=%v", rows, err)
	}
	var m map[string]any
	b, _ := json.Marshal(rows[1])
	if err := json.Unmarshal(b, &m); err != nil || m["_stream"] != "a" || m["y"] != "b" || m["_seq"].(float64) != 2 {
		t.Fatalf("bad row json %s", b)
	}
	info, _ := s.Stream("a")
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
	push(t, s, "a", `{"x":1}`, "p:0")
	if r := push(t, s, "a", `{"x":1}`, "p:0"); !r.Duplicate {
		t.Fatal("expected duplicate")
	}
	push(t, s, "a", `{"x":2}`, "p:1")
	// another producer's many batches must not make p's old batch re-applicable
	for i := 0; i < 300; i++ {
		push(t, s, "a", `{"x":3}`, fmt.Sprintf("q:%d", i))
	}
	if r := push(t, s, "a", `{"x":1}`, "p:0"); !r.Duplicate {
		t.Fatal("expected duplicate after other producer's batches")
	}
	if info, _ := s.Stream("a"); info.Rows != 302 {
		t.Fatalf("rows=%d", info.Rows)
	}
}

func TestRetention(t *testing.T) {
	s := open(t)
	s.Retain = 3
	for i := 0; i < 5; i++ {
		push(t, s, "a", `{"x":1}`, "")
	}
	rows, _ := s.Recent("a", 10, 0, 0)
	info, _ := s.Stream("a")
	if len(rows) != 3 || rows[0].Seq != 3 || info.Rows != 3 {
		t.Fatalf("rows=%d first=%d count=%d", len(rows), rows[0].Seq, info.Rows)
	}
}

func TestMatch(t *testing.T) {
	s := open(t)
	for _, n := range []string{"exp-1", "exp-2", "base"} {
		push(t, s, n, `{"x":1}`, "")
	}
	got, _ := s.Match([]string{"exp-*"})
	if len(got) != 2 {
		t.Fatalf("got %v", got)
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
	for i := 0; i < 20; i++ {
		push(t, s, "a", `{"x":1}`, "")
	}
	rows, _ := s.Recent("a", 100, 0, 0)
	for _, r := range rows {
		if len(r.TS) != len(tsFormat) {
			t.Fatalf("variable-width ts %q", r.TS)
		}
	}
}

func TestRecentByteBudget(t *testing.T) {
	s := open(t)
	push(t, s, "a", `{"x":"0123456789"}`+"\n"+`{"x":"0123456789"}`, "")
	if _, err := s.Recent("a", 10, 0, 30); err != ErrTooLarge {
		t.Fatalf("want ErrTooLarge, got %v", err)
	}
}
