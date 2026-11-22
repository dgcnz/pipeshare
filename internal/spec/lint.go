package spec

import (
	"encoding/json"
	"fmt"
)

// Lint checks a chart's Vega-Lite spec against a few of Draco's hard design
// rules (github.com/cmudig/draco2, draco/asp/hard.lp): charts that are
// misleading whatever the data. Only rules decidable from the spec alone are
// here; each warning names its Draco rule and the fix. at prefixes messages.
func Lint(at string, raw json.RawMessage) []string {
	var v map[string]any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	var warns []string
	lintView(at, v, nil, &warns)
	return warns
}

// lintView walks composed views; layers inherit their parent's encoding.
func lintView(at string, v map[string]any, inherited map[string]any, warns *[]string) {
	enc := merge(inherited, obj(v["encoding"]))
	if _, ok := v["mark"]; ok {
		lintUnit(at, v, enc, warns)
	}
	for _, key := range []string{"layer", "concat", "hconcat", "vconcat"} {
		children, _ := v[key].([]any)
		pass := enc
		if key != "layer" {
			pass = nil // concatenated views don't share encodings
		}
		for i, c := range children {
			if m := obj(c); m != nil {
				lintView(fmt.Sprintf("%s.%s[%d]", at, key, i), m, pass, warns)
			}
		}
	}
	if m := obj(v["spec"]); m != nil { // facet, repeat
		lintView(at+".spec", m, nil, warns)
	}
}

func lintUnit(at string, v map[string]any, enc map[string]any, warns *[]string) {
	mark, props := markOf(v["mark"])
	add := func(rule, msg string) {
		*warns = append(*warns, fmt.Sprintf("%s: %s (Draco rule %s)", at, msg, rule))
	}
	if mark == "line" || mark == "area" {
		if discrete(obj(enc["x"])) && discrete(obj(enc["y"])) {
			add("line_area_with_discrete", mark+" with categories on both x and y connects unrelated values; make one axis quantitative or temporal, or use mark \"rect\"/\"point\"")
		}
	}
	if mark != "bar" && mark != "area" {
		return
	}
	ch := lengthChannel(mark, props, enc)
	if ch == "" {
		return
	}
	def := obj(enc[ch])
	if _, ranged := enc[ch+"2"]; ranged {
		return // bars from x to x2 (e.g. timelines) don't measure from 0
	}
	scale := obj(def["scale"])
	if t, _ := scale["type"].(string); t == "log" || t == "symlog" {
		add("area_bar_with_log", fmt.Sprintf("%s on a log %s axis: bar length means nothing there; use mark \"point\" or \"line\" for a log scale", mark, ch))
	} else if excludesZero(scale) {
		add("bar_area_without_zero", fmt.Sprintf("%s length must start at 0, but the %s scale leaves 0 out, so bars exaggerate differences (and Vega-Lite draws them past the axis); drop scale.domain/zero, or use mark \"point\" or \"line\" to zoom in", mark, ch))
	}
	if agg, ok := def["aggregate"].(string); ok && !summative[agg] && stacked(ch, def, enc) {
		add("stack_without_summative_agg", fmt.Sprintf("stacked %ss add up %s values, and that total means nothing; set \"stack\": null on %s, or group with %sOffset", mark, agg, ch, other(ch)))
	}
}

var summative = map[string]bool{"count": true, "sum": true, "distinct": true, "valid": true, "missing": true}

// lengthChannel returns the channel a bar/area's length encodes ("" if
// unclear, e.g. both axes continuous and unbinned).
func lengthChannel(mark string, props map[string]any, enc map[string]any) string {
	x, y := obj(enc["x"]), obj(enc["y"])
	if o, _ := props["orient"].(string); o == "horizontal" {
		return measured("x", x)
	} else if o == "vertical" {
		return measured("y", y)
	}
	xq, yq := quantitative(x), quantitative(y)
	switch {
	case yq && !xq:
		return "y"
	case xq && !yq:
		if mark == "area" && temporal(y) {
			return "x"
		}
		if mark == "bar" {
			return "x"
		}
		return ""
	case xq && yq:
		if binned(x) && !binned(y) {
			return "y"
		}
		if binned(y) && !binned(x) {
			return "x"
		}
		if mark == "area" {
			return "y" // areas are vertical by default
		}
	}
	return ""
}

func measured(ch string, def map[string]any) string {
	if quantitative(def) && !binned(def) {
		return ch
	}
	return ""
}

func excludesZero(scale map[string]any) bool {
	if z, ok := scale["zero"].(bool); ok && !z {
		return true
	}
	if d, ok := scale["domain"].([]any); ok && len(d) == 2 {
		lo, ok1 := d[0].(float64)
		hi, ok2 := d[1].(float64)
		if ok1 && ok2 {
			return (lo > 0 && hi > 0) || (lo < 0 && hi < 0)
		}
	}
	if lo, ok := scale["domainMin"].(float64); ok && lo > 0 {
		return true
	}
	if hi, ok := scale["domainMax"].(float64); ok && hi < 0 {
		return true
	}
	return false
}

// stacked reports whether Vega-Lite stacks this bar/area: a discrete color
// or detail field splits it, unless stacking is off or the parts are grouped
// side by side with an offset channel.
func stacked(ch string, def, enc map[string]any) bool {
	if s, ok := def["stack"]; ok && (s == nil || s == false) {
		return false
	}
	if _, grouped := enc[other(ch)+"Offset"]; grouped {
		return false
	}
	for _, c := range []string{"color", "detail", "fill", "opacity"} {
		if d := obj(enc[c]); d != nil && d["field"] != nil && !quantitative(d) {
			return true
		}
	}
	return false
}

func other(ch string) string {
	if ch == "x" {
		return "y"
	}
	return "x"
}

func quantitative(def map[string]any) bool {
	t, _ := def["type"].(string)
	return t == "quantitative" || (t == "" && def["aggregate"] != nil)
}

func temporal(def map[string]any) bool { t, _ := def["type"].(string); return t == "temporal" }

func discrete(def map[string]any) bool {
	t, _ := def["type"].(string)
	return t == "nominal" || t == "ordinal"
}

func binned(def map[string]any) bool {
	b, ok := def["bin"]
	return ok && b != nil && b != false
}

func markOf(m any) (string, map[string]any) {
	switch t := m.(type) {
	case string:
		return t, nil
	case map[string]any:
		s, _ := t["type"].(string)
		return s, t
	}
	return "", nil
}

func obj(x any) map[string]any { m, _ := x.(map[string]any); return m }

func merge(parent, child map[string]any) map[string]any {
	if parent == nil {
		return child
	}
	out := map[string]any{}
	for k, v := range parent {
		out[k] = v
	}
	for k, v := range child {
		out[k] = v
	}
	return out
}
