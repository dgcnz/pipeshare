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

	"pipeshare/internal/server"
	"pipeshare/internal/store"
)

type authFile struct {
	WriteToken string `json:"write_token"`
	ReadKey    string `json:"read_key"`
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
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

func runServe(addr, dataDir string, retain int64) int {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return report(err)
	}
	st, err := store.Open(filepath.Join(dataDir, "pipeshare.db"))
	if err != nil {
		return report(err)
	}
	defer st.Close()
	st.Retain = retain

	var writeToken, readKey string
	if !isLoopback(addr) {
		a, err := loadAuth(dataDir)
		if err != nil {
			return report(err)
		}
		writeToken, readKey = a.WriteToken, a.ReadKey
	}
	srv := server.New(st, writeToken, readKey, filepath.Join(dataDir, "assets"))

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
	fmt.Printf("pipeshare serving on %s (data: %s)\n", base, dataDir)
	if writeToken != "" {
		fmt.Printf("auth enabled (non-localhost address). On clients:\n")
		fmt.Printf("  export PIPESHARE_URL=%s PIPESHARE_TOKEN=%s\n", base, writeToken)
		fmt.Printf("read-only browser link: %s/?k=%s\n", base, readKey)
	} else {
		fmt.Printf("open %s/  (localhost only, no auth)\n", base)
	}
	hs := &http.Server{Handler: srv.Handler()} // no WriteTimeout: SSE connections are long-lived
	if err := hs.Serve(ln); err != nil {
		log.Println(err)
		return exitUsage
	}
	return exitOK
}
