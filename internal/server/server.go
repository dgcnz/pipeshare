// Package server implements the pipeshare HTTP API, live updates and web UI.
package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"pipeshare/internal/docs"
	"pipeshare/internal/spec"
	"pipeshare/internal/store"
)

//go:embed web
var webFS embed.FS

const maxBody = 32 << 20 // 32 MiB per ingest request

type Server struct {
	Store *store.Store
	// If WriteToken is empty, auth is disabled (localhost mode).
	WriteToken string
	ReadKey    string
	// AssetDir holds uploaded files; empty disables uploads.
	AssetDir string
	hub      *hub
}

func New(st *store.Store, writeToken, readKey, assetDir string) *Server {
	return &Server{Store: st, WriteToken: writeToken, ReadKey: readKey, AssetDir: assetDir, hub: newHub()}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/streams/{name}", s.write(s.pushStream))
	mux.HandleFunc("GET /api/streams", s.read(s.listStreams))
	mux.HandleFunc("GET /api/streams/{name}", s.read(s.getStream))
	mux.HandleFunc("DELETE /api/streams/{name}", s.write(s.deleteStream))
	mux.HandleFunc("GET /api/rows", s.read(s.rows))
	mux.HandleFunc("GET /api/live", s.read(s.live))
	mux.HandleFunc("PUT /api/dashboards/{name}", s.write(s.putDashboard))
	mux.HandleFunc("GET /api/dashboards", s.read(s.listDashboards))
	mux.HandleFunc("GET /api/dashboards/{name}", s.read(s.getDashboard))
	mux.HandleFunc("DELETE /api/dashboards/{name}", s.write(s.deleteDashboard))
	mux.HandleFunc("POST /api/assets", s.write(s.uploadAsset))
	mux.HandleFunc("GET /a/{file}", s.serveAsset)
	mux.HandleFunc("GET /llms.txt", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		io.WriteString(w, docs.Manual)
	})

	static, _ := fs.Sub(webFS, "web")
	files := http.FileServerFS(static)
	mux.Handle("GET /static/", http.StripPrefix("/static/", staticCache(uiVersion, files)))
	page := s.read(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(indexHTML)
	})
	mux.HandleFunc("GET /d/{name}", page)
	mux.HandleFunc("GET /s/{name}", page)
	mux.HandleFunc("GET /{$}", page)
	return mux
}

// uiVersion is a hash of the embedded UI files. The page references them as
// /static/x?v=<uiVersion>, so a new build always means new URLs: no browser or
// CDN cache (Cloudflare rewrites Cache-Control on .js/.css) can serve a stale
// app.js with a new page.
var uiVersion, indexHTML = func() (string, []byte) {
	h := sha256.New()
	fs.WalkDir(webFS, "web", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := webFS.ReadFile(p)
			h.Write([]byte(p))
			h.Write(b)
		}
		return nil
	})
	v := hex.EncodeToString(h.Sum(nil))[:12]
	page, _ := webFS.ReadFile("web/index.html")
	return v, []byte(strings.ReplaceAll(string(page), "{{v}}", v))
}()

// staticCache lets versioned UI files be cached forever and makes anything
// else revalidate.
func staticCache(version string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("v") == version {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		h.ServeHTTP(w, r)
	})
}

// ---- auth ----

func (s *Server) authed(r *http.Request, allowReadKey bool) bool {
	if s.WriteToken == "" { // misconfigured: fail closed
		return false
	}
	if t, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && eq(t, s.WriteToken) {
		return true
	}
	if allowReadKey {
		k := r.URL.Query().Get("k")
		return k != "" && (eq(k, s.ReadKey) || eq(k, s.WriteToken))
	}
	return false
}

func eq(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }

func (s *Server) read(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authed(r, true) {
			fail(w, 401, "unauthorized", "add ?k=<read key> to the URL or send Authorization: Bearer <token>")
			return
		}
		h(w, r)
	}
}

func (s *Server) write(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.authed(r, false) {
			fail(w, 401, "unauthorized", "set PIPESHARE_TOKEN to the write token printed by `pipeshare serve`")
			return
		}
		h(w, r)
	}
}

// ---- helpers ----

