package spec

import (
	"encoding/json"
	"strings"
	"testing"
)

// fields fakes the store: m maps existing stream ids to their fields.
func fields(m map[string][]string) func([]string) (map[string][]string, error) {
	return func(ids []string) (map[string][]string, error) {
		out := map[string][]string{}
		for _, id := range ids {
			if f, ok := m[id]; ok {
				out[id] = f
			}
		}
		return out, nil
	}
}

func TestParseErrors(t *testing.T) {
	_, errs := Parse([]byte(`{"panels":[{"type":"chart","streams":["a"],"vega":{"data":{"values":[]},"mark":"line"}},{"type":"lgos"},{"type":"table","streams":[]}],"titel":"x"}`))
	all := ""
	for _, e := range errs {
		all += e.String() + "\n"
	}
	for _, want := range []string{`titel: unknown key; did you mean "title"?`, `panels[0].vega.data`, `did you mean "logs"?`, `panels[2].streams`} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in:\n%s", want, all)
		}
	}
}

func TestValidSpec(t *testing.T) {
	d, errs := Parse([]byte(`{"panels":[{"type":"logs","streams":["k3f9a2bq"]}]}`))
	if len(errs) != 0 || d.Panels[0].Window != 200 {
		t.Fatalf("errs=%v window=%d", errs, d.Panels[0].Window)
	}
	if _, errs := Parse([]byte(`{"panels":[{"type":"logs","streams":["exp-*"]}]}`)); len(errs) != 1 || !strings.Contains(errs[0].Msg, "no globs") {
		t.Fatalf("glob must be rejected: %v", errs)
	}
}

func TestWarnings(t *testing.T) {
	d, _ := Parse([]byte(`{"panels":[{"type":"chart","streams":["exp-1","exp-2"],"vega":{
		"transform":[{"calculate":"datum.loss*2","as":"double"}],
		"mark":"line","encoding":{"x":{"field":"step"},"y":{"field":"los"},"color":{"field":"_stream"},"size":{"field":"double"},"opacity":{"field":"acc"}}}}]}`))
	warns, _ := Warnings(d, nil, fields(map[string][]string{"exp-1": {"step", "loss", "acc"}, "exp-2": {"step", "loss"}}))
	got := strings.Join(warns, "\n")
	if !strings.Contains(got, `"los" not found in exp-1, exp-2; did you mean "loss"?`) {
		t.Errorf("missing typo warning:\n%s", got)
	}
	if !strings.Contains(got, `"acc" missing in exp-2 (1 of 2`) {
		t.Errorf("missing partial warning:\n%s", got)
	}
	if strings.Contains(got, "double") || strings.Contains(got, "_stream") || strings.Contains(got, `"step"`) {
		t.Errorf("unexpected warning:\n%s", got)
	}
}

func TestWarnNoStreams(t *testing.T) {
	d, _ := Parse([]byte(`{"panels":[{"type":"logs","streams":["here","future"]}]}`))
	warns, _ := Warnings(d, nil, fields(map[string][]string{"here": {"x"}}))
	if len(warns) != 1 || !strings.Contains(warns[0], "no stream future") {
		t.Fatalf("warns=%v", warns)
	}
}

func TestNewPanelTypes(t *testing.T) {
	_, errs := Parse([]byte(`{"panels":[
		{"type":"markdown","text":"# Notes"},
		{"type":"chart","vega":{"data":{"values":[{"a":1}]},"mark":"bar","encoding":{"x":{"field":"a"}}}},
		{"type":"images","streams":["samples"]},
		{"type":"stat","streams":["exp"],"fields":["converged","loss"],"by":"run"}]}`))
	if len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	_, errs = Parse([]byte(`{"panels":[
		{"type":"markdown","text":"","streams":["a"]},
		{"type":"chart","vega":{"mark":"bar"}},
		{"type":"chart","streams":["a"],"vega":{"data":{"values":[]}}},
		{"type":"logs","streams":["a"],"field":"x"},
		{"type":"stat","streams":["a"]}]}`))
	all := ""
	for _, e := range errs {
		all += e.String() + "\n"
	}
	for _, want := range []string{"panels[0].streams: unknown key", "panels[0].text: markdown text required",
		`panels[1].streams: list of stream ids`, `inline data: "vega"`, `panels[2].vega.data: use either`, "panels[3].field: unknown key", "panels[4].fields: list of fields"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in:\n%s", want, all)
		}
	}
}

