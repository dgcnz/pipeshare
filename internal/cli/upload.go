package cli

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

// runUpload uploads files and prints one asset path per line, so that
// scripts can do: img=$(pipeshare upload sample.png)
func runUpload(c *client, files []string, asJSON bool) int {
	up := *c
	up.http = &http.Client{Timeout: 10 * time.Minute}
	var results []map[string]any
	for _, f := range files {
		body, err := os.ReadFile(f)
		if err != nil {
			return report(err)
		}
		var res struct {
			URL   string `json:"url"`
			Bytes int64  `json:"bytes"`
		}
		if err := up.do("POST", "/api/assets?name="+url.QueryEscape(filepath.Base(f)), body, nil, &res); err != nil {
			fmt.Fprintf(os.Stderr, "%s: ", f)
			return report(err)
		}
		if asJSON {
			results = append(results, map[string]any{"file": f, "url": res.URL, "bytes": res.Bytes, "full_url": c.url(res.URL)})
		} else {
			fmt.Println(res.URL)
		}
	}
	if asJSON {
		printJSON(results)
	}
	return exitOK
}
