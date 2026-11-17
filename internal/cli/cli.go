// Package cli implements the pipeshare command line.
package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"pipeshare/internal/docs"
	"pipeshare/internal/spec"
	"pipeshare/internal/store"
)

// args holds positional arguments and flags, which may appear in any order.
type args struct {
	pos   []string
	flags map[string]string
}

// parse splits argv into positionals and flags. valueFlags take a value
// (`-f x`, `--limit=5`); every other flag is boolean.
func parse(argv []string, valueFlags ...string) (*args, error) {
	takes := map[string]bool{}
	for _, f := range valueFlags {
		takes[f] = true
	}
	a := &args{flags: map[string]string{}}
	for i := 0; i < len(argv); i++ {
		s := argv[i]
		if s == "-" || !strings.HasPrefix(s, "-") {
			a.pos = append(a.pos, s)
			continue
		}
		if s == "--" {
			a.pos = append(a.pos, argv[i+1:]...)
			break
		}
		name, val, hasVal := strings.Cut(strings.TrimLeft(s, "-"), "=")
		if takes[name] && !hasVal {
			if i+1 >= len(argv) {
				return nil, fmt.Errorf("flag %s needs a value", s)
			}
			i++
			val = argv[i]
		} else if !takes[name] && hasVal {
			return nil, fmt.Errorf("flag --%s does not take a value", name)
		}
		a.flags[name] = val
	}
	return a, nil
}

func (a *args) has(f string) bool { _, ok := a.flags[f]; return ok }

func (a *args) str(def string, names ...string) string {
	for _, n := range names {
		if v, ok := a.flags[n]; ok {
			return v
		}
	}
	return def
}

func (a *args) int(def int, names ...string) (int, error) {
	s := a.str("", names...)
	if s == "" {
		return def, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("--%s must be a positive integer", names[0])
	}
	return n, nil
}

// check rejects flags that the command does not know.
func (a *args) check(known ...string) error {
	k := map[string]bool{"json": true}
	for _, f := range known {
		k[f] = true
	}
	for f := range a.flags {
		if !k[f] {
			return fmt.Errorf("unknown flag --%s", f)
		}
	}
	return nil
}

func usageErr(err error, cmd string) int {
	fmt.Fprintf(os.Stderr, "error: %v\nhint: see `pipeshare %s --help`\n", err, cmd)
	return exitUsage
}

var cmdHelp = map[string]string{
	"push":   "cmd | pipeshare push [<stream>] [--tee] [--buffer N]\n  Append stdin (one JSON object per line) to a stream, creating it if needed.\n  Without <stream>, each row goes to the stream named by its \"_stream\" field\n  (one collector, many streams).\n  --tee copies stdin to stdout. --buffer is the max lines held while the server\n  is unreachable (default 10000; oldest dropped). Lines > 1 MiB and fields\n  starting with _ are rejected. Summary goes to stderr (--json: stdout).\n  Example: python train.py | pipeshare push exp-42 --tee",
	"apply":  "pipeshare apply <name> -f spec.json [--dry-run]\n  Create or replace a dashboard (-f - reads stdin). Same name = same URL.\n  Errors reject the spec; warnings (e.g. fields not in the data yet) don't.\n  See `pipeshare docs` for spec examples, `pipeshare schema` for the schema.",
	"get":    "pipeshare get <stream|dashboard> [-n N]\n  Stream: row count, fields and the last N rows as JSONL (default 5).\n  Dashboard: its URL and spec.",
	"ls":     "pipeshare ls\n  List streams (rows, fields) and dashboards.",
	"rm":     "pipeshare rm <name> [--stream|--dashboard]\n  Delete a stream or dashboard. Use --stream/--dashboard if both exist.",
	"serve":  "pipeshare serve [--addr 127.0.0.1:8080] [--data DIR] [--retain N] [--public-url URL]\n  Run the server (data default: ~/.local/share/pipeshare). --retain caps rows\n  kept per stream (default 1000000; oldest dropped). Writes ~/.config/pipeshare/\n  server.json so the CLI finds the server and token; elsewhere set PIPESHARE_URL\n  and PIPESHARE_TOKEN. Use --addr 0.0.0.0:8080 to accept other machines, or keep localhost behind\n  a proxy/tunnel and pass --public-url https://host so printed URLs are right.",
	"upload": "pipeshare upload <file>...\n  Upload images, videos or CSV/JSON files. Prints one URL path per file\n  (e.g. /a/3f2c....png) to put in a row field or a Vega-Lite data url.\n  Example:\n    img=$(pipeshare upload s.png)\n    jq -nc --arg img \"$img\" '{step: 500, image: $img}' | pipeshare push samples",
	"docs":   "pipeshare docs\n  Print the full manual (also served at /llms.txt).",
	"schema": "pipeshare schema\n  Print the JSON Schema of dashboard specs.",
}

