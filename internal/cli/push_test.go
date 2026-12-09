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
	"time"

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

func create(t *testing.T, c *client) string {
	t.Helper()
	var res struct{ ID string }
	if err := c.do("POST", "/api/streams", nil, nil, &res); err != nil {
		t.Fatal(err)
	}
	return res.ID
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
	big := create(t, c)
	sum := runPusher(c, big, in.String())
	if sum.Error != "" || sum.Sent != 60 || rows(t, st, big) != 60 {
		t.Fatalf("sum=%+v rows=%d", sum, rows(t, st, big))
	}
	if maxBody > batchBytes+store.MaxLine {
		t.Fatalf("request of %d bytes exceeds batch cap", maxBody)
	}
}

func TestPushDrainsBacklogWithoutPausing(t *testing.T) {
	c, st := testServer(t, nil)
	// 200 lines of ~400 KB: ~20 byte-capped batches, all queued when input ends.
	// Pausing 500 ms between them would exceed the 10 s drain deadline.
	var in bytes.Buffer
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&in, `{"i":%d,"blob":"%s"}`+"\n", i, strings.Repeat("x", 400_000))
	}
	id := create(t, c)
	start := time.Now()
	sum := runPusher(c, id, in.String())
	if sum.Error != "" || sum.Sent != 200 || rows(t, st, id) != 200 {
		t.Fatalf("sum=%+v", sum)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v", d)
	}
}

func TestPushSkipsInvalidAndOversizedLines(t *testing.T) {
	c, st := testServer(t, nil)
	in := `{"a":1}` + "\nnot json\n" + `{"_seq":5}` + "\n" + `{"x":"` + strings.Repeat("y", store.MaxLine+10) + `"}` + "\n" + `{"a":2}` + "\n"
	id := create(t, c)
	sum := runPusher(c, id, in)
	if sum.Sent != 2 || sum.Skipped != 3 || sum.Error != "" || rows(t, st, id) != 2 {
		t.Fatalf("sum=%+v", sum)
	}
}

func TestPushRetryIsIdempotent(t *testing.T) {
	var mu sync.Mutex
	failed := false
	c, st := testServer(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			first := !failed && r.Method == "POST" && r.URL.Path != "/api/streams" && r.ContentLength > 0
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
	id := create(t, c)
	sum := runPusher(c, id, "{\"a\":1}\n{\"a\":2}\n")
	if sum.Sent != 2 || rows(t, st, id) != 2 {
		t.Fatalf("sum=%+v rows=%d", sum, rows(t, st, id))
	}
}

func TestPushAuthFailureIsFatal(t *testing.T) {
	c, _ := testServer(t, nil)
	id := create(t, c)
	c.token = "wrong"
	sum := runPusher(c, id, "{\"a\":1}\n")
	if !strings.Contains(sum.Error, "unauthorized") || !sum.Refused || sum.Sent != 0 {
		t.Fatalf("sum=%+v", sum)
	}
}

func TestSecondPushFails(t *testing.T) {
	c, st := testServer(t, nil)
	id := create(t, c)
	runPusher(c, id, `{"a":1}`+"\n")
	sum := runPusher(c, id, `{"a":2}`+"\n")
	if !strings.Contains(sum.Error, "already has a producer") || !sum.Refused || rows(t, st, id) != 1 {
		t.Fatalf("sum=%+v", sum)
	}
	if sum := runPusher(c, "nosuchid", `{"a":1}`+"\n"); !strings.Contains(sum.Error, "not found") {
		t.Fatalf("sum=%+v", sum)
	}
}

func TestReplaceAndOrphans(t *testing.T) {
	c, st := testServer(t, nil)
	old, repl, stray := create(t, c), create(t, c), create(t, c)
	for _, id := range []string{old, repl} {
		runPusher(c, id, `{"x":1}`+"\n")
	}
	spec := `{"panels":[{"type":"logs","streams":["` + old + `"]}]}`
	if err := c.do("PUT", "/api/dashboards/d", []byte(spec), nil, nil); err != nil {
		t.Fatal(err)
	}
	if code := runReplace(c, old, repl, true); code != exitOK {
		t.Fatal("replace failed")
	}
	exists := func(id string) bool { _, err := st.Stream(id); return err == nil }
	// a push that is still running keeps its stream out of the orphans
	running := create(t, c)
	c.do("POST", "/api/streams/"+running, nil, map[string]string{"Pipeshare-Batch": "p:0"}, nil)
	// finished pushes said so on exit: old (replaced) and stray are orphans
	runStreamRm(c, nil, true, false, true)
	if exists(stray) || exists(old) || !exists(repl) || !exists(running) {
		t.Fatal("--orphans should delete exactly the streams nothing feeds or shows")
	}
}

func TestSplitVersion(t *testing.T) {
	body, v, err := splitVersion([]byte(`{"_version": 7, "title": "x", "panels": []}`))
	if err != nil || v != 7 || strings.Contains(string(body), "_version") || !strings.Contains(string(body), `"title": "x"`) {
		t.Fatalf("got %s %d %v", body, v, err)
	}
	if body, v, _ := splitVersion([]byte(`{"panels":[]}`)); v != 0 || string(body) != `{"panels":[]}` {
		t.Fatalf("no version: %s %d", body, v)
	}
}
