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

// cmdHelp is the help of each command, keyed by "noun verb" (or "verb").
var cmdHelp = map[string]string{
	"stream create":  "id=$(pipeshare stream create)\n  Create an empty stream and print its id. Dashboards show streams by id.",
	"stream push":    "cmd | pipeshare stream push <id> [--tee] [--buffer N]\n  Send stdin (one JSON object per line) to a new stream. A stream is filled by\n  exactly one push; to restart a feed, push to a new stream and run\n  `pipeshare stream replace <old> <new>`.\n  --tee copies stdin to stdout. --buffer is the max lines held while the server\n  is unreachable (default 10000; oldest dropped). Lines > 1 MiB and fields\n  starting with _ are rejected. Summary goes to stderr (--json: stdout).\n  Example: tail -n+1 -F train.log | python parse.py | pipeshare stream push $id",
	"stream get":     "pipeshare stream get <id> [-n N]\n  Row count, fields and the last N rows as JSONL (default 5).",
	"stream replace": "pipeshare stream replace <old> <new>\n  Show stream <new> instead of <old> in every dashboard (e.g. after restarting a\n  feed). <old> is then an orphan: delete it with `pipeshare stream rm`.",
	"stream rm":      "pipeshare stream rm <id>... | --orphans [--dry-run]\n  Delete streams. --orphans deletes every stream that no dashboard shows and no\n  running push feeds (see `pipeshare ls`). --dry-run lists what would be deleted.",
	"dash get":       "pipeshare dash get <name> > d.json\n  Print a dashboard's spec, with \"_version\" (needed to apply changes).",
	"dash apply":     "pipeshare dash apply <name> -f spec.json [--dry-run]\n  Create a dashboard, or replace it with an edited copy of `pipeshare dash get`\n  (-f - reads stdin). Replacing fails if someone changed it since your get:\n  get it again and redo your edit. Errors reject the spec; warnings (streams or\n  fields without data yet) don't. Spec examples: `pipeshare docs`.",
	"dash rm":        "pipeshare dash rm <name>...\n  Delete dashboards. Their streams become orphans: `pipeshare stream rm --orphans`.",
	"ls":             "pipeshare ls\n  List dashboards, the streams they show, and orphaned streams.",
	"upload":         "pipeshare upload <file>...\n  Upload images, videos or CSV/JSON files. Prints one URL path per file\n  (e.g. /a/3f2c....png) to put in a row field or a Vega-Lite data url.\n  Example:\n    img=$(pipeshare upload s.png)\n    jq -nc --arg img \"$img\" '{step: 500, image: $img}' | pipeshare stream push $id",
	"serve":          "pipeshare serve [--addr 127.0.0.1:8080] [--data DIR] [--retain N] [--public-url URL]\n  Run the server (data default: ~/.local/share/pipeshare). --retain caps rows\n  kept per stream (default 1000000; oldest dropped). Writes ~/.config/pipeshare/\n  server.json so the CLI finds the server and token; elsewhere set PIPESHARE_URL\n  and PIPESHARE_TOKEN. Use --addr 0.0.0.0:8080 to accept other machines, or keep localhost behind\n  a proxy/tunnel and pass --public-url https://host so printed URLs are right.",
	"docs":           "pipeshare docs\n  Print the full manual (also served at /llms.txt).",
	"schema":         "pipeshare schema\n  Print the JSON Schema of dashboard specs.",
}

// nouns lists the commands that take a subcommand.
var nouns = map[string][]string{
	"stream": {"create", "push", "get", "replace", "rm"},
	"dash":   {"get", "apply", "rm"},
}

