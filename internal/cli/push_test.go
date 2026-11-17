package cli

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"pipeshare/internal/server"
	"pipeshare/internal/store"
)

// testServer runs a real pipeshare server; wrap can intercept requests.
func testServer(t *testing.T, wrap func(http.Handler) http.Handler) (*client, *store.Store) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h := server.New(st, "wtok", "rkey", t.TempDir()).Handler()
	if wrap != nil {
		h = wrap(h)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return &client{base: ts.URL, token: "wtok", http: ts.Client()}, st
}

func runPusher(c *client, stream, input string) pushSummary {
	p := &pusher{c: c, stream: stream, cap: 10000, wake: make(chan struct{}, 1)}
	done := make(chan pushSummary)
	go func() { done <- p.send() }()
	p.read(strings.NewReader(input))
	return <-done
}

func rows(t *testing.T, st *store.Store, stream string) int64 {
	t.Helper()
	info, err := st.Stream(stream)
	if err != nil {
		t.Fatal(err)
	}
	return info.Rows
}

func TestPushBatchesByBytes(t *testing.T) {
	var mu sync.Mutex
	maxBody := 0
	c, st := testServer(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			maxBody = max(maxBody, int(r.ContentLength))
			mu.Unlock()
			h.ServeHTTP(w, r)
		})
	})
	// 60 lines of ~600 KB = ~36 MB: more than one 32 MiB request if batched by count.
	var in bytes.Buffer
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&in, `{"i":%d,"blob":"%s"}`+"\n", i, strings.Repeat("x", 600_000))
	}
	sum := runPusher(c, "big", in.String())
	if sum.Error != "" || sum.Sent != 60 || rows(t, st, "big") != 60 {
		t.Fatalf("sum=%+v rows=%d", sum, rows(t, st, "big"))
	}
	if maxBody > batchBytes+store.MaxLine {
		t.Fatalf("request of %d bytes exceeds batch cap", maxBody)
	}
}

func TestPushSkipsInvalidAndOversizedLines(t *testing.T) {
	c, st := testServer(t, nil)
	in := `{"a":1}` + "\nnot json\n" + `{"_seq":5}` + "\n" + `{"x":"` + strings.Repeat("y", store.MaxLine+10) + `"}` + "\n" + `{"a":2}` + "\n"
	sum := runPusher(c, "s", in)
	if sum.Sent != 2 || sum.Skipped != 3 || sum.Error != "" || rows(t, st, "s") != 2 {
		t.Fatalf("sum=%+v", sum)
	}
}

func TestPushRetryIsIdempotent(t *testing.T) {
	var mu sync.Mutex
	failed := false
	c, st := testServer(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			first := !failed && r.Method == "POST"
			failed = failed || first
			mu.Unlock()
			if first {
				// Store the batch, then lose the response: the client must retry
				// and the server must not store it twice.
				h.ServeHTTP(httptest.NewRecorder(), r)
				http.Error(w, "boom", 502)
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	sum := runPusher(c, "r", "{\"a\":1}\n{\"a\":2}\n")
	if sum.Sent != 2 || rows(t, st, "r") != 2 {
		t.Fatalf("sum=%+v rows=%d", sum, rows(t, st, "r"))
	}
}

func TestPushAuthFailureIsFatal(t *testing.T) {
	c, _ := testServer(t, nil)
	c.token = "wrong"
	sum := runPusher(c, "a", "{\"a\":1}\n")
	if !strings.Contains(sum.Error, "unauthorized") || sum.Unsent != 1 {
		t.Fatalf("sum=%+v", sum)
	}
}

func TestPushRoutesByStreamField(t *testing.T) {
	c, st := testServer(t, nil)
	in := `{"_stream":"run-a","step":1,"loss":0.9}` + "\n" +
		`{"step":1,"_stream":"run-b","loss":0.7}` + "\n" +
		`{"_stream":"run-a","step":2,"loss":0.8}` + "\n" +
		`{"step":3}` + "\n" + // missing _stream
		`{"_stream":"bad name","step":4}` + "\n" +
		`{"_stream":"run-a","_seq":5}` + "\n" // other reserved field
	p := &pusher{c: c, stream: "", cap: 10000, wake: make(chan struct{}, 1)}
	done := make(chan pushSummary)
	go func() { done <- p.send() }()
	p.read(strings.NewReader(in))
	sum := <-done
	if sum.Sent != 3 || sum.Skipped != 3 || sum.Streams["run-a"] != 2 || sum.Streams["run-b"] != 1 {
		t.Fatalf("sum=%+v", sum)
	}
	rs, _ := st.Recent("run-a", 10, 0, 0)
	if len(rs) != 2 || string(rs[0].Data) != `{"step":1,"loss":0.9}` || string(rs[1].Data) != `{"step":2,"loss":0.8}` {
		t.Fatalf("run-a rows: %v", rs)
	}
	if rows(t, st, "run-b") != 1 {
		t.Fatal("run-b missing")
	}
}

func TestSplitStreamKeepsOrder(t *testing.T) {
	s, rest, err := splitStream([]byte(`{"z":1,"_stream":"x","a":{"b":[1,2]},"m":"s"}`))
	if err != nil || s != "x" || string(rest) != `{"z":1,"a":{"b":[1,2]},"m":"s"}` {
		t.Fatalf("got %q %s %v", s, rest, err)
	}
}

func TestRmGlobsAndOrphans(t *testing.T) {
	c, st := testServer(t, nil)
	for _, n := range []string{"a-1", "a-2", "b"} {
		runPusher(c, n, `{"x":1}`+"\n")
	}
	if err := c.do("PUT", "/api/dashboards/a-dash", []byte(`{"panels":[{"type":"logs","streams":["a-*"]}]}`), nil, nil); err != nil {
		t.Fatal(err)
	}
	exists := func(n string) bool { _, err := st.Stream(n); return err == nil }

	if code := runRm(c, []string{"a-*"}, rmOpts{}, true); code != exitUsage {
		t.Fatalf("glob matching streams and a dashboard must be refused, got %d", code)
	}
	runRm(c, nil, rmOpts{orphans: true, dryRun: true}, true)
	if !exists("b") {
		t.Fatal("dry run deleted")
	}
	runRm(c, nil, rmOpts{orphans: true}, true)
	if exists("b") || !exists("a-1") {
		t.Fatal("--orphans should delete only b")
	}
	// deleting the dashboard together with --orphans also removes the streams only it used
	runRm(c, []string{"a-dash"}, rmOpts{orphans: true}, true)
	if exists("a-1") || exists("a-2") {
		t.Fatal("streams used only by the deleted dashboard should be orphaned")
	}
}
