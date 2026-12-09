package cli

import (
	"fmt"
	"strings"
	"time"
)

type streamItem struct {
	ID        string   `json:"id"`
	Rows      int64    `json:"rows"`
	LastTS    string   `json:"last_ts"`
	CreatedAt string   `json:"created_at"`
	Live      bool     `json:"live"` // a running push feeds it
	Push      string   `json:"push"` // never, running, ended or lost
	LastSeen  string   `json:"last_seen"`
	Fields    []string `json:"fields"`
	UsedBy    []string `json:"used_by"`
	URL       string   `json:"url"`
}

// orphan reports whether nothing needs the stream: no dashboard shows it and
// no running push feeds it.
func (s streamItem) orphan() bool { return len(s.UsedBy) == 0 && !s.Live }

type dashItem struct {
	Name    string `json:"name"`
	Version int64  `json:"version"`
	Streams int    `json:"streams"`
	Running int    `json:"running"` // streams fed by a running push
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
// pushText describes what feeds a stream, as the server reports it.
func pushText(state, lastSeen string) string {
	switch state {
	case "running":
		return "push running"
	case "ended":
		return "push ended (its input ended)"
	case "lost":
		return "push lost (silent since " + ago(lastSeen) + " without ending: killed, crashed or failing)"
	}
	return "no push yet"
}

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
		fmt.Printf("  %s  %d streams (%d pushing), updated %s  %s\n", d.Name, d.Streams, d.Running, ago(d.LastTS), d.URL)
	}
	var used, orphans []streamItem
	for _, s := range ss {
		if s.orphan() {
			orphans = append(orphans, s)
		} else {
			used = append(used, s)
		}
	}
	line := func(s streamItem) {
		fields := strings.Join(s.Fields, ",")
		if len(fields) > 50 {
			fields = fields[:47] + "..."
		}
		state := ", " + pushText(s.Push, s.LastSeen)
		where := ""
		if len(s.UsedBy) > 0 {
			where = " in " + strings.Join(s.UsedBy, ",")
		}
		fmt.Printf("  %s  %d rows, last row %s%s%s  [%s]\n", s.ID, s.Rows, ago(s.LastTS), state, where, fields)
	}
	fmt.Printf("streams (%d):\n", len(used))
	for _, s := range used {
		line(s)
	}
	fmt.Printf("orphaned streams: no dashboard, no running push (%d):\n", len(orphans))
	for _, s := range orphans {
		line(s)
	}
	return exitOK
}

// runStreamRm deletes the given streams, or with --orphans every orphan.
func runStreamRm(c *client, ids []string, orphans, dryRun, asJSON bool) int {
	var targets []string
	if orphans {
		ss, _, err := inventory(c)
		if err != nil {
			return report(err)
		}
		for _, s := range ss {
			if s.orphan() {
				targets = append(targets, s.ID)
			}
		}
	} else {
		targets = ids
	}
	return deleteAll(c, "stream", "/api/streams/", targets, dryRun, asJSON)
}

func runDashRm(c *client, names []string, asJSON bool) int {
	return deleteAll(c, "dashboard", "/api/dashboards/", names, false, asJSON)
}

func deleteAll(c *client, kind, prefix string, names []string, dryRun, asJSON bool) int {
	done := []string{}
	for _, n := range names {
		if !dryRun {
			if err := c.do("DELETE", prefix+n, nil, nil, nil); err != nil {
				if !asJSON && len(done) > 0 {
					fmt.Printf("deleted %d %ss before the error\n", len(done), kind)
				}
				return report(err)
			}
		}
		done = append(done, n)
		if !asJSON {
			verb := "deleted"
			if dryRun {
				verb = "would delete"
			}
			fmt.Printf("ok %s %s %s\n", verb, kind, n)
		}
	}
	if asJSON {
		printJSON(map[string]any{"dry_run": dryRun, "deleted": done})
	} else if len(names) == 0 {
		fmt.Println("ok nothing to delete")
	}
	return exitOK
}
