package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// Exit codes.
const (
	exitOK          = 0
	exitUsage       = 1
	exitUnreachable = 2
)

type client struct {
	base  string
	token string
	http  *http.Client
}

func newClient() *client {
	base := strings.TrimRight(os.Getenv("PIPESHARE_URL"), "/")
	if base == "" {
		base = "http://127.0.0.1:8080"
	}
	return &client{base: base, token: os.Getenv("PIPESHARE_TOKEN"), http: &http.Client{Timeout: 30 * time.Second}}
}

// apiErr is a non-2xx response from the server.
type apiErr struct {
	Status int
	Body   struct {
		Error  string   `json:"error"`
		Hint   string   `json:"hint"`
		Errors []string `json:"errors"`
	}
}

func (e *apiErr) Error() string {
	var b strings.Builder
	b.WriteString(e.Body.Error)
	for _, s := range e.Body.Errors {
		b.WriteString("\n  " + s)
	}
	if e.Body.Hint != "" {
		b.WriteString("\nhint: " + e.Body.Hint)
	}
	return b.String()
}

// netErr means the server could not be reached.
type netErr struct {
	base string
	err  error
}

func (e *netErr) Error() string {
	return fmt.Sprintf("cannot reach pipeshare server at %s (%v)\nhint: start one with `pipeshare serve` or set PIPESHARE_URL", e.base, e.err)
}

func (c *client) do(method, path string, body []byte, header map[string]string, out any) error {
	req, err := http.NewRequest(method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return &netErr{c.base, err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return &netErr{c.base, err}
	}
	if resp.StatusCode >= 300 {
		e := &apiErr{Status: resp.StatusCode}
		if json.Unmarshal(data, &e.Body) != nil || e.Body.Error == "" {
			e.Body.Error = fmt.Sprintf("server returned %s", resp.Status)
		}
		return e
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

func (c *client) url(path string) string { return c.base + path }

func isNotFound(err error) bool {
	var e *apiErr
	return errors.As(err, &e) && e.Status == 404
}

// report prints an error and returns the matching exit code.
func report(err error) int {
	fmt.Fprintln(os.Stderr, "error:", err)
	var ne *netErr
	if errors.As(err, &ne) {
		return exitUnreachable
	}
	return exitUsage
}
