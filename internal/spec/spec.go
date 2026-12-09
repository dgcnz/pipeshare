// Package spec defines and validates dashboard specs.
package spec

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Dashboard is the wrapper agents write. Charts are plain Vega-Lite.
type Dashboard struct {
	Title  string  `json:"title,omitempty"`
	Panels []Panel `json:"panels"`
	// Layout uses CSS grid-template-areas syntax: one string per row, one
	// panel id per equal-width cell; repeating an id makes that panel span cells.
	Layout []string `json:"layout,omitempty"`
}

type Panel struct {
	Type    string          `json:"type"`
	ID      string          `json:"id,omitempty"`
	Title   string          `json:"title,omitempty"`
	Streams []string        `json:"streams,omitempty"`
	Window  int             `json:"window,omitempty"`
	Vega    json.RawMessage `json:"vega,omitempty"`
	Text    string          `json:"text,omitempty"`
	Field   string          `json:"field,omitempty"`
	// Fields lists the fields a stat panel shows (latest value of each).
	Fields []string `json:"fields,omitempty"`
	// By groups a stat panel's rows by this field: one line per value.
	By string `json:"by,omitempty"`
	// Filter is a Vega expression over `datum`; only matching rows reach the panel.
	Filter string `json:"filter,omitempty"`
}

const (
	DefaultWindow = 10000
	MaxWindow     = 100000
)

// panelKeys lists the keys each panel type accepts.
var panelKeys = map[string][]string{
	"chart":    {"type", "id", "title", "streams", "window", "filter", "vega"},
	"logs":     {"type", "id", "title", "streams", "window", "filter"},
	"table":    {"type", "id", "title", "streams", "window", "filter"},
	"images":   {"type", "id", "title", "streams", "window", "filter", "field"},
	"stat":     {"type", "id", "title", "streams", "window", "filter", "fields", "by"},
	"markdown": {"type", "id", "title", "text"},
}

var panelTypes = []string{"chart", "logs", "table", "images", "stat", "markdown"}

var defaultWindow = map[string]int{"chart": DefaultWindow, "logs": 200, "table": 50, "images": 12, "stat": 1000}

var (
	dashboardKeys = []string{"title", "panels", "layout"}
	allPanelKeys  = []string{"type", "id", "title", "streams", "window", "filter", "vega", "text", "field", "fields", "by"}
)

// ServerFields are added to every row by the server.
var ServerFields = []string{"_stream", "_seq", "_ts"}

// Error is a validation error with a JSON path and an optional hint.
type Error struct {
	Path string `json:"path"`
	Msg  string `json:"msg"`
}

func (e Error) String() string {
	if e.Path == "" {
		return e.Msg
	}
	return e.Path + ": " + e.Msg
}

// Parse decodes and structurally validates a spec. It returns all errors found.
func Parse(raw []byte) (*Dashboard, []Error) {
	var errs []Error
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, []Error{{Msg: "spec is not a JSON object: " + err.Error()}}
	}
	errs = append(errs, unknownKeys("", top, dashboardKeys, "")...)

	var d Dashboard
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, append(errs, Error{Msg: "invalid spec: " + err.Error()})
	}
	if len(d.Panels) == 0 {
		errs = append(errs, Error{Path: "panels", Msg: "at least one panel is required"})
	}
	var rawPanels []map[string]json.RawMessage
	_ = json.Unmarshal(top["panels"], &rawPanels)

	for i := range d.Panels {
		p := &d.Panels[i]
		at := fmt.Sprintf("panels[%d]", i)
		known, typeOK := panelKeys[p.Type]
		if !typeOK {
			errs = append(errs, Error{Path: at + ".type", Msg: fmt.Sprintf("unknown panel type %q%s (valid: %s)",
				p.Type, didYouMean(p.Type, panelTypes), strings.Join(panelTypes, ", "))})
			known = allPanelKeys
		}
		if i < len(rawPanels) {
			errs = append(errs, unknownKeys(at, rawPanels[i], known, p.Type)...)
		}
		if !typeOK {
			continue
		}
		for j, s := range p.Streams {
			if !validID(s) {
				errs = append(errs, Error{Path: fmt.Sprintf("%s.streams[%d]", at, j), Msg: fmt.Sprintf("invalid stream id %q (list exact ids from `pipeshare stream create`; no globs)", s)})
			}
		}
		if p.Window < 0 || p.Window > MaxWindow {
			errs = append(errs, Error{Path: at + ".window", Msg: fmt.Sprintf("must be between 1 and %d", MaxWindow)})
		}
		if p.Window == 0 {
			p.Window = defaultWindow[p.Type]
		}
		needStreams := p.Type != "markdown"
		switch p.Type {
		case "chart":
			var v map[string]json.RawMessage
			if len(p.Vega) == 0 {
				errs = append(errs, Error{Path: at + ".vega", Msg: "Vega-Lite spec required for chart panels"})
			} else if err := json.Unmarshal(p.Vega, &v); err != nil {
				errs = append(errs, Error{Path: at + ".vega", Msg: "must be a JSON object (a Vega-Lite spec)"})
			} else if data, ok := v["data"]; ok {
				needStreams = false
				var dm map[string]json.RawMessage
				if len(p.Streams) > 0 {
					errs = append(errs, Error{Path: at + ".vega.data", Msg: `use either "streams" (rows are injected) or inline "data", not both; per-layer data is fine`})
				} else if json.Unmarshal(data, &dm) != nil || (dm["values"] == nil && dm["url"] == nil) {
					errs = append(errs, Error{Path: at + ".vega.data", Msg: `inline data must be {"values": [...]} or {"url": "..."}`})
				}
			}
		case "images":
			if p.Field == "" {
				p.Field = "image"
			}
		case "stat":
			if len(p.Fields) == 0 {
				errs = append(errs, Error{Path: at + ".fields", Msg: `list of fields to show required, e.g. ["converged", "loss"]`})
			}
		case "markdown":
			if strings.TrimSpace(p.Text) == "" {
				errs = append(errs, Error{Path: at + ".text", Msg: "markdown text required"})
			}
		}
		if needStreams && len(p.Streams) == 0 {
			msg := `list of stream ids required, e.g. ["k3f9a2bq"]`
			if p.Type == "chart" {
				msg += `; or give the chart inline data: "vega": {"data": {"values": [...]}, ...}`
			}
			errs = append(errs, Error{Path: at + ".streams", Msg: msg})
		}
	}
	errs = append(errs, checkLayout(&d)...)
	return &d, errs
}

var idRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

var streamIDRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

func validID(s string) bool { return streamIDRe.MatchString(s) && s != "." && s != ".." }

// checkLayout validates panel ids and the CSS grid-template-areas layout.
func checkLayout(d *Dashboard) []Error {
	var errs []Error
	ids := map[string]int{}
	for i, p := range d.Panels {
		if p.ID == "" {
			if len(d.Layout) > 0 {
				errs = append(errs, Error{Path: fmt.Sprintf("panels[%d].id", i), Msg: "required when the dashboard has a layout"})
			}
			continue
		}
		if !idRe.MatchString(p.ID) {
			errs = append(errs, Error{Path: fmt.Sprintf("panels[%d].id", i), Msg: fmt.Sprintf("invalid id %q (letters, digits, _ and -; not starting with a digit)", p.ID)})
		} else if j, dup := ids[p.ID]; dup {
			errs = append(errs, Error{Path: fmt.Sprintf("panels[%d].id", i), Msg: fmt.Sprintf("duplicate id %q (also panels[%d])", p.ID, j)})
		}
		ids[p.ID] = i
	}
	if len(d.Layout) == 0 {
		return errs
	}
	known := sortedKeys(ids)
	type box struct{ r0, r1, c0, c1, cells int }
	boxes := map[string]*box{}
	cols := -1
	for r, row := range d.Layout {
		cells := strings.Fields(row)
		at := fmt.Sprintf("layout[%d]", r)
		if cols == -1 {
			cols = len(cells)
		} else if len(cells) != cols {
			errs = append(errs, Error{Path: at, Msg: fmt.Sprintf("has %d cells but layout[0] has %d; every row needs the same number (use . for an empty cell)", len(cells), cols)})
			continue
		}
		for c, name := range cells {
			if name == "." {
				continue
			}
			if _, ok := ids[name]; !ok {
				errs = append(errs, Error{Path: at, Msg: fmt.Sprintf("unknown panel id %q%s", name, didYouMean(name, known))})
				continue
			}
			b := boxes[name]
			if b == nil {
				b = &box{r, r, c, c, 0}
				boxes[name] = b
			}
			b.r0, b.r1, b.c0, b.c1 = min(b.r0, r), max(b.r1, r), min(b.c0, c), max(b.c1, c)
			b.cells++
		}
	}
	if cols == 0 {
		errs = append(errs, Error{Path: "layout", Msg: "rows must not be empty"})
	}
	for _, name := range sortedKeys(boxes) {
		b := boxes[name]
		if b.cells != (b.r1-b.r0+1)*(b.c1-b.c0+1) {
			errs = append(errs, Error{Path: "layout", Msg: fmt.Sprintf("%q must cover a rectangle of cells (repeated cells of one id merge into one panel)", name)})
		}
	}
	for _, id := range known {
		if boxes[id] == nil {
			errs = append(errs, Error{Path: "layout", Msg: fmt.Sprintf("panel %q is not placed in the layout", id)})
		}
	}
	return errs
}