// Run executes the CLI and returns the process exit code.
func Run(argv []string) int {
	if len(argv) == 0 || argv[0] == "-h" || argv[0] == "--help" || argv[0] == "help" {
		fmt.Print(docs.Help)
		return exitOK
	}
	cmd, rest := argv[0], argv[1:]
	if _, ok := cmdHelp[cmd]; !ok {
		fmt.Fprintf(os.Stderr, "error: unknown command %q\nhint: run `pipeshare --help`\n", cmd)
		return exitUsage
	}
	for _, s := range rest {
		if s == "-h" || s == "--help" {
			fmt.Println(cmdHelp[cmd])
			return exitOK
		}
	}
	a, err := parse(rest, "f", "file", "n", "limit", "addr", "data", "retain", "buffer", "public-url")
	if err != nil {
		return usageErr(err, cmd)
	}
	asJSON := a.has("json")

	switch cmd {
	case "docs":
		fmt.Print(docs.Manual)
		return exitOK
	case "schema":
		fmt.Print(spec.Schema)
		return exitOK
	case "serve":
		if err := a.check("addr", "data", "retain", "public-url"); err != nil {
			return usageErr(err, cmd)
		}
		retain, err := a.int(1_000_000, "retain")
		if err != nil {
			return usageErr(err, cmd)
		}
		return runServe(a.str("127.0.0.1:8080", "addr"), a.str(defaultDataDir(), "data"), int64(retain), a.str("", "public-url"))
	}

	if cmd != "upload" && cmd != "ls" && len(a.pos) == 1 && !store.ValidName(a.pos[0]) {
		fmt.Fprintf(os.Stderr, "error: invalid name %q\nhint: use 1-128 characters from A-Z a-z 0-9 . _ -\n", a.pos[0])
		return exitUsage
	}
	c, err := newClient()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return exitUsage
	}
	switch cmd {
	case "push":
		if err := a.check("tee", "buffer"); err != nil {
			return usageErr(err, cmd)
		}
		if len(a.pos) > 1 {
			return usageErr(fmt.Errorf("push takes at most one stream name"), cmd)
		}
		stream := ""
		if len(a.pos) == 1 {
			stream = a.pos[0]
		}
		buf, err := a.int(10000, "buffer")
		if err != nil {
			return usageErr(err, cmd)
		}
		if asJSON && a.has("tee") {
			return usageErr(fmt.Errorf("--json and --tee both write to stdout; use one"), cmd)
		}
		return runPush(c, stream, a.has("tee"), buf, asJSON)
	case "apply":
		if err := a.check("f", "file", "dry-run"); err != nil {
			return usageErr(err, cmd)
		}
		file := a.str("", "f", "file")
		if len(a.pos) != 1 || file == "" {
			return usageErr(fmt.Errorf("usage: pipeshare apply <name> -f spec.json"), cmd)
		}
		return runApply(c, a.pos[0], file, a.has("dry-run"), asJSON)
	case "get":
		if err := a.check("n", "limit"); err != nil {
			return usageErr(err, cmd)
		}
		if len(a.pos) != 1 {
			return usageErr(fmt.Errorf("get takes exactly one name"), cmd)
		}
		n, err := a.int(5, "n", "limit")
		if err != nil {
			return usageErr(err, cmd)
		}
		return runGet(c, a.pos[0], n, asJSON)
	case "ls":
		if err := a.check(); err != nil {
			return usageErr(err, cmd)
		}
		return runLs(c, asJSON)
	case "upload":
		if err := a.check(); err != nil {
			return usageErr(err, cmd)
		}
		if len(a.pos) == 0 {
			return usageErr(fmt.Errorf("upload takes one or more files"), cmd)
		}
		return runUpload(c, a.pos, asJSON)
	case "rm":
		if err := a.check("stream", "dashboard"); err != nil {
			return usageErr(err, cmd)
		}
		if len(a.pos) != 1 {
			return usageErr(fmt.Errorf("rm takes exactly one name"), cmd)
		}
		return runRm(c, a.pos[0], a.has("stream"), a.has("dashboard"), asJSON)
	}
	return exitUsage
}

func printJSON(v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
}

func runApply(c *client, name, file string, dry, asJSON bool) int {
	var body []byte
	var err error
	if file == "-" {
		body, err = io.ReadAll(os.Stdin)
	} else {
		body, err = os.ReadFile(file)
	}
	if err != nil {
		return report(err)
	}
	path := "/api/dashboards/" + name
	if dry {
		path += "?dry_run=1"
	}
	var res struct {
		Name     string   `json:"name"`
		DryRun   bool     `json:"dry_run"`
		Warnings []string `json:"warnings"`
		URL      string   `json:"url"`
	}
	if err := c.do("PUT", path, body, map[string]string{"Content-Type": "application/json"}, &res); err != nil {
		return report(err)
	}
	res.URL = c.url(res.URL)
	if asJSON {
		printJSON(res)
		return exitOK
	}
	if dry {
		fmt.Printf("ok %s (dry run: valid, not saved)\n", name)
	} else {
		fmt.Printf("ok %s %s\n", name, res.URL)
	}
	for _, w := range res.Warnings {
		fmt.Println("warn:", w)
	}
	return exitOK
}

