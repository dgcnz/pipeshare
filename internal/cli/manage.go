package cli

import (
	"fmt"
	"os"
	"strings"
	"time"

	"pipeshare/internal/store"
)

type streamItem struct {
	Name   string   `json:"name"`
	Rows   int64    `json:"rows"`
	LastTS string   `json:"last_ts"`
	Fields []string `json:"fields"`
	UsedBy []string `json:"used_by"`
	URL    string   `json:"url"`
}

type dashItem struct {
	Name    string `json:"name"`
	Streams int    `json:"streams"`
	LastTS  string `json:"last_ts"`
	URL     string `json:"url"`
}

// inventory fetches streams and dashboards, newest activity first.
func inventory(c *client) ([]streamItem, []dashItem, error) {
	var ss []streamItem
	var ds []dashItem
	if err := c.do("GET", "/api/streams", nil, nil, &ss); err != nil {
		return nil, nil, err
	}
	if err := c.do("GET", "/api/dashboards", nil, nil, &ds); err != nil {
		return nil, nil, err
	}
	for i := range ss {
		ss[i].URL = c.url(ss[i].URL)
	}
	for i := range ds {
		ds[i].URL = c.url(ds[i].URL)
	}
	return ss, ds, nil
}

// ago renders a server timestamp as "5m ago".
func ago(ts string) string {
	t, err := time.Parse("2006-01-02T15:04:05.000000Z", ts)
	if err != nil {
		return "never"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

func runLs(c *client, asJSON bool) int {
	ss, ds, err := inventory(c)
	if err != nil {
		return report(err)
	}
	if asJSON {
		printJSON(map[string]any{"dashboards": ds, "streams": ss})
		return exitOK
	}
	fmt.Printf("dashboards (%d):\n", len(ds))
	for _, d := range ds {
		fmt.Printf("  %s  %d streams, updated %s  %s\n", d.Name, d.Streams, ago(d.LastTS), d.URL)
	}
	var used, orphans []streamItem
	for _, s := range ss {
		if len(s.UsedBy) > 0 {
			used = append(used, s)
		} else {
			orphans = append(orphans, s)
		}
	}
	line := func(s streamItem) {
		fields := strings.Join(s.Fields, ",")
		if len(fields) > 50 {
			fields = fields[:47] + "..."
		}
		fmt.Printf("  %s  %d rows, updated %s  [%s]\n", s.Name, s.Rows, ago(s.LastTS), fields)
	}
	fmt.Printf("streams (%d):\n", len(used))
	for _, s := range used {
		line(s)
	}
	fmt.Printf("orphaned streams, used by no dashboard (%d):\n", len(orphans))
	for _, s := range orphans {
		line(s)
	}
	return exitOK
}

type rmOpts struct{ onlyStream, onlyDash, orphans, dryRun bool }

// runRm deletes streams and dashboards matching names/globs, and with
// --orphans every stream no dashboard uses.
func runRm(c *client, args []string, o rmOpts, asJSON bool) int {
	for _, a := range args {
		if !store.ValidName(strings.NewReplacer("*", "x", "?", "x").Replace(a)) {
			fmt.Fprintf(os.Stderr, "error: invalid name or glob %q\nhint: names use A-Z a-z 0-9 . _ -; globs add * and ?\n", a)
			return exitUsage
		}
	}
	ss, ds, err := inventory(c)
	if err != nil {
		return report(err)
	}
	type target struct{ kind, name string }
	var targets []target
	seen := map[target]bool{}
	add := func(t target) {
		if !seen[t] {
			seen[t] = true
			targets = append(targets, t)
		}
	}
	for _, a := range args {
		var matched []target
		if !o.onlyDash {
			for _, s := range ss {
				if store.MatchAny([]string{a}, s.Name) {
					matched = append(matched, target{"stream", s.Name})
				}
			}
		}
		if !o.onlyStream {
			for _, d := range ds {
				if store.MatchAny([]string{a}, d.Name) {
					matched = append(matched, target{"dashboard", d.Name})
				}
			}
		}
		kinds := map[string]bool{}
		for _, m := range matched {
			kinds[m.kind] = true
		}
		if len(kinds) == 2 {
			fmt.Fprintf(os.Stderr, "error: %q matches both streams and dashboards\nhint: add --stream or --dashboard\n", a)
			return exitUsage
		}
		if len(matched) == 0 {
			fmt.Fprintf(os.Stderr, "error: %q matches nothing\nhint: `pipeshare ls` lists streams and dashboards\n", a)
			return exitUsage
		}
		for _, m := range matched {
			add(m)
		}
	}
	if o.orphans {
		// Orphans after this deletion: streams used only by dashboards being deleted.
		for _, s := range ss {
			orphan := true
			for _, d := range s.UsedBy {
				if !seen[target{"dashboard", d}] {
					orphan = false
				}
			}
			if orphan {
				add(target{"stream", s.Name})
			}
		}
	}
	var done []map[string]string
	for _, t := range targets {
		if !o.dryRun {
			path := "/api/streams/" + t.name
			if t.kind == "dashboard" {
				path = "/api/dashboards/" + t.name
			}
			if err := c.do("DELETE", path, nil, nil, nil); err != nil {
				return report(err)
			}
		}
		done = append(done, map[string]string{"kind": t.kind, "name": t.name})
		if !asJSON {
			verb := "deleted"
			if o.dryRun {
				verb = "would delete"
			}
			fmt.Printf("ok %s %s %s\n", verb, t.kind, t.name)
		}
	}
	if asJSON {
		printJSON(map[string]any{"dry_run": o.dryRun, "deleted": done})
	} else if len(targets) == 0 {
		fmt.Println("ok nothing to delete")
	}
	return exitOK
}
