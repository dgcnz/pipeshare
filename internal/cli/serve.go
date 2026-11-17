package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"pipeshare/internal/server"
	"pipeshare/internal/store"
)

type authFile struct {
	WriteToken string `json:"write_token"`
	ReadKey    string `json:"read_key"`
}

// loadAuth returns persisted credentials, creating them on first use.
func loadAuth(dir string) (*authFile, error) {
	p := filepath.Join(dir, "auth.json")
	var a authFile
	b, err := os.ReadFile(p)
	if err == nil {
		if err := json.Unmarshal(b, &a); err == nil && a.WriteToken != "" && a.ReadKey != "" {
			return &a, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	a = authFile{WriteToken: "ps_w_" + randHex(16), ReadKey: randHex(12)}
	b, _ = json.MarshalIndent(a, "", "  ")
	return &a, os.WriteFile(p, b, 0o600)
}

func runServe(addr, dataDir string, retain int64, publicURL string) int {
	dataDir, err := filepath.Abs(dataDir)
	if err != nil {
		return report(err)
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return report(err)
	}
	st, err := store.Open(filepath.Join(dataDir, "pipeshare.db"))
	if err != nil {
		return report(err)
	}
	defer st.Close()
	st.Retain = retain

	// Auth is always on: even localhost is shared on cluster login nodes, and
	// any website could otherwise write to a local server.
	a, err := loadAuth(dataDir)
	if err != nil {
		return report(err)
	}
	srv := server.New(st, a.WriteToken, a.ReadKey, filepath.Join(dataDir, "assets"))

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return report(err)
	}
	base := "http://" + ln.Addr().String()
	if host, port, _ := net.SplitHostPort(ln.Addr().String()); host == "::" || host == "0.0.0.0" {
		if h, err := os.Hostname(); err == nil {
			base = "http://" + net.JoinHostPort(h, port)
		}
	}
	if publicURL != "" { // behind a proxy/tunnel: clients use this address
		base = strings.TrimRight(publicURL, "/")
		if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
			ln.Close()
			return report(fmt.Errorf("--public-url must start with http:// or https://"))
		}
	}
	cfg, err := writeConfig(serverConfig{URL: base, Token: a.WriteToken, ReadKey: a.ReadKey})
	if err != nil {
		ln.Close()
		return report(fmt.Errorf("cannot write client config: %v", err))
	}
	fmt.Printf("pipeshare serving on %s\n", base)
	fmt.Printf("  data:   %s\n", dataDir)
	fmt.Printf("  config: %s (CLI on machines sharing this home dir needs no setup)\n", cfg)
	fmt.Printf("  open:   %s/?k=%s\n", base, a.ReadKey)
	fmt.Printf("  other machines: export PIPESHARE_URL=%s PIPESHARE_TOKEN=%s\n", base, a.WriteToken)
	// No WriteTimeout: SSE connections are long-lived (they set per-write deadlines).
	hs := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	if err := hs.Serve(ln); err != nil {
		log.Println(err)
		return exitUsage
	}
	return exitOK
}
