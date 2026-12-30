package toolreg

import (
	"reflect"
	"testing"
)

// A reference alone keeps its input's type and an absent one leaves its place
// out; inside a text it is text; and a value is never read as a reference.
func TestFillInputs(t *testing.T) {
	t.Parallel()
	args := map[string]any{"n": 7.0, "ok": false, "o": map[string]any{"k": "v"}, "s": "{inputs.n}", "l": []any{"a"}}
	got, _ := FillInputs(map[string]any{
		"n": "{inputs.n}", "ok": "{inputs.ok}", "o": "{inputs.o}", "l": "{inputs.l}", "gone": "{inputs.gone}",
		"text": "{inputs.s} {inputs.n} {inputs.ok} {inputs.o}[{inputs.gone}]",
		"in":   map[string]any{"gone": "{inputs.gone}", "list": []any{"{inputs.gone}", "{inputs.s}", 3}},
	}, args)
	want := map[string]any{
		"n": 7.0, "ok": false, "o": map[string]any{"k": "v"}, "l": []any{"a"},
		"text": `{inputs.n} 7 false {"k":"v"}[]`,
		"in":   map[string]any{"list": []any{"{inputs.n}", 3}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %#v\nwant %#v", got, want)
	}
}

// A step's reference is read beside an input's, and a step's value that holds a
// reference is never read as one. A tool's call has no steps.
func TestFillReadsSteps(t *testing.T) {
	t.Parallel()
	get := func(field string, r FileRef, alone bool) (any, bool) {
		if r.Step == "" {
			return "in", r.Name == "a"
		}
		return map[string]any{"field": field, "alone": alone, "ref": r.Step + "." + r.Name, "text": "{inputs.a}"}, r.Step == "one"
	}
	got, _ := Fill(map[string]any{"x": "{steps.one.result}", "y": "{steps.two.result}", "z": []any{"{inputs.a}", "{inputs.b}"}, "t": "{inputs.a}-{steps.one.turn}-{steps.two.turn}"}, get)
	want := map[string]any{
		"x": map[string]any{"field": "x", "alone": true, "ref": "one.result", "text": "{inputs.a}"},
		"z": []any{"in"},
		"t": `in-{"alone":false,"field":"t","ref":"one.turn","text":"{inputs.a}"}-`,
	}
	if !reflect.DeepEqual(got, any(want)) {
		t.Fatalf("got  %#v\nwant %#v", got, want)
	}
	if _, _, ok := InputRefs("{steps.one.result}"); ok {
		t.Error("a tool's call took a step")
	}
	for _, s := range []string{"{steps.one}", "{steps.One.x}", "{inputs.A}", "$inputs.a", "{steps.a.b.c}"} {
		if _, _, ok := FileRefs(s); ok {
			t.Errorf("%s read as a reference, or as text", s)
		}
	}
}
