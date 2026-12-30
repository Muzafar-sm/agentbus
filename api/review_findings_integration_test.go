//go:build integration

package api

// A test for each defect the 2026-11-21 agy review found in the workspace
// cutover, so the fix for each is pinned. The fixes all follow one rule: the
// workspace is the key -- turn.started carries it, and the copy, its head turn,
// its changes and its one-turn-per-ask boundary resolve by workspace id, not by
// session.
//
//   R1 a failed start on a loaded copy must not remove it: TestFailedAskedTurnKeepsTheAskersCopy
//   R2 an ask is one turn, no continuation: TestAskTokenCannotContinueTheAskedSession
//   R3 an asked turn diffs from the workspace's latest checkpoint, not base: TestAskedTurnDiffsFromTheWorkspaceHead
//   R5 changes before the first turn read the workspace's sandbox: TestChangesBeforeFirstTurnReadSandbox
//   R6 an asked session names its asker before its turn starts: TestAskedSessionShowsOriginBeforeTurn

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/store"
)

// R3-P1.1: a delivered result runs in the asker's workspace (the one copy), so
// its turn.started carries the asker's workspace rather than running in the
// folder as it is with no changeset. (Review round 3 P1: deliverResult built a
// spec with no Workspace.)
func TestDeliveredResultRunsInTheAskersWorkspace(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	ref, machine := e.folderRef(t, t.TempDir())
	ws := e.makeWorkspace(t, ref, machine, false)
	sess := e.makeSession(t, ws)
	root := startTurn(t, e, `{"session":"`+sess+`","agent":"claude","prompt":"hold"}`)
	tok := tokenOf(t, dir, "hold")
	ask(t, e, tok, `{"agent":"claude","prompt":"quick"}`) // ends at once, delivers its result to root
	release(dir, "hold")                                  // the delivery turn runs once root's turn frees the session
	got := deliverUntil(t, e, root.Session, 1)
	recs, err := e.store.After(0, store.Filter{Turn: got[0].ID}, 50)
	if err != nil {
		t.Fatal(err)
	}
	var started *event.Event
	for i := range recs {
		var ev event.Event
		if recs[i].Kind == event.TurnStarted && json.Unmarshal(recs[i].Data, &ev) == nil && ev.Turn == got[0].ID {
			started = &ev
		}
	}
	if started == nil || started.Workspace != ws {
		t.Errorf("the delivered result's turn.started workspace is %v, want the asker's %s", started, ws)
	}
}

// R3-P1.5: POST /api/v0/workspaces with a folder_ref and no machine records the
// folder registry's machine, not an empty one, so apply and changes can route
// later. (Review round 3 P1: an empty machine broke apply/changes.)
func TestWorkspaceFromFolderRefGetsItsMachine(t *testing.T) {
	t.Parallel()
	e, _ := reviewEnv(t)
	ref, machine := e.folderRef(t, t.TempDir())
	resp, raw := do(t, e.req(t, "POST", "/api/v0/workspaces", strings.NewReader(`{"folder_ref":"`+ref+`","mode":"direct"}`)))
	var wsp store.Workspace
	if resp.StatusCode != http.StatusCreated || json.Unmarshal([]byte(raw), &wsp) != nil || wsp.Machine != machine {
		t.Errorf("workspace from folder_ref with no machine: %d %s, want machine %q", resp.StatusCode, raw, machine)
	}
}

// R5-P1-c: a first turn of a new session in a direct (sandbox false) workspace
// that has a folder but no folder_ref (a gateway/hook or migrated workspace)
// runs in the workspace's folder, read from the workspace record -- not refused
// with a folder error because the session has no prior turn to read a folder
// from. (Round 5 P1: prepare read the folder from the session continuation.)
func TestNewSessionInDirectWorkspaceRuns(t *testing.T) {
	t.Parallel()
	e, _ := reviewEnv(t)
	folder := t.TempDir()
	const wsID, sess = "ws_d2d2d2d2d2d2d2d2", "d1d1d1d1d1d1d1d1"
	sb := false
	for _, ev := range []event.Event{
		{ID: "wc_direct", Kind: event.WorkspaceCreated, Time: time.Now(), Workspace: wsID, Folder: folder, Sandbox: &sb},
		{ID: "sc_direct", Kind: event.SessionCreated, Time: time.Now(), Session: sess, Workspace: wsID},
	} {
		if _, _, err := e.store.Append(ev); err != nil {
			t.Fatal(err)
		}
	}
	resp, raw := do(t, e.req(t, "POST", "/api/v0/turns",
		strings.NewReader(`{"session":"`+sess+`","agent":"claude","prompt":"run"}`)))
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("first turn in a direct workspace: %d %s, want 202, not a folder error", resp.StatusCode, raw)
	}
	var st Started
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		t.Fatal(err)
	}
	waitEnded(t, e, st.Turn)
	if _, err := os.Stat(filepath.Join(folder, "run.txt")); err != nil {
		t.Errorf("the turn did not run in the workspace's folder %s: %v", folder, err)
	}
}

