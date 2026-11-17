package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"pipeshare/internal/store"
)

func TestAuth(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ts := httptest.NewServer(New(st, "wtok", "rkey", t.TempDir()).Handler())
	defer ts.Close()

	req := func(method, path, token string) int {
		r, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(`{"x":1}`))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	cases := []struct {
		method, path, token string
		want                int
	}{
		{"POST", "/api/streams/a", "", 401},
		{"POST", "/api/streams/a?k=rkey", "", 401}, // read key cannot write
		{"POST", "/api/streams/a", "wtok", 200},
		{"GET", "/api/streams/a", "", 401},
		{"GET", "/api/streams/a?k=rkey", "", 200},
		{"GET", "/s/a?k=rkey", "", 200},
		{"GET", "/s/a?k=wrong", "", 401},
		{"POST", "/api/streams/bad%20name", "wtok", 400},
	}
	for _, c := range cases {
		if got := req(c.method, c.path, c.token); got != c.want {
			t.Errorf("%s %s token=%q: got %d want %d", c.method, c.path, c.token, got, c.want)
		}
	}
}

func TestAssets(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ts := httptest.NewServer(New(st, "wtok", "rkey", t.TempDir()).Handler())
	defer ts.Close()

	upload := func(name, token, body string) (*http.Response, string) {
		r, _ := http.NewRequest("POST", ts.URL+"/api/assets?name="+name, strings.NewReader(body))
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct{ URL string }
		json.NewDecoder(resp.Body).Decode(&out)
		return resp, out.URL
	}
	if resp, _ := upload("x.png", "", "img"); resp.StatusCode != 401 {
		t.Errorf("upload without token: %d", resp.StatusCode)
	}
	if resp, _ := upload("x.exe", "wtok", "bin"); resp.StatusCode != 400 {
		t.Errorf("bad extension: %d", resp.StatusCode)
	}
	resp, url := upload("x.svg", "wtok", "<svg/>")
	if resp.StatusCode != 200 || !strings.HasPrefix(url, "/a/") || !strings.HasSuffix(url, ".svg") {
		t.Fatalf("upload: %d %q", resp.StatusCode, url)
	}
	if _, url2 := upload("y.svg", "wtok", "<svg/>"); url2 == url {
		t.Errorf("asset ids must be random, not content hashes: %q", url)
	}
	get, err := http.Get(ts.URL + url) // no read key needed: content-hash URL
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(get.Body)
	get.Body.Close()
	if get.StatusCode != 200 || string(body) != "<svg/>" || !strings.Contains(get.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("get asset: %d %q csp=%q", get.StatusCode, body, get.Header.Get("Content-Security-Policy"))
	}
	if r, _ := http.Get(ts.URL + "/a/..%2Fetc.png"); r.StatusCode != 404 {
		t.Errorf("traversal: %d", r.StatusCode)
	}
}

func TestVersionedStatic(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ts := httptest.NewServer(New(st, "wtok", "rkey", t.TempDir()).Handler())
	defer ts.Close()
	resp, err := http.Get(ts.URL + "/?k=rkey")
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	want := "/static/app.js?v=" + uiVersion
	if !strings.Contains(string(page), want) || strings.Contains(string(page), "{{v}}") {
		t.Fatalf("page does not reference %s", want)
	}
	for path, cc := range map[string]string{want: "immutable", "/static/app.js": "no-cache"} {
		r, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		r.Body.Close()
		if r.StatusCode != 200 || !strings.Contains(r.Header.Get("Cache-Control"), cc) {
			t.Errorf("%s: %d %q, want %s", path, r.StatusCode, r.Header.Get("Cache-Control"), cc)
		}
	}
}

func TestStreamUsage(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv := New(st, "wtok", "rkey", t.TempDir())
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	do := func(method, path, body string) *http.Response {
		r, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer wtok")
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	for _, n := range []string{"exp-1", "exp-2", "old"} {
		do("POST", "/api/streams/"+n, `{"x":1}`).Body.Close()
	}
	do("PUT", "/api/dashboards/d", `{"panels":[{"type":"logs","streams":["exp-*"]}]}`).Body.Close()
	resp := do("GET", "/api/streams", "")
	var streams []struct {
		Name   string   `json:"name"`
		UsedBy []string `json:"used_by"`
	}
	json.NewDecoder(resp.Body).Decode(&streams)
	resp.Body.Close()
	used := map[string]int{}
	for _, s := range streams {
		used[s.Name] = len(s.UsedBy)
	}
	if used["exp-1"] != 1 || used["exp-2"] != 1 || used["old"] != 0 || streams[0].Name != "old" {
		t.Fatalf("streams=%+v (want newest first, old orphaned)", streams)
	}
	resp = do("GET", "/api/dashboards", "")
	var dash []struct{ Streams int }
	json.NewDecoder(resp.Body).Decode(&dash)
	resp.Body.Close()
	if len(dash) != 1 || dash[0].Streams != 2 {
		t.Fatalf("dashboards=%+v", dash)
	}
}