// Warnings reports misleading chart designs (Lint), streams that do not
// exist (yet) and fields referenced by panels that are not in the data.
// fieldsFor maps ids -> existing stream -> fields. Panels identical to one in
// prev (the version being replaced; nil when creating) are skipped: warnings
// repeated on every edit teach agents to ignore them.
func Warnings(d, prev *Dashboard, fieldsFor func(ids []string) (map[string][]string, error)) ([]string, error) {
	seen := map[string]bool{}
	if prev != nil {
		for _, p := range prev.Panels {
			seen[panelKey(p)] = true
		}
	}
	var warns []string
	for i, p := range d.Panels {
		if seen[panelKey(p)] {
			continue
		}
		at := fmt.Sprintf("panels[%d]", i)
		if p.Type == "chart" {
			warns = append(warns, Lint(at+".vega", p.Vega)...)
		}
		if len(p.Streams) == 0 {
			continue
		}
		matched, err := fieldsFor(p.Streams)
		if err != nil {
			return nil, err
		}
		var absent []string
		for _, id := range p.Streams {
			if _, ok := matched[id]; !ok {
				absent = append(absent, id)
			}
		}
		if len(absent) > 0 {
			warns = append(warns, fmt.Sprintf("%s: no stream %s (panel shows nothing from it)", at, list(absent)))
		}
		if len(matched) == 0 {
			continue
		}
		var used []string
		derived := map[string]bool{}
		switch p.Type {
		case "chart":
			used, derived = vegaFields(p.Vega)
		case "images":
			used = []string{p.Field}
		case "stat":
			used = p.Fields
			if p.By != "" {
				used = append([]string{p.By}, used...)
			}
		default:
			continue
		}
		names := sortedKeys(matched)
		for _, f := range used {
			if derived[f] || contains(ServerFields, f) {
				continue
			}
			var missing []string
			all := map[string]bool{}
			for _, s := range names {
				if !contains(matched[s], f) {
					missing = append(missing, s)
				}
				for _, x := range matched[s] {
					all[x] = true
				}
			}
			if len(missing) == 0 {
				continue
			}
			cands := append(sortedKeys(all), ServerFields...)
			if len(missing) == len(names) {
				warns = append(warns, fmt.Sprintf("%s: field %q not found in %s%s", at, f, list(missing), didYouMean(f, cands)))
			} else {
				warns = append(warns, fmt.Sprintf("%s: field %q missing in %s (%d of %d streams have it)",
					at, f, list(missing), len(names)-len(missing), len(names)))
			}
		}
	}
	return warns, nil
}

// vegaFields walks a Vega-Lite spec and returns referenced fields and names
// created by transforms ("as").
func vegaFields(raw json.RawMessage) (used []string, derived map[string]bool) {
	derived = map[string]bool{}
	seen := map[string]bool{}
	var v any
	_ = json.Unmarshal(raw, &v)
	var walk func(x any, inEncoding bool)
	walk = func(x any, inEncoding bool) {
		switch t := x.(type) {
		case map[string]any:
			for k, val := range t {
				switch {
				case k == "as":
					switch a := val.(type) {
					case string:
						derived[a] = true
					case []any:
						for _, s := range a {
							if str, ok := s.(string); ok {
								derived[str] = true
							}
						}
					}
				case k == "values":
					if rows, ok := val.([]any); ok {
						for _, r := range rows {
							if m, ok := r.(map[string]any); ok {
								for f := range m {
									derived[f] = true
								}
							}
						}
					}
				case k == "field" && inEncoding:
					if s, ok := val.(string); ok && !seen[s] {
						seen[s] = true
						used = append(used, s)
					}
				}
				walk(val, inEncoding || k == "encoding")
			}
		case []any:
			for _, e := range t {
				walk(e, inEncoding)
			}
		}
	}
	walk(v, false)
	sort.Strings(used)
	return used, derived
}

func unknownKeys(at string, obj map[string]json.RawMessage, known []string, typ string) []Error {
	var errs []Error
	for _, k := range sortedKeys(obj) {
		if !contains(known, k) {
			p := k
			if at != "" {
				p = at + "." + k
			}
			valid := "valid"
			if typ != "" {
				valid = fmt.Sprintf("valid for %s panels", typ)
			}
			errs = append(errs, Error{Path: p, Msg: fmt.Sprintf("unknown key%s (%s: %s)", didYouMean(k, known), valid, strings.Join(known, ", "))})
		}
	}
	return errs
}

func didYouMean(s string, cands []string) string {
	best, bestD := "", 1<<30
	for _, c := range cands {
		if d := levenshtein(strings.ToLower(s), strings.ToLower(c)); d < bestD {
			best, bestD = c, d
		}
	}
	if best != "" && bestD <= max(2, len(s)/3) {
		return fmt.Sprintf("; did you mean %q?", best)
	}
	return ""
}

func levenshtein(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

func list(xs []string) string {
	if len(xs) > 4 {
		return strings.Join(xs[:4], ", ") + fmt.Sprintf(" and %d more", len(xs)-4)
	}
	return strings.Join(xs, ", ")
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// panelKey identifies a panel's content (json.Marshal compacts the Vega spec).
func panelKey(p Panel) string {
	b, _ := json.Marshal(p)
	return string(b)
}
