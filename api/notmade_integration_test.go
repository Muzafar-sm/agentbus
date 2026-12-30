//go:build integration

package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/testwait"
)

// notMadeEnv is a whole stack with two sessions on the record: s1, made by
// AgentBus (session.created names its workspace), whose only turn was a
// shell line; and term, first seen from a terminal (no session.created),
// whose one claude run gave no resume id. Its runner takes jobs over HTTP, so
// what control puts on a job reaches the engine as a runner reads it. No
// agent's program is found: a model turn that starts ends failed with not
// found.
func notMadeEnv(t *testing.T) *env {
	t.Helper()
	e := stackEnv(t, stack{wire: func(agent, baseURL string, _ run.Access) (run.Launch, error) { return run.Launch{}, run.ErrNotFound }})
	folder := t.TempDir()
	ref, machine := e.folderRef(t, folder)
	code, no := 0, false
	now := time.Now().UTC()
	seedWorkspaceOn(t, e.store, "s1", folder, ref, machine, false)
	for _, ev := range []event.Event{
		{ID: "evt_1", Kind: event.RunStarted, Time: now, Session: "s1", Turn: "t_1", Hold: "hold_1", Harness: "shell", Folder: folder, Continuity: run.ByNone},
		{ID: "evt_2", Kind: event.TurnStarted, Time: now, Session: "s1", Turn: "t_1", Harness: "shell", Folder: folder, Workspace: "s1", Text: "ls", Continuity: run.ByNone},
		{ID: "evt_3", Kind: event.RunEnded, Time: now, Session: "s1", Turn: "t_1", Hold: "hold_1", ExitCode: &code},
		// From a terminal: its workspace is its own id, with no
		// session.created, and its run gave no resume id.
		{ID: "wc_term", Kind: event.WorkspaceCreated, Time: now, Workspace: "term", Folder: folder, FolderRef: ref, Machine: machine, Sandbox: &no},
		{ID: "evt_4", Kind: event.RunStarted, Time: now, Session: "term", Hold: "hold_2", Harness: "claude", Folder: folder, FolderRef: ref},
		{ID: "evt_5", Kind: event.RunEnded, Time: now, Session: "term", Hold: "hold_2", ExitCode: &code},
	} {
		if _, _, err := e.store.Append(ev); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

// turnError is a turn's state and error as GET /api/v0/turns/{id} reads
// them from the record.
func turnError(t *testing.T, e *env, turn string) (state, why string) {
	t.Helper()
	var v struct {
		Turn struct {
			State string `json:"state"`
			Error string `json:"error"`
		} `json:"turn"`
	}
	testwait.Until(t, "the turn's error", func() bool {
		return getJSON(t, e, "/api/v0/turns/"+turn, &v) == http.StatusOK && v.Turn.Error != ""
	})
	return v.Turn.State, v.Turn.Error
}

const notMadeWords = "it was started from a terminal, not by AgentBus"

// POST /api/v0/turns on a session first seen from a terminal, with no resume
// id, queues the turn, and the turn ends failed with the reason on the
// record: a turn that cannot start is recorded, never refused before it is
// queued (AGENTS.md). Before, it was refused with 409 and nothing was
// recorded.
func TestTerminalSessionTurnQueuesAndEndsFailed(t *testing.T) {
	t.Parallel()
	e := notMadeEnv(t)
	resp, body := do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(`{"agent":"claude","session":"term","prompt":"next"}`)))
	var st Started
	if resp.StatusCode != http.StatusAccepted || json.Unmarshal([]byte(body), &st) != nil || st.Turn == "" {
		t.Fatalf("POST /turns on a terminal session: %d %s, want 202", resp.StatusCode, body)
	}
	if j := waitEnded(t, e, st.Turn); j.State != string(queue.Failed) {
		t.Fatalf("the turn's job ended %s, want failed", j.State)
	}
	if state, why := turnError(t, e, st.Turn); state != "failed" || !strings.Contains(why, notMadeWords) {
		t.Fatalf("the turn on the record: %s %q, want failed with the reason", state, why)
	}
}

// A result delivered into a session first seen from a terminal, with no
// resume id, ends failed with the reason on the record, as a person's turn
// does. Before, it skipped the check POST /api/v0/turns made and ran with no
// history, and nothing said so.
func TestResultDeliveredIntoTerminalSessionEndsFailed(t *testing.T) {
	t.Parallel()
	e := notMadeEnv(t)
	resp, body := do(t, e.req(t, "POST", "/api/v0/ons", strings.NewReader(
		`{"event":"turn.completed","filter":{"session":"s1"},"session":"term"}`)))
	if resp.StatusCode/100 != 2 {
		t.Fatalf("POST /ons: %d %s", resp.StatusCode, body)
	}
	// s1's turn ends (its program is not found); its result goes to term.
	work := startTurn(t, e, `{"agent":"claude","session":"s1","prompt":"work"}`)
	waitEnded(t, e, work.Turn)
	// As the service's sweep does: the turn's end goes on the record, and the
	// on reads it there and queues the delivery where the record places term.
	to := func(session string) (queue.DeliverTo, bool, error) {
		ws, found, err := e.store.WorkspaceOf(ids.SessionID(session))
		if err != nil || !found {
			return queue.DeliverTo{}, false, err
		}
		w, ok, err := e.store.Workspace(ws)
		if err != nil || !ok {
			return queue.DeliverTo{}, false, err
		}
		return queue.DeliverTo{Workspace: w.ID, FolderRef: w.FolderRef, Machine: w.Machine, Isolate: w.Mode == store.ModeCopy}, true, nil
	}
	var delivered string
	testwait.Until(t, "a result delivered into the terminal session", func() bool {
		if _, _, err := jobs.RecordTurnEnds(e.q, e.store, nil, time.Now().Add(time.Hour), 200); err != nil {
			t.Fatal(err)
		}
		if _, err := e.q.FireWatchOns(queue.DefaultTeam, recordReader(e.store), to, nil, nil); err != nil {
			t.Fatal(err)
		}
		list, err := e.q.List(queue.DefaultTeam, queue.Filter{}, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range list {
			if string(j.Session) == "term" && j.Links.ResultOf != nil {
				delivered = j.Turn
			}
		}
		return delivered != ""
	})
	if j := waitEnded(t, e, delivered); j.State != string(queue.Failed) {
		t.Fatalf("the delivered turn's job ended %s, want failed", j.State)
	}
	if state, why := turnError(t, e, delivered); state != "failed" || !strings.Contains(why, notMadeWords) {
		t.Fatalf("the delivered turn on the record: %s %q, want failed with the reason", state, why)
	}
}

// A session AgentBus made whose only turn ran no model, and whose run gave no
// resume id, still takes its next turn: control marks its job made, and the
// engine does not end it for want of a resume id. It goes on to start the
// agent, whose program is not found here.
func TestMadeSessionWithNoResumeIDStillStarts(t *testing.T) {
	t.Parallel()
	e := notMadeEnv(t)
	st := startTurn(t, e, `{"agent":"claude","session":"s1","prompt":"next"}`)
	j := waitEnded(t, e, st.Turn)
	if !j.Spec.Made {
		t.Fatal("control did not mark the made session's turn job made")
	}
	if _, why := turnError(t, e, st.Turn); strings.Contains(why, notMadeWords) {
		t.Fatalf("the made session's turn ended for want of a resume id: %q", why)
	}
}
