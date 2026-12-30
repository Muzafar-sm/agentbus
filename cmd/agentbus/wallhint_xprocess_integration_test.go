//go:build integration

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/staysup/agentbus/event"
)

// A Copy turn's agent that reads a refusal of the system gets its wall's note
// on its next model call, across real processes: control, and a runner of its
// own whose gateway's replay reads the tool result, whose engine built the
// note from the turn's wall and that wall's report, and which gives it as a
// note of its own. The wall refused a write to /tmp (case 1 of 12-15), and
// the fake vendor gets, on the call that carries that refusal, at the end,
// the refusal by its path and the turn's $TMPDIR as the one way round it. A
// refused ps (case 2), which the report never holds, brings the general
// note on its call, naming the turn's processes route; every later call keeps
// each note at its place, and none comes twice. Control's record holds them
// as given, in context.added notes, and a wall.refused for each of the two
// calls, once, though every later request repeats them: the write tied to the
// call whose result names its path, the ps unconfirmed.
func TestXProcRefusalBringsTheWallHint(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var calls []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || len(b) == 0 {
			return
		}
		mu.Lock()
		calls = append(calls, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, streamedReply)
	}))
	t.Cleanup(upstream.Close)
	head := func(p string) string {
		return `{"model":"claude-x","messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>r</system-reminder>"},{"type":"text","text":"` + p + `"}]},` +
			`{"role":"system","content":[{"type":"text","text":"# Environment\nenv\n\nToday's date is d.","cache_control":{"type":"ephemeral"}}]}`
	}
	tail := `],"tools":[{"name":"Bash","input_schema":{}}],"stream":true}`
	step := func(id, out string) string {
		return `,{"role":"assistant","content":[{"type":"tool_use","id":"` + id + `","name":"Bash","input":{"command":"x"}}]}` +
			`,{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","content":` + quoteJSON(out) + `,"is_error":true}]}`
	}
	tmpRefused := step("t1", "/bin/sh: /tmp/gate.95226: Operation not permitted")
	psRefused := step("t2", "zsh: operation not permitted: ps")
	after := "[" + head("one") + tmpRefused + tail + "," + head("one") + tmpRefused + psRefused + tail + "," +
		head("one") + tmpRefused + psRefused + step("t3", "a.go") + tail + "]"

	x := startServerEnv(t, []string{"AGENTBUS_TEST_UPSTREAM=" + upstream.URL}, "claude")
	x.setAgentEnv("ABTEST_FAKE_BODY="+head("@PROMPT@")+tail, "ABTEST_FAKE_CALL_AFTER="+after, "ABTEST_FAKE_AFTER_PROMPT=one")
	// The wall's stand-in leaves this write in the wall's report, as the
	// launcher keeps a refused one on macOS (wall_standin_test.go).
	ownEnv(t).Setenv("ABTEST_FAKE_WALL_REFUSE", "/private/tmp/gate.95226")
	x.addRunner("far", t.TempDir())
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": boxedAgent(t, x, map[string]any{"name": "Boxed", "harness": "claude", "access": "subscription"}), "folder_ref": fs[0].Ref, "machine": fs[0].Machine,
		"prompt": "one"})
	if code/100 != 2 || st.Session == "" || st.Turn == "" {
		t.Fatalf("POST /api/v0/turns: %d %+v", code, st)
	}
	waitFor(t, "the turn ended", func() bool { return x.turnState(st.Turn) == "completed" })

	mu.Lock()
	got := append([]string{}, calls...)
	mu.Unlock()
	if len(got) != 4 {
		t.Fatalf("the vendor got %d calls, want 4", len(got))
	}
	const named, general = "Refused by this turn's wall: writing /private/tmp/gate.95226. To keep temporary files, use $TMPDIR (/",
		"If it was this turn's wall"
	if strings.Contains(got[0], named) || strings.Contains(got[0], general) {
		t.Fatal("the first call, before any refusal, carried a note")
	}
	for i, c := range got[1:] {
		if n := strings.Count(c, named); n != 1 {
			t.Fatalf("call %d names the refusal %d times, want once", i+1, n)
		}
		if n, want := strings.Count(c, general), min(i, 1); n != want {
			t.Fatalf("call %d carries the general note %d times, want %d", i+1, n, want)
		}
	}
	for i, want := range [][]string{
		{named, "The refusal is in the result of: Bash call t1 (x).", "Don't try another path or tool to get around it; the wall refuses the same."},
		{general, "The refusal is in the result of: Bash call t2 (x).", "Operation not permitted", "- Writes:", "$TMPDIR, which is /", `mktemp "$TMPDIR/x.XXXXXX"`,
			"GET /api/v0/turns/" + st.Turn + "/processes", "an agent that can see them"},
	} {
		msgs := conversationX(t, got[i+1], "messages")
		var last struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal([]byte(msgs[len(msgs)-1]), &last); err != nil || len(last.Content) != 1 ||
			!strings.HasPrefix(last.Content[0].Text, "[AgentBus notice: note, from AgentBus]\n\n") {
			t.Fatalf("refused call %d does not end with AgentBus's note: %s", i+1, msgs[len(msgs)-1])
		}
		for _, w := range want {
			if !strings.Contains(last.Content[0].Text, w) {
				t.Errorf("refused call %d's note does not hold %q:\n%s", i+1, w, last.Content[0].Text)
			}
		}
	}
	mark := named
	waitFor(t, "the note on control's record", func() bool {
		code, b := x.get("/api/v0/sessions/" + st.Session + "/events")
		var page struct {
			Events []event.Event `json:"events"`
		}
		if code != 200 || json.Unmarshal(b, &page) != nil {
			t.Fatalf("GET events: %d", code)
		}
		for _, e := range page.Events {
			if e.Kind != event.ContextAdded {
				continue
			}
			for _, a := range e.Added {
				if a.Kind == event.AddedNote && strings.Contains(a.Text, mark) {
					return true
				}
			}
		}
		return false
	})
	type refusal struct {
		Kind    string `json:"kind"`
		Tool    string `json:"tool_id"`
		Refused struct {
			Path        string `json:"path"`
			Unconfirmed bool   `json:"unconfirmed"`
		} `json:"refused"`
	}
	var refused []refusal
	waitFor(t, "the turn's end on control's record", func() bool {
		_, b := x.get("/api/v0/sessions/" + st.Session + "/events")
		var page struct {
			Events []refusal `json:"events"`
		}
		if err := json.Unmarshal(b, &page); err != nil {
			t.Fatal(err)
		}
		refused = nil
		ended := false
		for _, e := range page.Events {
			ended = ended || e.Kind == "run.ended"
			if e.Kind == "wall.refused" {
				refused = append(refused, e)
			}
		}
		return ended
	})
	if len(refused) != 2 || refused[0].Tool != "t1" || refused[0].Refused.Path != "/private/tmp/gate.95226" || refused[0].Refused.Unconfirmed ||
		refused[1].Tool != "t2" || refused[1].Refused.Path != "" || !refused[1].Refused.Unconfirmed {
		t.Errorf("control's record holds the refused calls as %+v, want t1's write and t2 unconfirmed, each once", refused)
	}
}
