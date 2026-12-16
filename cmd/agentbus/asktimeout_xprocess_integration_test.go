//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #487: a turn an agent asks for runs under [limits] max_minutes_per_asked_turn
// (120 by default), or the ask's own smaller timeout_minutes. Control and a
// runner in processes of their own; the asked agent never ends. Once at its
// limit (AGENTBUS_TEST_TIME_LIMIT_FILE: the test brings it, once the turn is
// seen running and the person's message queued behind it) the runner stops it,
// it ends failed with reason timeout, its delegated place is free, the
// person's message queued behind it in the shared workspace runs, and the
// asker hears that it timed out, with the limit it ran under.
func TestXProcAskedTurnTimesOut(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		args map[string]any // more ask_agent arguments
		want string
	}{
		{"the person's limit", nil, "time limit of 120 minutes"},
		{"the ask's own timeout", map[string]any{"timeout_minutes": 7}, "time limit of 7 minutes"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			x := startServer(t, "claude")
			code, raw := x.post("/api/v0/agents", map[string]any{"name": "Lead", "harness": "claude", "access": "subscription", "mode": "direct"})
			var lead struct {
				ID string `json:"id"`
			}
			if code != 201 || json.Unmarshal(raw, &lead) != nil || lead.ID == "" {
				t.Fatalf("save the lead: %d %s", code, raw)
			}
			// The lead asks itself: the same mode, so the asked session
			// runs in the lead's own workspace and holds its lane.
			args := map[string]any{"agent": lead.ID, "prompt": "do the work"}
			for k, v := range c.args {
				args[k] = v
			}
			call, _ := json.Marshal(map[string]any{"name": "ask_agent", "arguments": args})
			out := filepath.Join(t.TempDir(), "mcp-out")
			limit := filepath.Join(t.TempDir(), "limit")
			x.setAgentEnv("AGENTBUS_TEST_TIME_LIMIT_FILE="+limit,
				"ABTEST_FAKE_WAIT="+filepath.Join(t.TempDir(), "never"), "ABTEST_FAKE_WAIT_PROMPT=do the work",
				"ABTEST_FAKE_MCP_PROMPT=ask someone", "ABTEST_FAKE_MCP="+string(call), "ABTEST_FAKE_MCP_OUT="+out,
				`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"ask-timeout"}`)
			folder := t.TempDir()
			x.addRunner("far", folder)
			waitWallReport(t, x, "far")
			fs := x.folders()

			code, st := x.startTurnX(map[string]any{"agent": lead.ID, "folder_ref": fs[0].Ref, "machine": fs[0].Machine, "prompt": "ask someone", "isolate": false})
			if code/100 != 2 {
				t.Fatalf("the lead's turn: %d %+v", code, st)
			}
			asked, _, ws := askedWork(t, out)
			if w := x.askedWS(ws); w.Mode != "direct" {
				t.Fatalf("the asked workspace: %+v, want the lead's own direct one", w)
			}
			waitFor(t, "the asked turn to run", func() bool { return x.turnState(asked) == "working" })
			x.waitTurnEnd(st.Turn, "completed")
			if b := x.delegatedBusy(); b != 1 {
				t.Fatalf("delegated busy %d while the asked turn runs, want 1", b)
			}

			// The person's next message waits behind the asked turn, which
			// runs in the same workspace.
			code, next := x.startTurnX(map[string]any{"session": st.Session, "agent": lead.ID, "prompt": "next"})
			if code/100 != 2 || next.State != "submitted" {
				t.Fatalf("the person's next message: %d %+v, want it submitted behind the asked turn", code, next)
			}
			if err := os.WriteFile(limit, nil, 0o600); err != nil {
				t.Fatal(err)
			}

			// The runner stops it as a stop does, so it reads canceled until
			// its job has ended (turnview.go); then failed, reason timeout.
			waitFor(t, "the asked turn to end failed (timeout)", func() bool {
				switch s, why := x.turnOf(asked); s {
				case "working", "canceled":
					return false
				case "failed":
					if why != "timeout" {
						t.Fatalf("the asked turn failed with %q, want timeout", why)
					}
					return true
				default:
					t.Fatalf("the asked turn ended %s (%s), want failed (timeout)", s, why)
				}
				return false
			})
			waitFor(t, "the delegated place to free", func() bool { return x.delegatedBusy() == 0 })
			x.waitTurnEnd(next.Turn, "completed")

			var heard []hearTurn
			waitFor(t, "the lead to hear the result", func() bool { heard = x.heard(st.Session, asked); return len(heard) == 1 })
			if p := x.turnPrompt(heard[0].ID); !strings.Contains(p, "it ran past its "+c.want+" and was stopped") {
				t.Fatalf("the result the lead heard does not say it timed out (%s):\n%s", c.want, p)
			}
		})
	}
}

// delegatedBusy is GET /api/v0/runners' delegated turns taken or running.
func (x *xproc) delegatedBusy() int {
	x.t.Helper()
	code, b := x.get("/api/v0/runners")
	var l struct {
		Delegated struct {
			Busy int `json:"busy"`
		} `json:"delegated"`
	}
	if code != 200 || json.Unmarshal(b, &l) != nil {
		x.t.Fatalf("GET /api/v0/runners: %d %s", code, b)
	}
	return l.Delegated.Busy
}