// reviewEnv runs each turn as a shell: a "hold" prompt writes marker.txt into
// its copy and waits for release; any other prompt writes <prompt>.txt into its
// copy and ends. Every turn writes its folder to <dir>/pwd-<prompt> and its
// environment to <dir>/env-<prompt>.
func reviewEnv(t *testing.T) (*env, string) {
	t.Helper()
	dir := t.TempDir()
	script := `p=$(cat); echo '{"type":"result","session_id":"sid-'$$'"}'; ` +
		`pwd > "$D/pwd-$p.tmp"; mv "$D/pwd-$p.tmp" "$D/pwd-$p"; ` + copyTools("tools-$p") + `env > "$D/env-$p.tmp"; mv "$D/env-$p.tmp" "$D/env-$p"; ` +
		`case "$p" in hold*) printf held > marker.txt; ` + holdUntil(`$D/release-$p`) + `;; ` +
		`*) printf '%s\n' "$p" > "$p.txt";; esac`
	wire := func(agent, baseURL string, _ run.Access) (run.Launch, error) {
		return run.Launch{Path: "/bin/sh", Args: []string{"-c", script, "sh"},
			Env: []string{"PATH=/usr/bin:/bin", "D=" + dir, "ANTHROPIC_BASE_URL=" + baseURL}}, nil
	}
	e := stackEnv(t, stack{wire: wire})
	releaseAllAtEnd(t, dir)
	return e, dir
}

// R2, replaced by O2.3 (his call, 2026-11-25): an ask was one turn. A turn
// token now continues a session in its reach as its owner may: a second turn
// to the session it asked in queues behind the first.
func TestAskTokenContinuesTheAskedSession(t *testing.T) {
	t.Parallel()
	e, dir := reviewEnv(t)
	ref, machine := e.folderRef(t, t.TempDir())
	ws := e.makeWorkspace(t, ref, machine, false)
	sess := e.makeSession(t, ws)
	startTurn(t, e, `{"session":"`+sess+`","agent":"claude","prompt":"hold"}`)
	tok := tokenOf(t, dir, "hold")
	code, out := as(t, e, tok, "POST", "/api/v0/sessions", `{}`)
	if code != 201 {
		t.Fatalf("open asked session: %d %s", code, out)
	}
	var sc SessionCreated
	if err := json.Unmarshal([]byte(out), &sc); err != nil {
		t.Fatal(err)
	}
	if code, out := as(t, e, tok, "POST", "/api/v0/turns", `{"session":"`+sc.Session+`","agent":"claude","prompt":"one"}`); code != http.StatusAccepted {
		t.Fatalf("the asked turn: %d %s", code, out)
	}
	// A second turn to the same asked session is a continuation, and queues.
	if code, out := as(t, e, tok, "POST", "/api/v0/turns", `{"session":"`+sc.Session+`","agent":"claude","prompt":"two"}`); code != http.StatusAccepted {
		t.Errorf("second turn to the asked session: %d %s, want 202", code, out)
	}
	release(dir, "hold")
}

// R6: an asked session opened via POST /api/v0/sessions names its asker (origin
// kind asked) in GET /api/v0/sessions before any turn starts. (Review P2.6.)
func TestAskedSessionShowsOriginBeforeTurn(t *testing.T) {
	t.Parallel()
	e, dir := reviewEnv(t)
	ref, machine := e.folderRef(t, t.TempDir())
	ws := e.makeWorkspace(t, ref, machine, false)
	sess := e.makeSession(t, ws)
	askerTurn := startTurn(t, e, `{"session":"`+sess+`","agent":"claude","prompt":"hold"}`)
	tok := tokenOf(t, dir, "hold")
	// The asker opens an asked session but starts no turn in it yet.
	code, out := as(t, e, tok, "POST", "/api/v0/sessions", `{}`)
	if code != 201 {
		t.Fatalf("open asked session: %d %s", code, out)
	}
	var sc SessionCreated
	if err := json.Unmarshal([]byte(out), &sc); err != nil {
		t.Fatal(err)
	}
	var snap Snapshot
	if code := getJSON(t, e, "/api/v0/sessions", &snap); code != 200 {
		t.Fatalf("GET /sessions: %d", code)
	}
	var found *Session
	for i := range snap.Sessions {
		if snap.Sessions[i].ID == sc.Session {
			found = &snap.Sessions[i]
		}
	}
	if found == nil || found.Origin == nil || found.Origin.Kind != event.OriginAsked || found.Origin.Session != askerTurn.Session {
		t.Errorf("asked session before its turn: %+v, want origin asked by %s", found, askerTurn.Session)
	}
	release(dir, "hold")
}
