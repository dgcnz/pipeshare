package spec

import (
	"strings"
	"testing"
)

func fields(m map[string][]string) func([]string) (map[string][]string, error) {
	return func([]string) (map[string][]string, error) { return m, nil }
}

func TestParseErrors(t *testing.T) {
	_, errs := Parse([]byte(`{"panels":[{"type":"chart","streams":["a"],"vega":{"data":{"values":[]},"mark":"line"}},{"type":"lgos","streams":[]}],"titel":"x"}`))
	all := ""
	for _, e := range errs {
		all += e.String() + "\n"
	}
	for _, want := range []string{`titel: unknown key; did you mean "title"?`, `panels[0].vega.data`, `did you mean "logs"?`, `panels[1].streams`} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in:\n%s", want, all)
		}
	}
}

func TestValidSpec(t *testing.T) {
	d, errs := Parse([]byte(`{"panels":[{"type":"logs","streams":["exp-*"]}]}`))
	if len(errs) != 0 || d.Panels[0].Window != 200 {
		t.Fatalf("errs=%v window=%d", errs, d.Panels[0].Window)
	}
}

func TestWarnings(t *testing.T) {
	d, _ := Parse([]byte(`{"panels":[{"type":"chart","streams":["exp-*"],"vega":{
		"transform":[{"calculate":"datum.loss*2","as":"double"}],
		"mark":"line","encoding":{"x":{"field":"step"},"y":{"field":"los"},"color":{"field":"_stream"},"size":{"field":"double"},"opacity":{"field":"acc"}}}}]}`))
	warns, _ := Warnings(d, fields(map[string][]string{"exp-1": {"step", "loss", "acc"}, "exp-2": {"step", "loss"}}))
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
	d, _ := Parse([]byte(`{"panels":[{"type":"logs","streams":["future"]}]}`))
	warns, _ := Warnings(d, fields(map[string][]string{}))
	if len(warns) != 1 || !strings.Contains(warns[0], "matches no streams yet") {
		t.Fatalf("warns=%v", warns)
	}
}