type streamResp struct {
	Stream struct {
		Name    string   `json:"name"`
		Rows    int64    `json:"rows"`
		LastSeq int64    `json:"last_seq"`
		LastTS  string   `json:"last_ts"`
		Fields  []string `json:"fields"`
	} `json:"stream"`
	Rows []json.RawMessage `json:"rows"`
	URL  string            `json:"url"`
}

type dashResp struct {
	Name      string          `json:"name"`
	Spec      json.RawMessage `json:"spec"`
	UpdatedAt string          `json:"updated_at"`
	URL       string          `json:"url"`
}

func runGet(c *client, name string, n int, asJSON bool) int {
	var s streamResp
	err := c.do("GET", fmt.Sprintf("/api/streams/%s?limit=%d", name, n), nil, nil, &s)
	if err == nil {
		s.URL = c.url(s.URL)
		if asJSON {
			printJSON(s)
			return exitOK
		}
		fmt.Printf("stream %s: %d rows, last %s %s\n", name, s.Stream.Rows, s.Stream.LastTS, s.URL)
		fmt.Printf("fields: %s (server adds _seq, _ts, _stream)\n", strings.Join(s.Stream.Fields, ", "))
		for _, r := range s.Rows {
			// _stream is the same on every row here; drop it to save tokens.
			fmt.Println(strings.Replace(string(r), fmt.Sprintf(`"_stream":%q,`, name), "", 1))
		}
		return exitOK
	}
	if !isNotFound(err) {
		return report(err)
	}
	var d dashResp
	if err := c.do("GET", "/api/dashboards/"+name, nil, nil, &d); err != nil {
		if isNotFound(err) {
			fmt.Fprintf(os.Stderr, "error: no stream or dashboard named %q\nhint: `pipeshare ls` lists them\n", name)
			return exitUsage
		}
		return report(err)
	}
	d.URL = c.url(d.URL)
	if asJSON {
		printJSON(d)
		return exitOK
	}
	fmt.Printf("dashboard %s %s\n", name, d.URL)
	var b bytes.Buffer
	if json.Indent(&b, d.Spec, "", "  ") != nil {
		b.Write(d.Spec)
	}
	fmt.Println(b.String())
	return exitOK
}

func runLs(c *client, asJSON bool) int {
	var streams []struct {
		Name   string   `json:"name"`
		Rows   int64    `json:"rows"`
		LastTS string   `json:"last_ts"`
		Fields []string `json:"fields"`
		URL    string   `json:"url"`
	}
	var dashes []struct {
		Name      string `json:"name"`
		UpdatedAt string `json:"updated_at"`
		URL       string `json:"url"`
	}
	if err := c.do("GET", "/api/streams", nil, nil, &streams); err != nil {
		return report(err)
	}
	if err := c.do("GET", "/api/dashboards", nil, nil, &dashes); err != nil {
		return report(err)
	}
	for i := range streams {
		streams[i].URL = c.url(streams[i].URL)
	}
	for i := range dashes {
		dashes[i].URL = c.url(dashes[i].URL)
	}
	if asJSON {
		printJSON(map[string]any{"streams": streams, "dashboards": dashes})
		return exitOK
	}
	fmt.Printf("streams (%d):\n", len(streams))
	for _, s := range streams {
		fields := strings.Join(s.Fields, ",")
		if len(fields) > 60 {
			fields = fields[:57] + "..."
		}
		fmt.Printf("  %s  %d rows  [%s]  %s\n", s.Name, s.Rows, fields, s.URL)
	}
	fmt.Printf("dashboards (%d):\n", len(dashes))
	for _, d := range dashes {
		fmt.Printf("  %s  %s\n", d.Name, d.URL)
	}
	return exitOK
}

func runRm(c *client, name string, onlyStream, onlyDash, asJSON bool) int {
	streamErr := c.do("GET", "/api/streams/"+name+"?limit=1", nil, nil, nil)
	dashErr := c.do("GET", "/api/dashboards/"+name, nil, nil, nil)
	for _, e := range []error{streamErr, dashErr} {
		if e != nil && !isNotFound(e) {
			return report(e)
		}
	}
	isStream, isDash := streamErr == nil, dashErr == nil
	if onlyStream {
		isDash = false
	}
	if onlyDash {
		isStream = false
	}
	switch {
	case isStream && isDash:
		fmt.Fprintf(os.Stderr, "error: %q is both a stream and a dashboard\nhint: add --stream or --dashboard\n", name)
		return exitUsage
	case !isStream && !isDash:
		fmt.Fprintf(os.Stderr, "error: no stream or dashboard named %q\n", name)
		return exitUsage
	}
	kind, path := "stream", "/api/streams/"+name
	if isDash {
		kind, path = "dashboard", "/api/dashboards/"+name
	}
	if err := c.do("DELETE", path, nil, nil, nil); err != nil {
		return report(err)
	}
	if asJSON {
		printJSON(map[string]string{"deleted": name, "kind": kind})
	} else {
		fmt.Printf("ok deleted %s %s\n", kind, name)
	}
	return exitOK
}
