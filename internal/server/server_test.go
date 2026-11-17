package server

import (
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
	ts := httptest.NewServer(New(st, "wtok", "rkey").Handler())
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
