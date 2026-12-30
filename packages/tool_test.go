package packages

import (
	"strings"
	"testing"
)

// goodTool is a valid tool package; each refusal case changes one thing of it.
const goodTool = `package: stop_turn
kind: tool
version: 1
title: Stop a turn
description: Stops a turn.
inputs:
  type: object
  properties:
    turn: {type: string}
    minutes: {type: integer, minimum: 1, maximum: 9, default: 3}
    note: {type: string}
  required: [turn]
call:
  method: POST
  path: /api/v0/turns/{inputs.turn}/stop
  body:
    minutes: "{inputs.minutes}"
    nested: {list: ["a {inputs.note}"]}
`

// Each refusal of a tool package names its field and says what to do.
func TestToolPackageRefusals(t *testing.T) {
	t.Parallel()
	p, err := Parse([]byte(goodTool))
	if err != nil || p.Call.Method != "POST" || p.Spec != nil || p.Inputs.Properties["minutes"].Default != 3 {
		t.Fatalf("a good tool: %+v %v", p, err)
	}
	for _, c := range []struct{ name, old, new, field, why string }{
		{"no call", goodTool[strings.Index(goodTool, "call:"):], "", "call", "is required"},
		{"two calls", "call:\n  method: POST\n  path: /api/v0/turns/{inputs.turn}/stop\n  body:\n    minutes: \"{inputs.minutes}\"\n    nested: {list: [\"a {inputs.note}\"]}\n",
			"call:\n  - {method: GET, path: /api/v0/turns}\n  - {method: GET, path: /api/v0/agents}\n", "call", "make a second call a tool of its own"},
		{"call given twice", "version: 1", "version: 1\ncall: {method: GET, path: /api/v0/turns}", "call", "keep one"},
		{"steps", "version: 1", "version: 1\nsteps: []", "steps", "only an automation has it"},
		{"spec", "version: 1", "version: 1\nspec: {}", "spec", "call in its place"},
		{"a field of no call", "  method: POST", "  method: POST\n  query: {a: b}", "call.query", "method, path and optionally body"},
		{"a method", "method: POST", "method: FETCH", "call.method", "one of GET"},
		{"another host", "/api/v0/turns/", "https://x/api/v0/turns/", "call.path", "starting /api/v0/"},
		{"a query", "/stop", "/stop?x=1", "call.path", "take out the query"},
		{"part of a part", "{inputs.turn}/stop", "t_{inputs.turn}/stop", "call.path", "one whole part"},
		{"no such input in the path", "{inputs.turn}", "{inputs.gone}", "call.path", "names input gone"},
		{"no such input in the body", "a {inputs.note}", "a {inputs.gone}", "call.body.nested.list[0]", "names input gone"},
		{"an earlier step", "a {inputs.note}", "a {steps.x.result}", "call.body.nested.list[0]", "the only one is {inputs.<name>}"},
		{"another kind's reference", "a {inputs.note}", "$inputs.note", "call.body.nested.list[0]", "the only one is {inputs.<name>}"},
		{"an unused input", "a {inputs.note}", "a", "inputs.properties.note", "no part of call uses it"},
		{"a path input that may be absent", "required: [turn]", "required: [note]", "inputs.properties.turn", "inputs.required or have a default"},
		{"a path input that is an object", "turn: {type: string}", "turn: {type: object}", "inputs.properties.turn.type", "string or integer"},
		{"a default of another type", "default: 3", "default: three", "inputs.properties.minutes.default", "must be a integer"},
		{"a default out of bounds", "default: 3", "default: 30", "inputs.properties.minutes.default", "minimum and maximum"},
		{"a name that is no tool's", "package: stop_turn", "package: stop2", "package", "is the tool's name"},
	} {
		if !strings.Contains(goodTool, c.old) {
			t.Fatalf("%s changes nothing", c.name)
		}
		_, err := Parse([]byte(strings.Replace(goodTool, c.old, c.new, 1)))
		if err == nil {
			t.Errorf("%s: accepted", c.name)
			continue
		}
		if r := refusal(t, err); r.Field != c.field || !strings.Contains(r.Why, c.why) {
			t.Errorf("%s: %v, want %s: ...%s", c.name, r, c.field, c.why)
		}
	}
	// An agent takes no call, and a string stays its inputs' only type.
	if _, err := Parse([]byte(good + "call: {method: GET, path: /api/v0/turns}\n")); err == nil || refusal(t, err).Field != "call" {
		t.Errorf("an agent with a call: %v", err)
	}
	if _, err := Parse([]byte(strings.Replace(good, "harness: {type: string}", "harness: {type: integer}", 1))); err == nil || refusal(t, err).Field != "inputs.properties.harness.type" {
		t.Errorf("an agent's integer input: %v", err)
	}
}