type apiError struct {
	Error  string   `json:"error"`
	Hint   string   `json:"hint,omitempty"`
	Errors []string `json:"errors,omitempty"`
}

func fail(w http.ResponseWriter, code int, msg, hint string) {
	writeJSON(w, code, apiError{Error: msg, Hint: hint})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func (s *Server) nameOK(w http.ResponseWriter, name string) bool {
	if !store.ValidName(name) {
		fail(w, 400, fmt.Sprintf("invalid name %q", name), "use 1-128 characters from A-Z a-z 0-9 . _ -")
		return false
	}
	return true
}

func intParam(r *http.Request, key string, def, maxV int) int {
	v, err := strconv.Atoi(r.URL.Query().Get(key))
	if err != nil || v <= 0 {
		return def
	}
	return min(v, maxV)
}

// patterns parses ?streams=a,exp-* and writes an error response if invalid.
// Only * and ? are supported, so server and browser glob matching agree.
func patterns(w http.ResponseWriter, r *http.Request) ([]string, bool) {
	var out []string
	for _, p := range strings.Split(r.URL.Query().Get("streams"), ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		if strings.ContainsAny(p, `[]\`) {
			fail(w, 400, fmt.Sprintf("invalid stream pattern %q", p), "patterns support only * and ?")
			return nil, false
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		fail(w, 400, "streams parameter required", "e.g. ?streams=exp-*,baseline")
		return nil, false
	}
	return out, true
}

// Bounds on one read request: rows (streams x window) and bytes.
const (
	maxRowsPerRequest  = 200_000
	maxBytesPerRequest = 256 << 20
)

func tooLarge(w http.ResponseWriter) {
	fail(w, 400, fmt.Sprintf("result larger than %d MiB", maxBytesPerRequest>>20), "lower the window/limit or match fewer streams")
}

// urlPath returns a page path, with the read key when auth is enabled.
func (s *Server) urlPath(p string) string {
	if s.ReadKey != "" {
		return p + "?k=" + s.ReadKey
	}
	return p
}

// ---- streams ----

func (s *Server) pushStream(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !s.nameOK(w, name) {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		fail(w, 413, "request body too large", "send at most 32 MiB per request; the CLI batches automatically")
		return
	}
	objs, keys, err := store.ParseBody(body)
	if err != nil {
		fail(w, 400, err.Error(), "send one JSON object per line; nothing from this request was stored")
		return
	}
	var batch *store.Batch
	if h := r.Header.Get("Pipeshare-Batch"); h != "" {
		prod, num, _ := strings.Cut(h, ":")
		n, err := strconv.ParseInt(num, 10, 64)
		if prod == "" || err != nil || n < 0 {
			fail(w, 400, "invalid Pipeshare-Batch header", "format: <producer-id>:<batch number from 0>")
			return
		}
		batch = &store.Batch{Producer: prod, N: n}
	}
	res, err := s.Store.Append(name, objs, keys, batch,
		func(rows []store.Row) { s.hub.publish(name, "rows", map[string]any{"stream": name, "rows": rows}) })
	if err != nil {
		log.Printf("append %s: %v", name, err)
		fail(w, 500, "storage error", "")
		return
	}
	writeJSON(w, 200, map[string]any{
		"accepted": res.Accepted, "last_seq": res.LastSeq, "duplicate": res.Duplicate,
		"url": s.urlPath("/s/" + name),
	})
}

// usage loads streams (newest activity first) and, per dashboard, the stream
// patterns its panels use. A stream no dashboard matches is "orphaned".
func (s *Server) usage() ([]store.StreamInfo, map[string][]string, []store.Dashboard, error) {
	ss, err := s.Store.Streams()
	if err != nil {
		return nil, nil, nil, err
	}
	sort.SliceStable(ss, func(i, j int) bool { return ss[i].LastTS > ss[j].LastTS })
	ds, err := s.Store.Dashboards()
	if err != nil {
		return nil, nil, nil, err
	}
	pats := map[string][]string{}
	for _, d := range ds {
		full, err := s.Store.Dashboard(d.Name)
		if err != nil {
			return nil, nil, nil, err
		}
		if spec, errs := spec.Parse(full.Spec); len(errs) == 0 {
			for _, p := range spec.Panels {
				pats[d.Name] = append(pats[d.Name], p.Streams...)
			}
		}
	}
	return ss, pats, ds, nil
}

func (s *Server) listStreams(w http.ResponseWriter, r *http.Request) {
	ss, pats, ds, err := s.usage()
	if err != nil {
		fail(w, 500, err.Error(), "")
		return
	}
	out := make([]map[string]any, len(ss))
	for i, si := range ss {
		usedBy := []string{}
		for _, d := range ds {
			if store.MatchAny(pats[d.Name], si.Name) {
				usedBy = append(usedBy, d.Name)
			}
		}
		out[i] = map[string]any{"name": si.Name, "rows": si.Rows, "last_seq": si.LastSeq, "last_ts": si.LastTS,
			"fields": si.Fields, "used_by": usedBy, "url": s.urlPath("/s/" + si.Name)}
	}
	writeJSON(w, 200, out)
}

func (s *Server) getStream(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	info, err := s.Store.Stream(name)
	if errors.Is(err, store.ErrNotFound) {
		fail(w, 404, fmt.Sprintf("stream %q not found", name), "`pipeshare ls` lists streams")
		return
	} else if err != nil {
		fail(w, 500, err.Error(), "")
		return
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	rows, err := s.Store.Recent(name, intParam(r, "limit", 5, spec.MaxWindow), after, maxBytesPerRequest)
	if errors.Is(err, store.ErrTooLarge) {
		tooLarge(w)
		return
	} else if err != nil {
		fail(w, 500, err.Error(), "")
		return
	}
	writeJSON(w, 200, map[string]any{"stream": info, "rows": nonNil(rows), "url": s.urlPath("/s/" + name)})
}

func (s *Server) deleteStream(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	reset := func() { s.hub.publish(name, "reset", map[string]any{"stream": name}) }
	if err := s.Store.DeleteStream(name, reset); errors.Is(err, store.ErrNotFound) {
		fail(w, 404, fmt.Sprintf("stream %q not found", name), "")
		return
	} else if err != nil {
		fail(w, 500, err.Error(), "")
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": name})
}

// rows returns the most recent `limit` rows of every stream matching ?streams=.
func (s *Server) rows(w http.ResponseWriter, r *http.Request) {
	pats, ok := patterns(w, r)
	if !ok {
		return
	}
	names, err := s.Store.Match(pats)
	if err != nil {
		fail(w, 500, err.Error(), "")
		return
	}
	limit := intParam(r, "limit", spec.DefaultWindow, spec.MaxWindow)
	if len(names)*limit > maxRowsPerRequest {
		fail(w, 400, fmt.Sprintf("too many rows: %d streams x %d rows exceeds %d", len(names), limit, maxRowsPerRequest),
			"match fewer streams or lower the panel's window")
		return
	}
	out := []store.Row{}
	budget := maxBytesPerRequest
	for _, n := range names {
		rows, err := s.Store.Recent(n, limit, 0, budget)
		if errors.Is(err, store.ErrTooLarge) {
			tooLarge(w)
			return
		} else if err != nil {
			fail(w, 500, err.Error(), "")
			return
		}
		for _, r := range rows {
			budget -= len(r.Data)
		}
		out = append(out, rows...)
	}
	writeJSON(w, 200, map[string]any{"streams": nonNil(names), "rows": out})
}

func sortStrings(xs []string) []string {
	sort.Strings(xs)
	return xs
}

func nonNil[T any](xs []T) []T {
	if xs == nil {
		return []T{}
	}
	return xs
}

// ---- dashboards ----

func (s *Server) putDashboard(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !s.nameOK(w, name) {
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		fail(w, 413, "spec too large", "dashboard specs are limited to 1 MiB")
		return
	}
	d, errs := spec.Parse(body)
	if len(errs) > 0 {
		msgs := make([]string, len(errs))
		for i, e := range errs {
			msgs[i] = e.String()
		}
		writeJSON(w, 400, apiError{Error: "invalid dashboard spec", Errors: msgs, Hint: "`pipeshare docs` has examples; `pipeshare schema` has the full schema"})
		return
	}
	warns, err := spec.Warnings(d, s.Store.FieldsFor)
	if err != nil {
		fail(w, 500, err.Error(), "")
		return
	}
	dry := r.URL.Query().Get("dry_run") != ""
	if !dry {
		if err := s.Store.PutDashboard(name, body); err != nil {
			fail(w, 500, err.Error(), "")
			return
		}
	}
	writeJSON(w, 200, map[string]any{"name": name, "dry_run": dry, "warnings": nonNil(warns), "url": s.urlPath("/d/" + name)})
}

func (s *Server) listDashboards(w http.ResponseWriter, r *http.Request) {
	ss, pats, ds, err := s.usage()
	if err != nil {
		fail(w, 500, err.Error(), "")
		return
	}
	out := make([]map[string]any, len(ds))
	for i, d := range ds {
		n, last := 0, ""
		for _, si := range ss {
			if store.MatchAny(pats[d.Name], si.Name) {
				n++
				last = max(last, si.LastTS)
			}
		}
		out[i] = map[string]any{"name": d.Name, "updated_at": d.UpdatedAt, "streams": n, "last_ts": last,
			"url": s.urlPath("/d/" + d.Name)}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i]["last_ts"].(string) > out[j]["last_ts"].(string) })
	writeJSON(w, 200, out)
}

func (s *Server) getDashboard(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	d, err := s.Store.Dashboard(name)
	if errors.Is(err, store.ErrNotFound) {
		fail(w, 404, fmt.Sprintf("dashboard %q not found", name), "create it with `pipeshare apply "+name+" -f spec.json`")
		return
	} else if err != nil {
		fail(w, 500, err.Error(), "")
		return
	}
	writeJSON(w, 200, map[string]any{"name": d.Name, "spec": d.Spec, "updated_at": d.UpdatedAt, "url": s.urlPath("/d/" + name)})
}

func (s *Server) deleteDashboard(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if err := s.Store.DeleteDashboard(name); errors.Is(err, store.ErrNotFound) {
		fail(w, 404, fmt.Sprintf("dashboard %q not found", name), "")
		return
	} else if err != nil {
		fail(w, 500, err.Error(), "")
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": name})
}

// ---- live updates (SSE) ----

type sseMsg struct {
	event string
	data  []byte
}

type sub struct {
	patterns []string
	ch       chan sseMsg
}

type hub struct {
	mu   sync.Mutex
	subs map[*sub]struct{}
}

func newHub() *hub { return &hub{subs: map[*sub]struct{}{}} }

// publish sends an event about stream to every matching subscriber.
func (h *hub) publish(stream, event string, payload any) {
	data, _ := json.Marshal(payload)
	msg := sseMsg{event, data}
	h.mu.Lock()
	defer h.mu.Unlock()
	for sb := range h.subs {
		if !store.MatchAny(sb.patterns, stream) {
			continue
		}
		select {
		case sb.ch <- msg:
		default: // slow client: drop it; the browser reconnects and re-snapshots
			delete(h.subs, sb)
			close(sb.ch)
		}
	}
}

func (s *Server) live(w http.ResponseWriter, r *http.Request) {
	pats, ok := patterns(w, r)
	if !ok {
		return
	}
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)

	sb := &sub{patterns: pats, ch: make(chan sseMsg, 256)}
	s.hub.mu.Lock()
	s.hub.subs[sb] = struct{}{}
	s.hub.mu.Unlock()
	defer func() {
		s.hub.mu.Lock()
		if _, ok := s.hub.subs[sb]; ok {
			delete(s.hub.subs, sb)
			close(sb.ch)
		}
		s.hub.mu.Unlock()
	}()

	// Each write gets a deadline so a stalled client can't hold the goroutine.
	send := func(s string) bool {
		rc.SetWriteDeadline(time.Now().Add(10 * time.Second))
		_, err := io.WriteString(w, s)
		return err == nil && rc.Flush() == nil
	}
	if !send(": connected\n\n") {
		return
	}
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case msg, ok := <-sb.ch:
			if !ok || !send(fmt.Sprintf("event: %s\ndata: %s\n\n", msg.event, msg.data)) {
				return
			}
		case <-tick.C:
			if !send(": ping\n\n") {
				return
			}
		}
	}
}
