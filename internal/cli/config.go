package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// serverConfig is written by `pipeshare serve` and read by every other
// command, so the person who started the server needs no setup. On clusters
// with a shared home directory this also configures the compute nodes.
type serverConfig struct {
	URL     string `json:"url"`
	Token   string `json:"token"`
	ReadKey string `json:"read_key"`
}

func homeDir(xdgVar, fallback string) (string, error) {
	if d := os.Getenv(xdgVar); d != "" {
		return d, nil
	}
	h, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(h, fallback), nil
}

func configPath() (string, error) {
	d, err := homeDir("XDG_CONFIG_HOME", ".config")
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "pipeshare", "server.json"), nil
}

func defaultDataDir() string {
	d, err := homeDir("XDG_DATA_HOME", filepath.Join(".local", "share"))
	if err != nil {
		return "pipeshare-data"
	}
	return filepath.Join(d, "pipeshare")
}

func writeConfig(c serverConfig) (string, error) {
	p, err := configPath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return "", err
	}
	b, _ := json.MarshalIndent(c, "", "  ")
	return p, os.WriteFile(p, b, 0o600)
}

// newClient resolves the server URL and token: PIPESHARE_URL/PIPESHARE_TOKEN
// if set, otherwise the config file written by `pipeshare serve`.
func newClient() (*client, error) {
	envURL := strings.TrimRight(os.Getenv("PIPESHARE_URL"), "/")
	envToken := os.Getenv("PIPESHARE_TOKEN")
	c := &client{base: envURL, token: envToken, http: &http.Client{Timeout: 30 * time.Second}}
	if envURL != "" && envToken != "" {
		return c, nil
	}
	p, err := configPath()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("no server configured (%s not found)\nhint: run `pipeshare serve`, or set PIPESHARE_URL and PIPESHARE_TOKEN", p)
		}
		return nil, fmt.Errorf("cannot read %s: %v\nhint: set PIPESHARE_URL and PIPESHARE_TOKEN instead", p, err)
	}
	var sc serverConfig
	if err := json.Unmarshal(b, &sc); err != nil || sc.URL == "" || sc.Token == "" {
		return nil, fmt.Errorf("invalid %s\nhint: restart `pipeshare serve` to rewrite it", p)
	}
	if envURL != "" && envURL != sc.URL {
		return nil, fmt.Errorf("PIPESHARE_URL=%s but %s is for %s\nhint: also set PIPESHARE_TOKEN for that server", envURL, p, sc.URL)
	}
	c.base = sc.URL
	if c.token == "" {
		c.token = sc.Token
	}
	return c, nil
}