func nounHelp(noun string) string {
	var b strings.Builder
	for _, v := range nouns[noun] {
		b.WriteString(cmdHelp[noun+" "+v] + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// Run executes the CLI and returns the process exit code.
func Run(argv []string) int {
	if len(argv) == 0 || argv[0] == "-h" || argv[0] == "--help" || argv[0] == "help" {
		fmt.Print(docs.Help)
		return exitOK
	}
	cmd, rest := argv[0], argv[1:]
	if verbs, ok := nouns[cmd]; ok {
		if len(rest) == 0 || rest[0] == "-h" || rest[0] == "--help" {
			fmt.Println(nounHelp(cmd))
			return exitOK
		}
		if !contains(verbs, rest[0]) {
			fmt.Fprintf(os.Stderr, "error: unknown command \"%s %s\"\nhint: one of: %s\n", cmd, rest[0], strings.Join(verbs, ", "))
			return exitUsage
		}
		cmd, rest = cmd+" "+rest[0], rest[1:]
	} else if _, ok := cmdHelp[cmd]; !ok {
		hint := "run `pipeshare --help`"
		switch cmd {
		case "push", "get", "apply", "rm", "replace", "create":
			hint = fmt.Sprintf("commands are grouped: `pipeshare stream %s` or `pipeshare dash %s`", cmd, cmd)
		}
		fmt.Fprintf(os.Stderr, "error: unknown command %q\nhint: %s\n", cmd, hint)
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

	if cmd != "upload" {
		for _, n := range a.pos {
			if !store.ValidName(n) {
				fmt.Fprintf(os.Stderr, "error: invalid name %q\nhint: stream ids and dashboard names use 1-128 characters from A-Z a-z 0-9 . _ -\n", n)
				return exitUsage
			}
		}
	}
	nargs := func(n int, what string) error {
		if len(a.pos) != n {
			return fmt.Errorf("expected %s", what)
		}
		return nil
	}
	c, err := newClient()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return exitUsage
	}
	switch cmd {
	case "stream create":
		if err := firstErr(a.check(), nargs(0, "no arguments")); err != nil {
			return usageErr(err, cmd)
		}
		return runCreate(c, asJSON)
	case "stream push":
		if err := firstErr(a.check("tee", "buffer"), nargs(1, "one stream id (from `pipeshare stream create`)")); err != nil {
			return usageErr(err, cmd)
		}
		buf, err := a.int(10000, "buffer")
		if err != nil {
			return usageErr(err, cmd)
		}
		if asJSON && a.has("tee") {
			return usageErr(fmt.Errorf("--json and --tee both write to stdout; use one"), cmd)
		}
		return runPush(c, a.pos[0], a.has("tee"), buf, asJSON)
	case "stream get":
		if err := firstErr(a.check("n", "limit"), nargs(1, "one stream id")); err != nil {
			return usageErr(err, cmd)
		}
		n, err := a.int(5, "n", "limit")
		if err != nil {
			return usageErr(err, cmd)
		}
		return runStreamGet(c, a.pos[0], n, asJSON)
	case "stream replace":
		if err := firstErr(a.check(), nargs(2, "<old> <new>")); err != nil {
			return usageErr(err, cmd)
		}
		return runReplace(c, a.pos[0], a.pos[1], asJSON)
	case "stream rm":
		if err := a.check("orphans", "dry-run"); err != nil {
			return usageErr(err, cmd)
		}
		if (len(a.pos) == 0) == !a.has("orphans") {
			return usageErr(fmt.Errorf("give stream ids or --orphans"), cmd)
		}
		return runStreamRm(c, a.pos, a.has("orphans"), a.has("dry-run"), asJSON)
	case "dash get":
		if err := firstErr(a.check(), nargs(1, "one dashboard name")); err != nil {
			return usageErr(err, cmd)
		}
		return runDashGet(c, a.pos[0], asJSON)
	case "dash apply":
		if err := a.check("f", "file", "dry-run"); err != nil {
			return usageErr(err, cmd)
		}
		file := a.str("", "f", "file")
		if len(a.pos) != 1 || file == "" {
			return usageErr(fmt.Errorf("usage: pipeshare dash apply <name> -f spec.json"), cmd)
		}
		return runApply(c, a.pos[0], file, a.has("dry-run"), asJSON)
	case "dash rm":
		if err := a.check(); err != nil {
			return usageErr(err, cmd)
		}
		if len(a.pos) == 0 {
			return usageErr(fmt.Errorf("give one or more dashboard names"), cmd)
		}
		return runDashRm(c, a.pos, asJSON)
	case "ls":
		if err := firstErr(a.check(), nargs(0, "no arguments")); err != nil {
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
	}
	return exitUsage
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func printJSON(v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
}

func runCreate(c *client, asJSON bool) int {
	var res struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	if err := c.do("POST", "/api/streams", nil, nil, &res); err != nil {
		return report(err)
	}
	if asJSON {
		res.URL = c.url(res.URL)
		printJSON(res)
	} else {
		fmt.Println(res.ID)
	}
	return exitOK
}

func runReplace(c *client, old, repl string, asJSON bool) int {
	var res struct {
		Old        string   `json:"old"`
		New        string   `json:"new"`
		Dashboards []string `json:"dashboards"`
	}
	if err := c.do("POST", fmt.Sprintf("/api/streams/%s/replace?with=%s", old, repl), nil, nil, &res); err != nil {
		return report(err)
	}
	if asJSON {
		printJSON(res)
	} else {
		fmt.Printf("ok %s -> %s in %s\n", old, repl, strings.Join(res.Dashboards, ", "))
	}
	return exitOK
}

// splitVersion removes the top-level "_version" that `dash get` adds.
func splitVersion(body []byte) ([]byte, int64, error) {
	var top map[string]json.RawMessage
	if json.Unmarshal(body, &top) != nil || top["_version"] == nil {
		return body, 0, nil // not an object or no version: the server reports errors
	}
	var v int64
	if err := json.Unmarshal(top["_version"], &v); err != nil || v <= 0 {
		return nil, 0, fmt.Errorf(`"_version" must be the positive integer from pipeshare dash get`)
	}
	out, changed, err := spec.RemoveKey(body, "_version")
	if err != nil || !changed {
		return nil, 0, fmt.Errorf("cannot read spec: %v", err)
	}
	return out, v, nil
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
	body, version, err := splitVersion(body)
	if err != nil {
		return report(err)
	}
	path := "/api/dashboards/" + name
	if dry {
		path += "?dry_run=1"
	}
	hdr := map[string]string{"Content-Type": "application/json"}
	if version > 0 {
		hdr["If-Match"] = fmt.Sprintf(`"%d"`, version)
	}
	var res struct {
		Name     string   `json:"name"`
		Version  int64    `json:"version"`
		DryRun   bool     `json:"dry_run"`
		Warnings []string `json:"warnings"`
		URL      string   `json:"url"`
	}
	if err := c.do("PUT", path, body, hdr, &res); err != nil {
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
		fmt.Printf("ok %s version %d %s\n", name, res.Version, res.URL)
	}
	for _, w := range res.Warnings {
		fmt.Println("warn:", w)
	}
	return exitOK
}

type streamResp struct {
	Stream struct {
		ID       string   `json:"id"`
		Rows     int64    `json:"rows"`
		LastSeq  int64    `json:"last_seq"`
		LastTS   string   `json:"last_ts"`
		LastSeen string   `json:"last_seen"`
		Push     string   `json:"push"`
		Fields   []string `json:"fields"`
	} `json:"stream"`
	Rows []json.RawMessage `json:"rows"`
	URL  string            `json:"url"`
}

func runStreamGet(c *client, id string, n int, asJSON bool) int {
	var s streamResp
	if err := c.do("GET", fmt.Sprintf("/api/streams/%s?limit=%d", id, n), nil, nil, &s); err != nil {
		return report(err)
	}
	s.URL = c.url(s.URL)
	if asJSON {
		printJSON(s)
		return exitOK
	}
	fmt.Printf("stream %s: %d rows, last row %s, %s %s\n", id, s.Stream.Rows, ago(s.Stream.LastTS), pushText(s.Stream.Push, s.Stream.LastSeen), s.URL)
	fmt.Printf("fields: %s (server adds _seq, _ts, _stream)\n", strings.Join(s.Stream.Fields, ", "))
	for _, r := range s.Rows {
		// _stream is the same on every row here; drop it to save tokens.
		fmt.Println(strings.Replace(string(r), fmt.Sprintf(`"_stream":%q,`, id), "", 1))
	}
	return exitOK
}

func runDashGet(c *client, name string, asJSON bool) int {
	var d struct {
		Name      string          `json:"name"`
		Spec      json.RawMessage `json:"spec"`
		Version   int64           `json:"version"`
		UpdatedAt string          `json:"updated_at"`
		URL       string          `json:"url"`
	}
	if err := c.do("GET", "/api/dashboards/"+name, nil, nil, &d); err != nil {
		return report(err)
	}
	d.URL = c.url(d.URL)
	if asJSON {
		printJSON(d)
		return exitOK
	}
	// stdout is the spec alone (with its version), ready to edit and apply.
	// Stored specs always have panels, so the object is never empty.
	out := append([]byte(fmt.Sprintf(`{"_version":%d,`, d.Version)), bytes.TrimPrefix(bytes.TrimSpace(d.Spec), []byte("{"))...)
	var b bytes.Buffer
	if json.Indent(&b, out, "", "  ") != nil {
		b.Reset()
		b.Write(out)
	}
	fmt.Println(b.String())
	fmt.Fprintf(os.Stderr, "dashboard %s version %d %s\n", name, d.Version, d.URL)
	return exitOK
}
