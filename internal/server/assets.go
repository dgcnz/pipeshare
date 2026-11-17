package server

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const maxAsset = 95 << 20 // 95 MiB: stays under Cloudflare's 100 MB request limit

// assetTypes are the uploadable file types, by extension.
var assetTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif",
	".webp": "image/webp", ".svg": "image/svg+xml", ".mp4": "video/mp4", ".webm": "video/webm",
	".csv": "text/csv; charset=utf-8", ".json": "application/json", ".txt": "text/plain; charset=utf-8",
}

var assetNameRe = regexp.MustCompile(`^[0-9a-f]{32}\.[a-z0-9]{2,5}$`)

func allowedExts() string {
	exts := make([]string, 0, len(assetTypes))
	for e := range assetTypes {
		exts = append(exts, e)
	}
	return strings.Join(sortStrings(exts), " ")
}

// uploadAsset stores the request body under a random id and returns its URL path.
// The id is random (not a content hash) because asset URLs work without the
// read key: a hash of a small, predictable file could be guessed.
// POST /api/assets?name=step_500.png
func (s *Server) uploadAsset(w http.ResponseWriter, r *http.Request) {
	if s.AssetDir == "" {
		fail(w, 501, "assets are disabled on this server", "")
		return
	}
	name := r.URL.Query().Get("name")
	ext := strings.ToLower(filepath.Ext(name))
	if _, ok := assetTypes[ext]; !ok {
		fail(w, 400, fmt.Sprintf("unsupported file type %q", ext), "pass ?name=<file> with one of: "+allowedExts())
		return
	}
	if err := os.MkdirAll(s.AssetDir, 0o755); err != nil {
		fail(w, 500, err.Error(), "")
		return
	}
	tmp, err := os.CreateTemp(s.AssetDir, ".upload-*")
	if err != nil {
		fail(w, 500, err.Error(), "")
		return
	}
	defer os.Remove(tmp.Name())
	n, err := io.Copy(tmp, http.MaxBytesReader(w, r.Body, maxAsset))
	tmp.Close()
	if err != nil {
		fail(w, 413, "upload failed or too large", "files are limited to 95 MiB")
		return
	}
	id := make([]byte, 16)
	rand.Read(id)
	file := hex.EncodeToString(id) + ext
	if err := os.Rename(tmp.Name(), filepath.Join(s.AssetDir, file)); err != nil {
		fail(w, 500, err.Error(), "")
		return
	}
	writeJSON(w, 200, map[string]any{"url": "/a/" + file, "bytes": n})
}

// serveAsset serves an uploaded file. Asset URLs contain a random 128-bit id,
// so they work without the read key (like a share link) and can be
// used directly in <img> tags and Vega-Lite image marks.
func (s *Server) serveAsset(w http.ResponseWriter, r *http.Request) {
	file := r.PathValue("file")
	if s.AssetDir == "" || !assetNameRe.MatchString(file) {
		http.NotFound(w, r)
		return
	}
	ct, ok := assetTypes[filepath.Ext(file)]
	if !ok {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(filepath.Join(s.AssetDir, file))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	// Uploaded SVGs could carry scripts; never let an asset run in our origin.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self' data:; media-src 'self'; style-src 'unsafe-inline'; sandbox")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, file, st.ModTime(), f)
}
