//go:build integration

package main

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// A runner stopped hard in the middle of a walled turn that read a refusal
// names the refused call when it starts again, and control's record gets it,
// once, across real processes. The runner's own store held the call's result
// when it stopped, and nothing had read the turn's refusals yet. The runner
// starts twice more, and the second start adds nothing.
func TestXProcRefusedCallOfATurnLeftOpenReachesControl(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, _ := io.ReadAll(r.Body); r.Method != http.MethodPost || len(b) == 0 {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, streamedReply)
	}))
	t.Cleanup(upstream.Close)
	clock := filepath.Join(t.TempDir(), "clock")
	x := startServerEnv(t, []string{"AGENTBUS_TEST_UPSTREAM=" + upstream.URL, "AGENTBUS_TEST_CLOCK_SKEW_FILE=" + clock}, "claude")
	body := `{"model":"claude-x","messages":[{"role":"user","content":"left"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"k1","name":"Bash","input":{"command":"ps"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"k1","content":"zsh: operation not permitted: ps","is_error":true}]}],` +
		`"tools":[{"name":"Bash","input_schema":{}}],"stream":true}`
	// The agent makes its one call, then waits for a file nobody writes: the
	// turn is in its middle until its runner is gone.
	x.setAgentEnv("ABTEST_FAKE_CALL=1", "ABTEST_FAKE_BODY="+body, "ABTEST_FAKE_WAIT="+filepath.Join(t.TempDir(), "never"))
	home, folder := t.TempDir(), t.TempDir()
	signInRunner(t, x.base, x.tok, home, "far")
	rn := x.startSweepRunner(t, home, folder)
	x.waitFolders(1)
	f := x.folders()[0]
	code, st := x.startTurnX(map[string]any{"agent": boxedAgent(t, x, map[string]any{"name": "Boxed", "harness": "claude", "access": "subscription"}), "folder_ref": f.Ref, "machine": f.Machine, "prompt": "left"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("turn: %d %+v", code, st)
	}

	// The runner's own store, read only, holds the result.
	waitFor(t, "the runner's store to hold the refused call's result", func() bool {
		return storedKinds(t, home, st.Turn, "tool.completed") == 1
	})
	if n := storedKinds(t, home, st.Turn, "wall.refused"); n != 0 {
		t.Fatalf("%d wall.refused before the turn's end", n)
	}
	rn.kill()
	rn = x.startSweepRunner(t, home, folder)

	// Control ends the turn once its lease runs out by its own clock, a step
	// short of half a lease at a time (savedtree_xprocess_integration_test.go).
	skew := time.Duration(0)
	if state, _ := waitEndedStateStepping(t, x, st.Turn, func() {
		skew += 10 * time.Second
		moveClockOn(t, clock, skew)
		x.post("/api/v0/turns/"+st.Turn+"/stop", nil)
	}); state == "completed" {
		t.Fatal("the turn completed, though its runner was gone")
	}
	type refusal struct {
		Kind    string `json:"kind"`
		Tool    string `json:"tool_id"`
		Refused struct {
			Path        string `json:"path"`
			Unconfirmed bool   `json:"unconfirmed"`
		} `json:"refused"`
	}
	onControl := func() (out []refusal) {
		_, b := x.get("/api/v0/sessions/" + st.Session + "/events")
		var page struct {
			Events []refusal `json:"events"`
		}
		if err := json.Unmarshal(b, &page); err != nil {
			t.Fatal(err)
		}
		return slices.DeleteFunc(page.Events, func(e refusal) bool { return e.Kind != "wall.refused" })
	}
	waitFor(t, "the refused call on control's record", func() bool { return len(onControl()) > 0 })
	rn.stop()
	x.startSweepRunner(t, home, folder)
	if got := onControl(); len(got) != 1 || got[0].Tool != "k1" || !got[0].Refused.Unconfirmed || got[0].Refused.Path != "" {
		t.Errorf("control's record holds %+v, want k1 once, unconfirmed", got)
	}
}

// storedKinds counts turn's events of kind in the store of the runner whose
// folder is home, read read-only.
func storedKinds(t *testing.T, home, turn, kind string) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(stateOf(home), "events.db")+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM events WHERE turn = ? AND kind = ?`, turn, kind).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
