package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// Copy is retired (0.7.7). An agent saved in Copy mode is never made direct
// for it: with no folder it works in a scratch of its own, as before; and on a
// folder, a session of its own or one beside an asker that works in the folder as
// it is, it is refused before anything is made.
func TestASavedCopyAgentGoesOnWithoutANewCopy(t *testing.T) {
	t.Parallel()
	x := newTimerEnv(t)
	x.copyAgent(t, agentIDOf(t, x.env, "Writer")) // Open is direct, with no box
	ref, m := x.folderRef(t, namedDir(t, "held"))
	workspaces := func() int { return countKindAPI(t, x.env, event.WorkspaceCreated) }

	t.Run("with no folder, in a scratch of its own", func(t *testing.T) {
		before := workspaces()
		code, st, raw := postTurnBody(t, x.env, `{"agent":"Writer","prompt":"hi"}`)
		if code != http.StatusAccepted {
			t.Fatalf("%d %s", code, raw)
		}
		j := turnJob(t, x.env, st.Turn)
		if j.Spec.Scratch == "" || j.Spec.Isolate || j.Spec.AgentMode != store.ModeCopy {
			t.Fatalf("its job: %+v, want a scratch, on the Copy agent", j.Spec)
		}
		if workspaces() != before {
			t.Fatal("a workspace was made")
		}
	})

	t.Run("on a folder, refused, and nothing made", func(t *testing.T) {
		before, left := workspaces(), leftNow(t, x.env)
		code, _, raw := postTurnBody(t, x.env, fmt.Sprintf(`{"agent":"Writer","folder_ref":%q,"on":%q,"prompt":"hi","idempotency_key":"k-w"}`, ref, m))
		if code != http.StatusGone || !strings.Contains(raw, quoted(queue.CopyAgentRetired("Writer"))) {
			t.Fatalf("%d %s, want 410 with the Copy agent's words", code, raw)
		}
		if workspaces() != before || leftNow(t, x.env) != left {
			t.Fatal("the refusal made something")
		}
		if got, _ := x.api.cfg.Agents.Named("Writer"); got.Mode != store.ModeCopy {
			t.Fatalf("Writer is now %q, want copy", got.Mode)
		}
	})

	t.Run("asked beside a turn in the folder as it is, refused", func(t *testing.T) {
		direct := x.makeSession(t, x.makeWorkspace(t, ref, m, false))
		code, st, raw := postTurnBody(t, x.env, fmt.Sprintf(`{"session":%q,"agent":"Open","prompt":"hi"}`, direct))
		if code != http.StatusAccepted {
			t.Fatalf("%d %s", code, raw)
		}
		// Beside the asker: a session in its workspace, where a Copy agent
		// would need a copy of its folders.
		before := workspaces()
		code, raw = with(t, x.env, "tok_"+st.Turn, "POST", "/api/v0/sessions", fmt.Sprintf(`{"agent":"Writer","workspace":%q}`, turnJob(t, x.env, st.Turn).Spec.Workspace))
		if code != http.StatusGone || !strings.Contains(raw, quoted(queue.CopyAgentRetired("Writer"))) {
			t.Fatalf("a session named in the direct workspace: %d %s, want 410", code, raw)
		}
		code, raw = with(t, x.env, "tok_"+st.Turn, "POST", "/api/v0/turns", fmt.Sprintf(`{"agent":"Writer","folder_ref":%q,"prompt":"below"}`, ref))
		if code != http.StatusGone || !strings.Contains(raw, quoted(queue.CopyAgentRetired("Writer"))) {
			t.Fatalf("an ask on its folder: %d %s, want 410", code, raw)
		}
		if workspaces() != before {
			t.Fatal("a refusal made a workspace")
		}
	})
}

