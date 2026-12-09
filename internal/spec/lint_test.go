package spec

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestLint(t *testing.T) {
	cases := []struct {
		name, vega, want string // want: Draco rule expected, "" for none
	}{
		// The sgad panel that drew bars below its axis.
		{"truncated bars", `{"mark":{"type":"bar","tooltip":true},"encoding":{"x":{"field":"prop","type":"nominal"},"xOffset":{"field":"copy"},"y":{"field":"auroc","type":"quantitative","scale":{"domain":[40,100]}},"color":{"field":"copy","type":"nominal"}}}`, "bar_area_without_zero"},
		{"bars zero false", `{"mark":"bar","encoding":{"x":{"field":"a","type":"nominal"},"y":{"field":"v","type":"quantitative","scale":{"zero":false}}}}`, "bar_area_without_zero"},
		{"horizontal bars domainMin", `{"mark":"bar","encoding":{"y":{"field":"a","type":"nominal"},"x":{"field":"v","type":"quantitative","scale":{"domainMin":10}}}}`, "bar_area_without_zero"},
		{"layer inherits encoding", `{"encoding":{"x":{"field":"a","type":"nominal"},"y":{"field":"v","type":"quantitative","scale":{"domain":[40,100]}}},"layer":[{"mark":"bar"},{"mark":"text"}]}`, "bar_area_without_zero"},
		{"log bars", `{"mark":"bar","encoding":{"x":{"field":"a","type":"nominal"},"y":{"field":"v","type":"quantitative","scale":{"type":"log"}}}}`, "area_bar_with_log"},
		{"line over categories", `{"mark":"line","encoding":{"x":{"field":"a","type":"nominal"},"y":{"field":"b","type":"ordinal"}}}`, "line_area_with_discrete"},
		{"stacked means", `{"mark":"bar","encoding":{"x":{"field":"a","type":"nominal"},"y":{"field":"v","aggregate":"mean","type":"quantitative"},"color":{"field":"c","type":"nominal"}}}`, "stack_without_summative_agg"},

		// Correct charts must stay quiet.
		{"bars from zero", `{"mark":"bar","encoding":{"x":{"field":"a","type":"nominal"},"y":{"field":"v","type":"quantitative","scale":{"domain":[0,100]}}}}`, ""},
		{"zoomed line", `{"mark":"line","encoding":{"x":{"field":"epoch","type":"quantitative"},"y":{"field":"v","type":"quantitative","scale":{"zero":false}}}}`, ""},
		{"zoomed points", `{"mark":"point","encoding":{"x":{"field":"a","type":"nominal"},"y":{"field":"v","type":"quantitative","scale":{"domain":[40,100]}}}}`, ""},
		{"grouped means", `{"mark":"bar","encoding":{"x":{"field":"a","type":"nominal"},"xOffset":{"field":"c"},"y":{"field":"v","aggregate":"mean","type":"quantitative"},"color":{"field":"c","type":"nominal"}}}`, ""},
		{"unstacked means", `{"mark":"bar","encoding":{"x":{"field":"a","type":"nominal"},"y":{"field":"v","aggregate":"mean","type":"quantitative","stack":null},"color":{"field":"c","type":"nominal"}}}`, ""},
		{"stacked sums", `{"mark":"bar","encoding":{"x":{"field":"a","type":"nominal"},"y":{"field":"v","aggregate":"sum","type":"quantitative"},"color":{"field":"c","type":"nominal"}}}`, ""},
		{"histogram", `{"mark":"bar","encoding":{"x":{"field":"v","bin":true,"type":"quantitative"},"y":{"aggregate":"count","type":"quantitative"}}}`, ""},
		{"timeline bars", `{"mark":"bar","encoding":{"y":{"field":"task","type":"nominal"},"x":{"field":"start","type":"quantitative","scale":{"domain":[5,20]}},"x2":{"field":"end"}}}`, ""},
		{"log line", `{"mark":"line","encoding":{"x":{"field":"step","type":"quantitative"},"y":{"field":"loss","type":"quantitative","scale":{"type":"log"}}}}`, ""},
	}
	for _, c := range cases {
		got := Lint("panels[0].vega", json.RawMessage(c.vega))
		if c.want == "" {
			if len(got) != 0 {
				t.Errorf("%s: unexpected warnings %v", c.name, got)
			}
			continue
		}
		if len(got) != 1 || !strings.Contains(got[0], "Draco rule "+c.want) {
			t.Errorf("%s: want one %s warning, got %v", c.name, c.want, got)
		}
	}
}

func TestLintRunsWithoutStreams(t *testing.T) {
	d, errs := Parse([]byte(`{"panels":[{"type":"chart","vega":{"data":{"values":[{"a":"x","v":50}]},"mark":"bar","encoding":{"x":{"field":"a","type":"nominal"},"y":{"field":"v","type":"quantitative","scale":{"domain":[40,100]}}}}}]}`))
	if len(errs) != 0 {
		t.Fatal(errs)
	}
	w, err := Warnings(d, nil, fields(nil))
	if err != nil || len(w) != 1 || !strings.HasPrefix(w[0], "panels[0].vega: bar length must start at 0") {
		t.Fatalf("warnings %v, err %v", w, err)
	}
}