func TestInlineLayerAndImageWarnings(t *testing.T) {
	d, _ := Parse([]byte(`{"panels":[
		{"type":"chart","streams":["exp-1"],"vega":{"layer":[
			{"mark":"line","encoding":{"y":{"field":"loss"}}},
			{"data":{"values":[{"baseline":0.5}]},"mark":"rule","encoding":{"y":{"field":"baseline"}}}]}},
		{"type":"images","streams":["exp-1"],"field":"img"}]}`))
	warns, _ := Warnings(d, nil, fields(map[string][]string{"exp-1": {"loss", "image"}}))
	got := strings.Join(warns, "\n")
	if strings.Contains(got, "baseline") {
		t.Errorf("inline field should not warn:\n%s", got)
	}
	if !strings.Contains(got, `"img" not found in exp-1; did you mean "image"?`) {
		t.Errorf("missing images field warning:\n%s", got)
	}
}

func TestLayout(t *testing.T) {
	ok := `{"layout":["notes loss loss","logs logs ."],"panels":[
		{"type":"markdown","id":"notes","text":"x"},
		{"type":"logs","id":"logs","streams":["a"]},
		{"type":"chart","id":"loss","streams":["a"],"vega":{"mark":"line"}}]}`
	if _, errs := Parse([]byte(ok)); len(errs) != 0 {
		t.Fatalf("unexpected errors: %v", errs)
	}
	bad := `{"layout":["a b a","a b","c c c"],"panels":[
		{"type":"markdown","id":"a","text":"x"},
		{"type":"markdown","id":"b","text":"x"},
		{"type":"markdown","text":"x"},
		{"type":"markdown","id":"b","text":"x"},
		{"type":"markdown","id":"z","text":"x"}]}`
	_, errs := Parse([]byte(bad))
	all := ""
	for _, e := range errs {
		all += e.String() + "\n"
	}
	for _, want := range []string{
		"layout[1]: has 2 cells but layout[0] has 3",
		`layout[2]: unknown panel id "c"`,
		`"a" must cover a rectangle`,
		"panels[2].id: required when the dashboard has a layout",
		`panels[3].id: duplicate id "b"`,
		`panel "z" is not placed in the layout`,
	} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in:\n%s", want, all)
		}
	}
}

func TestReplaceStream(t *testing.T) {
	in := []byte(`{"title":"t","panels":[{"type":"logs","streams":["a","b"]},{"type":"stat","streams":["c"],"fields":["x"]},{"type":"chart","streams":["b","a"],"vega":{"mark":"line"}}]}`)
	out, changed, err := ReplaceStream(in, "a", "b")
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	var d struct {
		Title  string
		Panels []struct{ Streams []string }
	}
	json.Unmarshal(out, &d)
	if d.Title != "t" || strings.Join(d.Panels[0].Streams, ",") != "b" || d.Panels[1].Streams[0] != "c" || strings.Join(d.Panels[2].Streams, ",") != "b" {
		t.Fatalf("got %s", out)
	}
	if strings.Index(string(out), `"title"`) > strings.Index(string(out), `"panels"`) {
		t.Fatalf("key order changed: %s", out)
	}
	if _, changed, _ := ReplaceStream(in, "zz", "b"); changed {
		t.Fatal("no panel lists zz")
	}
}

func TestWarningsSkipUnchangedPanels(t *testing.T) {
	chart := `{"type":"chart","streams":["a"],"vega":{"mark":"line","encoding":{"x":{"field":"epoch","type":"quantitative"}}}}`
	prev, _ := Parse([]byte(`{"panels":[` + chart + `,{"type":"markdown","text":"old"}]}`))
	// same chart, reformatted and moved; only the markdown changed
	d, errs := Parse([]byte(`{"panels":[{"type":"markdown","text":"new"},
		{"type": "chart", "streams": ["a"], "vega": {"mark": "line", "encoding": {"x": {"field": "epoch", "type": "quantitative"}}}}]}`))
	if len(errs) > 0 {
		t.Fatal(errs)
	}
	have := fields(map[string][]string{"a": {"step"}})
	if w, _ := Warnings(d, prev, have); len(w) != 0 {
		t.Fatalf("unchanged chart re-warned: %v", w)
	}
	if w, _ := Warnings(d, nil, have); len(w) != 1 || !strings.HasPrefix(w[0], "panels[1]") {
		t.Fatalf("creating warns about everything: %v", w)
	}
}
