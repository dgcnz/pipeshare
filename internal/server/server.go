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
	mux.HandleFunc("POST /api/streams", s.write(s.createStream))
	mux.HandleFunc("POST /api/streams/{name}", s.write(s.pushStream))
	mux.HandleFunc("POST /api/streams/{name}/replace", s.write(s.replaceStream))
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

// streamIDs parses ?streams=a,b and writes an error response if invalid.
func streamIDs(w http.ResponseWriter, r *http.Request) (map[string]bool, []string, bool) {
	set := map[string]bool{}
	var ids []string
	for _, id := range strings.Split(r.URL.Query().Get("streams"), ",") {
		if id = strings.TrimSpace(id); id == "" || set[id] {
			continue
		}
		if !store.ValidName(id) {
			fail(w, 400, fmt.Sprintf("invalid stream id %q", id), "list exact stream ids, comma-separated")
			return nil, nil, false
		}
		set[id] = true
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		fail(w, 400, "streams parameter required", "e.g. ?streams=k3f9a2bq,p81cd0xa")
		return nil, nil, false
	}
	return set, ids, true
}

// Bounds on one read request: rows (streams x window) and bytes.
const (
	maxRowsPerRequest  = 200_000
	maxBytesPerRequest = 256 << 20
)

func tooLarge(w http.ResponseWriter) {
	fail(w, 400, fmt.Sprintf("result larger than %d MiB", maxBytesPerRequest>>20), "lower the window/limit or list fewer streams")
}

// urlPath returns a page path, with the read key when auth is enabled.
func (s *Server) urlPath(p string) string {
	if s.ReadKey != "" {
		return p + "?k=" + s.ReadKey
	}
	return p
}

// ---- streams ----

// liveFor is how recently a producer must have been heard from (rows or
// heartbeat) to count as running. The CLI sends a heartbeat every minute.
const liveFor = 3 * time.Minute

// pushState says what feeds a stream: "never" (no push yet), "running",
// "ended" (its push said stdin ended) or "lost" (its push went silent without
// saying so: killed, crashed, or it stopped sending after an error).
func pushState(si store.StreamInfo) string {
	switch {
	case !si.Claimed:
		return "never"
	case si.Ended:
		return "ended"
	}
	t, err := time.Parse("2006-01-02T15:04:05.000000Z", si.LastSeen)
	if err == nil && time.Since(t) < liveFor {
		return "running"
	}
	return "lost"
}

func (s *Server) createStream(w http.ResponseWriter, r *http.Request) {
	id, err := s.Store.CreateStream()
	if err != nil {
		fail(w, 500, err.Error(), "")
		return
	}
	writeJSON(w, 200, map[string]any{"id": id, "url": s.urlPath("/s/" + id)})
}

