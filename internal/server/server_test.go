package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pipeshare/internal/store"
)

// testAPI runs a server and returns a request helper (write token, batch
// header and If-Match given as extra header pairs).
func testAPI(t *testing.T) func(method, path, body string, hdr ...string) (int, any) {
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ts := httptest.NewServer(New(st, "wtok", "rkey", t.TempDir()).Handler())
	t.Cleanup(ts.Close)
	return func(method, path, body string, hdr ...string) (int, any) {
		r, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		for i := 0; i+1 < len(hdr); i += 2 {
			r.Header.Set(hdr[i], hdr[i+1])
		}
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out any
		json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}
}

const auth = "Authorization"

func TestAuth(t *testing.T) {
	do := testAPI(t)
	if code, _ := do("POST", "/api/streams", "", auth, "Bearer wrong"); code != 401 {
		t.Fatalf("create with bad token: %d", code)
	}
	_, res := do("POST", "/api/streams", "", auth, "Bearer wtok")
	id, _ := res.(map[string]any)["id"].(string)
	if len(id) != 8 {
		t.Fatalf("create: %v", res)
	}
	cases := []struct {
		method, path string
		hdr          []string
		want         int
	}{
		{"POST", "/api/streams/" + id, []string{"Pipeshare-Batch", "p:0"}, 401},
		{"POST", "/api/streams/" + id + "?k=rkey", []string{"Pipeshare-Batch", "p:0"}, 401}, // read key cannot write
		{"POST", "/api/streams/" + id, []string{auth, "Bearer wtok"}, 400},                  // batch header required
		{"POST", "/api/streams/" + id, []string{auth, "Bearer wtok", "Pipeshare-Batch", "p:0"}, 200},
		{"GET", "/api/streams/" + id, nil, 401},
		{"GET", "/api/streams/" + id + "?k=rkey", nil, 200},
		{"GET", "/s/" + id + "?k=rkey", nil, 200},
		{"GET", "/s/" + id + "?k=wrong", nil, 401},
		{"POST", "/api/streams/bad%20name", []string{auth, "Bearer wtok", "Pipeshare-Batch", "p:0"}, 400},
	}
	for _, c := range cases {
		if got, _ := do(c.method, c.path, `{"x":1}`, c.hdr...); got != c.want {
			t.Errorf("%s %s %v: got %d want %d", c.method, c.path, c.hdr, got, c.want)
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

func TestStreamsAndDashboards(t *testing.T) {
	do := testAPI(t)
	w := []string{auth, "Bearer wtok"}
	create := func() string {
		_, res := do("POST", "/api/streams", "", w...)
		return res.(map[string]any)["id"].(string)
	}
	push := func(id, producer string) int {
		code, _ := do("POST", "/api/streams/"+id, `{"x":1}`, append(w, "Pipeshare-Batch", producer+":0")...)
		return code
	}
	a, b, idle := create(), create(), create()
	if push(a, "p") != 200 || push(a, "q") != 409 || push(b, "q") != 200 || push("nope1234", "p") != 404 {
		t.Fatal("one producer per stream; unknown streams rejected")
	}
	spec := `{"title":"t","panels":[{"type":"logs","streams":["` + a + `"]}]}`
	if code, _ := do("PUT", "/api/dashboards/d", spec, w...); code != 200 {
		t.Fatalf("create dashboard: %d", code)
	}
	if code, _ := do("PUT", "/api/dashboards/d", spec, w...); code != 428 {
		t.Fatalf("blind overwrite: %d", code)
	}
	if code, _ := do("PUT", "/api/dashboards/d", spec, append(w, "If-Match", `"1"`)...); code != 200 {
		t.Fatalf("update: %d", code)
	}
	if code, _ := do("PUT", "/api/dashboards/d", spec, append(w, "If-Match", `"1"`)...); code != 412 {
		t.Fatalf("stale update: %d", code)
	}
	// replace a -> b in every dashboard; that bumps the version
	if code, res := do("POST", "/api/streams/"+a+"/replace?with="+b, "", w...); code != 200 {
		t.Fatalf("replace: %d %v", code, res)
	}
	_, dr := do("GET", "/api/dashboards/d?k=rkey", "")
	d := dr.(map[string]any)
	if d["version"].(float64) != 3 || !strings.Contains(fmt.Sprint(d["spec"]), b) || strings.Contains(fmt.Sprint(d["spec"]), a) {
		t.Fatalf("after replace: %v", d)
	}
	if code, _ := do("POST", "/api/streams/"+a+"/replace?with="+b, "", w...); code != 404 {
		t.Fatalf("replace of a stream no dashboard shows: %d", code)
	}
	if code, _ := do("GET", "/api/rows?k=rkey&streams="+b+","+idle, ""); code != 200 {
		t.Fatalf("rows: %d", code)
	}
	if code, _ := do("GET", "/api/rows?k=rkey&streams=exp-*", ""); code != 400 {
		t.Fatalf("globs are not ids: %d", code)
	}

	// a: no dashboard but its push is running; idle: neither (orphan); b: shown
	_, list := do("GET", "/api/streams?k=rkey", "")
	got := map[string]string{}
	for _, x := range list.([]any) {
		m := x.(map[string]any)
		got[m["id"].(string)] = fmt.Sprintf("live=%v used=%d", m["live"], len(m["used_by"].([]any)))
	}
	want := map[string]string{a: "live=true used=0", b: "live=true used=1", idle: "live=false used=0"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("streams: got %v want %v", got, want)
	}
}

func TestPushState(t *testing.T) {
	now := time.Now().UTC()
	at := func(d time.Duration) string { return now.Add(-d).Format("2006-01-02T15:04:05.000000Z") }
	for _, c := range []struct {
		si   store.StreamInfo
		want string
	}{
		{store.StreamInfo{}, "never"},
		{store.StreamInfo{Claimed: true, LastSeen: at(time.Minute)}, "running"},
		{store.StreamInfo{Claimed: true, LastSeen: at(time.Hour)}, "lost"},
		{store.StreamInfo{Claimed: true, Ended: true, LastSeen: at(time.Hour)}, "ended"},
	} {
		if got := pushState(c.si); got != c.want {
			t.Errorf("%+v: got %s, want %s", c.si, got, c.want)
		}
	}
}