// A step of an automation's run asks in the asking turn's place. An agent
// saved in Copy mode that a step asks beside a turn in the folder as it is
// would need a new copy of its folders: the step fails with the words, and
// nothing is made. From an API key it runs in a scratch of its own.
func TestAStepOfACopyAgentMakesNoCopy(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	for _, name := range []string{"Scout", "Steward"} {
		x.copyAgent(t, agentIDOf(t, x.env, name))
	}
	x.add(t, gapScan)
	saveAgent(t, x.env, "POST", "/api/v0/agents", `{"name":"Lead","harness":"claude","access":"subscription","mode":"direct","box":"none"}`)
	ref, m := x.folderRef(t, namedDir(t, "held"))
	workspaces := func() int { return countKindAPI(t, x.env, event.WorkspaceCreated) }

	t.Run("beside a turn in the folder as it is", func(t *testing.T) {
		code, st, raw := postTurnBody(t, x.env, fmt.Sprintf(`{"session":%q,"agent":"Lead","prompt":"hi"}`, x.makeSession(t, x.makeWorkspace(t, ref, m, false))))
		if code != http.StatusAccepted {
			t.Fatalf("%d %s", code, raw)
		}
		before := workspaces()
		run := x.run(t, "tok_"+st.Turn, "gap_scan", `{}`)
		v := x.want(t, run, "failed", "failed", "waiting")
		if !strings.Contains(v.Error, queue.CopyAgentRetired("Scout")) {
			t.Fatalf("the run's error: %q, want the Copy agent's words", v.Error)
		}
		if len(x.stepJobs(t, run, "scan")) != 0 || workspaces() != before {
			t.Fatalf("the refused step made a turn or a workspace")
		}
	})

	t.Run("from an API key", func(t *testing.T) {
		before := workspaces()
		run := x.run(t, token, "gap_scan", `{}`)
		if j := x.theTurn(t, run, "scan"); j.Spec.Scratch == "" || j.Spec.Isolate {
			t.Fatalf("the step's turn: %+v, want a scratch of its own", j.Spec)
		}
		if workspaces() != before {
			t.Fatal("the step made a workspace")
		}
	})
}

// A command (shell) has no mode. Each way a command reaches a folder with no
// workspace (a turn, a session, a workspace named for it) is refused before anything is made, with words that say the way that works: a
// workspace of mode direct on that folder, and the command in a session
// there, which runs it in the folder as it is.
func TestACommandOnAFolderSaysTheWayThatWorks(t *testing.T) {
	t.Parallel()
	x := newTimerEnv(t)
	ref, m := x.folderRef(t, namedDir(t, "held"))
	workspaces := func() int { return countKindAPI(t, x.env, event.WorkspaceCreated) }
	post := func(path, body string) (int, string) {
		resp, raw := do(t, x.req(t, "POST", path, strings.NewReader(body)))
		return resp.StatusCode, raw
	}
	for _, c := range []struct{ name, path, body string }{
		{"a turn", "/api/v0/turns", fmt.Sprintf(`{"agent":"shell","folder_ref":%q,"on":%q,"prompt":"ls","idempotency_key":"k-t"}`, ref, m)},
		{"a session", "/api/v0/sessions", fmt.Sprintf(`{"agent":"shell","folder_ref":%q,"machine":%q,"idempotency_key":"k-s"}`, ref, m)},
		{"a workspace named for it", "/api/v0/workspaces", fmt.Sprintf(`{"agent":"shell","folder_ref":%q,"machine":%q}`, ref, m)},
	} {
		before := workspaces()
		if code, raw := post(c.path, c.body); code != http.StatusGone || !strings.Contains(raw, quoted(queue.CommandNoMode)) {
			t.Errorf("%s: %d %s, want 410 with queue.CommandNoMode", c.name, code, raw)
		}
		if workspaces() != before {
			t.Errorf("%s: the refusal made a workspace", c.name)
		}
	}
	// The way the words say: a direct workspace, a session in it, the command.
	s := x.makeSession(t, x.makeWorkspace(t, ref, m, false))
	code, st, raw := postTurnBody(t, x.env, fmt.Sprintf(`{"session":%q,"agent":"shell","prompt":"ls"}`, s))
	if code != http.StatusAccepted {
		t.Fatalf("the command in a direct session: %d %s", code, raw)
	}
	if j := turnJob(t, x.env, st.Turn); j.Spec.Isolate {
		t.Fatalf("its job: %+v, want the folder as it is", j.Spec)
	}
}