func (s *Server) pushStream(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !s.nameOK(w, name) {
		return
	}
	prod, num, _ := strings.Cut(r.Header.Get("Pipeshare-Batch"), ":")
	n, err := strconv.ParseInt(num, 10, 64)
	if prod == "" || err != nil || n < 0 {
		fail(w, 400, "missing or invalid Pipeshare-Batch header", "format: <producer-id>:<batch number from 0>; `pipeshare stream push` sets it")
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
	res, err := s.Store.Append(name, objs, keys, store.Batch{Producer: prod, N: n, End: r.Header.Get("Pipeshare-End") != ""},
		func(rows []store.Row) { s.hub.publish(name, "rows", map[string]any{"stream": name, "rows": rows}) })
	switch {
	case errors.Is(err, store.ErrNotFound):
		fail(w, 404, fmt.Sprintf("stream %q not found", name), "create a stream first: id=$(pipeshare stream create)")
		return
	case errors.Is(err, store.ErrTaken):
		fail(w, 409, fmt.Sprintf("stream %q already has a producer", name),
			"each push fills its own new stream: id=$(pipeshare stream create), push to it, then `pipeshare stream replace <old> <new>`")
		return
	case err != nil:
		log.Printf("append %s: %v", name, err)
		fail(w, 500, "storage error", "")
		return
	}
	writeJSON(w, 200, map[string]any{
		"accepted": res.Accepted, "last_seq": res.LastSeq, "duplicate": res.Duplicate,
		"url": s.urlPath("/s/" + name),
	})
}

// replaceStream points every dashboard that shows stream {name} at stream ?with= instead.
func (s *Server) replaceStream(w http.ResponseWriter, r *http.Request) {
	old, repl := r.PathValue("name"), r.URL.Query().Get("with")
	if !s.nameOK(w, old) || !s.nameOK(w, repl) {
		return
	}
	if old == repl {
		fail(w, 400, "old and new stream are the same", "")
		return
	}
	if _, err := s.Store.Stream(repl); errors.Is(err, store.ErrNotFound) {
		fail(w, 404, fmt.Sprintf("stream %q not found", repl), "create it with `pipeshare stream create` and push to it first")
		return
	} else if err != nil {
		fail(w, 500, err.Error(), "")
		return
	}
	names, err := s.Store.RewriteDashboards(func(b []byte) ([]byte, bool, error) { return spec.ReplaceStream(b, old, repl) })
	if err != nil {
		fail(w, 500, err.Error(), "")
		return
	}
	if len(names) == 0 {
		fail(w, 404, fmt.Sprintf("no dashboard shows stream %q", old), "`pipeshare ls` shows which dashboards use which streams")
		return
	}
	writeJSON(w, 200, map[string]any{"old": old, "new": repl, "dashboards": names})
}

// usage loads streams (newest activity first), dashboards, and per dashboard
// the set of stream ids its panels show. A stream that no dashboard shows and
// no running producer feeds is an orphan, safe to delete.
func (s *Server) usage() ([]store.StreamInfo, map[string]map[string]bool, []store.Dashboard, error) {
	ss, err := s.Store.Streams()
	if err != nil {
		return nil, nil, nil, err
	}
	sort.SliceStable(ss, func(i, j int) bool { return max(ss[i].LastTS, ss[i].CreatedAt) > max(ss[j].LastTS, ss[j].CreatedAt) })
	ds, err := s.Store.Dashboards()
	if err != nil {
		return nil, nil, nil, err
	}
	uses := map[string]map[string]bool{}
	for _, d := range ds {
		uses[d.Name] = map[string]bool{}
		if sp, errs := spec.Parse(d.Spec); len(errs) == 0 {
			for _, p := range sp.Panels {
				for _, id := range p.Streams {
					uses[d.Name][id] = true
				}
			}
		}
	}
	return ss, uses, ds, nil
}

func (s *Server) listStreams(w http.ResponseWriter, r *http.Request) {
	ss, uses, ds, err := s.usage()
	if err != nil {
		fail(w, 500, err.Error(), "")
		return
	}
	out := make([]map[string]any, len(ss))
	for i, si := range ss {
		usedBy := []string{}
		for _, d := range ds {
			if uses[d.Name][si.ID] {
				usedBy = append(usedBy, d.Name)
			}
		}
		out[i] = map[string]any{"id": si.ID, "rows": si.Rows, "last_seq": si.LastSeq, "last_ts": si.LastTS,
			"created_at": si.CreatedAt, "live": pushState(si) == "running", "push": pushState(si), "last_seen": si.LastSeen, "fields": si.Fields, "used_by": usedBy, "url": s.urlPath("/s/" + si.ID)}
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
	info.Push = pushState(*info)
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

// rows returns the most recent `limit` rows of each stream in ?streams=.
func (s *Server) rows(w http.ResponseWriter, r *http.Request) {
	_, ids, ok := streamIDs(w, r)
	if !ok {
		return
	}
	limit := intParam(r, "limit", spec.DefaultWindow, spec.MaxWindow)
	if len(ids)*limit > maxRowsPerRequest {
		fail(w, 400, fmt.Sprintf("too many rows: %d streams x %d rows exceeds %d", len(ids), limit, maxRowsPerRequest),
			"list fewer streams or lower the panel's window")
		return
	}
	out := []store.Row{}
	budget := maxBytesPerRequest
	for _, id := range ids {
		rows, err := s.Store.Recent(id, limit, 0, budget)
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
	writeJSON(w, 200, map[string]any{"rows": out})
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

// putDashboard creates or replaces a dashboard. Replacing one requires
// If-Match with the version the writer read (`GET` returns it as ETag), so
// concurrent writers can't silently overwrite each other.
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
	var ifVersion int64
	if h := r.Header.Get("If-Match"); h != "" {
		if ifVersion, err = strconv.ParseInt(strings.Trim(h, `"`), 10, 64); err != nil || ifVersion <= 0 {
			fail(w, 400, "invalid If-Match header", `send the version from GET, e.g. If-Match: "3"`)
			return
		}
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
	var prev *spec.Dashboard
	if old, err := s.Store.Dashboard(name); err == nil {
		prev, _ = spec.Parse(old.Spec)
	}
	warns, err := spec.Warnings(d, prev, s.Store.FieldsFor)
	if err != nil {
		fail(w, 500, err.Error(), "")
		return
	}
	dry := r.URL.Query().Get("dry_run") != ""
	version, err := s.Store.PutDashboard(name, body, ifVersion, dry)
	var ve *store.VersionError
	switch {
	case errors.Is(err, store.ErrVersionRequired):
		fail(w, 428, fmt.Sprintf("dashboard %q already exists", name),
			fmt.Sprintf("edit what is there: `pipeshare dash get %s > d.json`, change d.json, `pipeshare dash apply %s -f d.json`", name, name))
		return
	case errors.As(err, &ve) && ve.Current == 0:
		fail(w, 412, fmt.Sprintf("dashboard %q does not exist (deleted?)", name), "remove _version from the spec to create it")
		return
	case errors.As(err, &ve):
		fail(w, 412, fmt.Sprintf("dashboard %q changed since you read it (you have version %d, current is %d)", name, ifVersion, ve.Current),
			fmt.Sprintf("someone else edited it: run `pipeshare dash get %s` and redo your change on the current spec", name))
		return
	case err != nil:
		fail(w, 500, err.Error(), "")
		return
	}
	writeJSON(w, 200, map[string]any{"name": name, "version": version, "dry_run": dry, "warnings": nonNil(warns), "url": s.urlPath("/d/" + name)})
}

func (s *Server) listDashboards(w http.ResponseWriter, r *http.Request) {
	ss, uses, ds, err := s.usage()
	if err != nil {
		fail(w, 500, err.Error(), "")
		return
	}
	out := make([]map[string]any, len(ds))
	for i, d := range ds {
		n, running, last := 0, 0, ""
		for _, si := range ss {
			if uses[d.Name][si.ID] {
				n++
				last = max(last, si.LastTS)
				if pushState(si) == "running" {
					running++
				}
			}
		}
		out[i] = map[string]any{"name": d.Name, "version": d.Version, "updated_at": d.UpdatedAt, "streams": n, "running": running, "last_ts": last,
			"url": s.urlPath("/d/" + d.Name)}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i]["last_ts"].(string) > out[j]["last_ts"].(string) })
	writeJSON(w, 200, out)
}

func (s *Server) getDashboard(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	d, err := s.Store.Dashboard(name)
	if errors.Is(err, store.ErrNotFound) {
		fail(w, 404, fmt.Sprintf("dashboard %q not found", name), "create it with `pipeshare dash apply "+name+" -f spec.json`")
		return
	} else if err != nil {
		fail(w, 500, err.Error(), "")
		return
	}
	w.Header().Set("ETag", fmt.Sprintf(`"%d"`, d.Version))
	writeJSON(w, 200, map[string]any{"name": d.Name, "spec": d.Spec, "version": d.Version, "updated_at": d.UpdatedAt, "url": s.urlPath("/d/" + name)})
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
	streams map[string]bool
	ch      chan sseMsg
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
		if !sb.streams[stream] {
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
	set, _, ok := streamIDs(w, r)
	if !ok {
		return
	}
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)

	sb := &sub{streams: set, ch: make(chan sseMsg, 256)}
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
