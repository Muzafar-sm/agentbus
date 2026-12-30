package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
)

// postTurnBody posts body to POST /api/v0/turns and answers its reply.
func postTurnBody(t *testing.T, e *env, body string) (int, Started, string) {
	t.Helper()
	resp, raw := do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(body)))
	var st Started
	_ = json.Unmarshal([]byte(raw), &st)
	return resp.StatusCode, st, raw
}

// namedDir is a new folder whose last path part is name, for a folder of
// that name in the machine's report.
func namedDir(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// otherMachine is a second machine, named name, whose report lists folders:
// a row on the queue, as its runner's own report makes one. Its id is
// machine.
func otherMachine(t *testing.T, e *env, name, machine string, folders ...queue.FolderInfo) {
	t.Helper()
	c := &queue.Capabilities{Machine: machine, Folders: folders}
	r, err := e.q.RegisterRunner(queue.DefaultTeam, name, nil, queue.HashToken(queue.NewID("tok_")), c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.q.RunnerBeat(r.ID, queue.Beat{Generation: 1, Report: c, Probed: true}); err != nil {
		t.Fatal(err)
	}
}

// machineName is the name GET /api/v0/runners lists machine by.
func machineName(t *testing.T, e *env, machine string) string {
	t.Helper()
	r, err := e.q.Machine(queue.DefaultTeam, machine)
	if err != nil {
		t.Fatal(err)
	}
	return r.Name
}

// turnJob is the queued job of turn.
func turnJob(t *testing.T, e *env, turn string) queue.Job {
	t.Helper()
	j, err := e.q.JobByTurn(queue.DefaultTeam, turn)
	if err != nil {
		t.Fatalf("job of %s: %v", turn, err)
	}
	return j
}

// A first turn names its agent and its folder by name, in one call, and
// gets the turn the ids would have started. The names are read from the
// record: the job holds the ids. Its key is matched on the request as sent
// (turnFingerprint), so the same idempotency_key sent again with the ids is
// another request, 409, as the names are not read again for a retry; the
// names sent again answer the turn (existing).
func TestTurnByNamesRunsAsByIDsAndItsKeyIsTheRequestAsSent(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	copier := saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Copier Bot","harness":"claude","access":"subscription","mode":"direct"}`)
	ref, machine := e.folderRef(t, namedDir(t, "solo"))

	code, byName, raw := postTurnBody(t, e, `{"agent":"copier bot","folder":"solo","prompt":"hi","idempotency_key":"names-1"}`)
	if code != http.StatusAccepted || byName.Session == "" || byName.Turn == "" || byName.Existing {
		t.Fatalf("by names: %d %s", code, raw)
	}
	j := turnJob(t, e, byName.Turn)
	if j.Spec.FolderRef != ref || j.Spec.Machine != machine || j.Spec.AgentID != copier.ID || j.Session != byName.Session {
		t.Fatalf("by names: job spec %+v, want folder %s on %s, agent %s", j.Spec, ref, machine, copier.ID)
	}
	ws := workspaceRecord(t, e, string(j.Spec.Workspace))
	if ws.FolderRef != ref || ws.Mode != "direct" {
		t.Fatalf("by names: workspace %+v, want the folder %s itself", ws, ref)
	}

	byID := fmt.Sprintf(`{"agent":%q,"folder_ref":%q,"prompt":"hi","idempotency_key":"names-1"}`, copier.ID, ref)
	if code, _, raw := postTurnBody(t, e, byID); code != http.StatusConflict {
		t.Fatalf("by ids with the same key: %d %s, want 409", code, raw)
	}
	code, again, raw := postTurnBody(t, e, `{"agent":"copier bot","folder":"solo","prompt":"hi","idempotency_key":"names-1"}`)
	if code != http.StatusAccepted || again.Turn != byName.Turn || again.Session != byName.Session || !again.Existing {
		t.Fatalf("by names again: %d %s, want turn %s (existing)", code, raw, byName.Turn)
	}

	// A later turn of the session names its agent by name too.
	code, next, raw := postTurnBody(t, e, fmt.Sprintf(`{"session":%q,"agent":"Copier Bot","prompt":"more"}`, byName.Session))
	if code != http.StatusAccepted || turnJob(t, e, next.Turn).Spec.AgentID != copier.ID {
		t.Fatalf("a later turn by the agent's name: %d %s", code, raw)
	}
}

// Two folders of one name on two machines: without on the turn is 409,
// naming both, and nothing is made; on (a machine's name or its id) picks
// one.
func TestTurnFolderNameOnTwoMachines(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	copier := saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Copier","harness":"claude","access":"subscription","mode":"direct"}`)
	here, m1 := e.folderRef(t, namedDir(t, "proj"))
	const m2, there = "con_00000000000000b2", "fld_00000000000000b2"
	otherMachine(t, e, "build-vm", m2, queue.FolderInfo{Ref: there, Name: "proj"})
	turn := func(on string) string {
		return fmt.Sprintf(`{"agent":%q,"folder":"proj","on":%q,"prompt":"hi"}`, copier.ID, on)
	}

	sessions := countKindAPI(t, e, event.SessionCreated)
	code, _, raw := postTurnBody(t, e, fmt.Sprintf(`{"agent":%q,"folder":"proj","prompt":"hi"}`, copier.ID))
	if code != http.StatusConflict || !strings.Contains(raw, here) || !strings.Contains(raw, there) ||
		!strings.Contains(raw, m1) || !strings.Contains(raw, m2) || !strings.Contains(raw, `\"build-vm\"`) {
		t.Fatalf("a name on two machines: %d %s, want 409 naming both folders and machines", code, raw)
	}
	if n := countKindAPI(t, e, event.SessionCreated); n != sessions {
		t.Fatalf("a refused turn made %d sessions", n-sessions)
	}

	for _, c := range []struct{ on, ref, machine string }{
		{"build-vm", there, m2},           // the other machine, by name
		{m2, there, m2},                   // by id
		{m1, here, m1},                    // this one, by id
		{machineName(t, e, m1), here, m1}, // and by name
	} {
		code, st, raw := postTurnBody(t, e, turn(c.on))
		if code != http.StatusAccepted {
			t.Fatalf("on %s: %d %s", c.on, code, raw)
		}
		if j := turnJob(t, e, st.Turn); j.Spec.FolderRef != c.ref || j.Spec.Machine != c.machine {
			t.Fatalf("on %s: job on %s %s, want %s %s", c.on, j.Spec.FolderRef, j.Spec.Machine, c.ref, c.machine)
		}
	}
}

// An agent, a folder or a machine no name or id matches is refused with
// fixed wording that names it, before anything is made; so are the shapes
// a name cannot have.
func TestTurnUnknownNames(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	copier := saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Copier","harness":"claude","access":"subscription","mode":"direct"}`)
	ref, _ := e.folderRef(t, namedDir(t, "solo"))
	sessions := countKindAPI(t, e, event.SessionCreated)
	long := strings.Repeat("x", 300)

	for _, c := range []struct {
		name, body string
		code       int
		want       string
	}{
		{"unknown agent name", `{"agent":"Nobody Here","folder":"solo","prompt":"hi"}`, 400,
			`agent \"Nobody Here\" is not a saved agent's id or name; GET /api/v0/agents lists them`},
		{"unknown agent, id-shaped", `{"agent":"nobody","folder":"solo","prompt":"hi"}`, 400,
			`agent \"nobody\" is not a saved agent; GET /api/v0/agents lists them`},
		{"unknown folder name", fmt.Sprintf(`{"agent":%q,"folder":"nope","prompt":"hi"}`, copier.ID), 400,
			`no folder named \"nope\"; GET /api/v0/folders lists them`},
		{"unknown folder on a machine", fmt.Sprintf(`{"agent":"Copier","folder":"nope","on":%q,"prompt":"hi"}`, e.fr.Machine()), 400,
			`no folder named \"nope\" on machine \"` + e.fr.Machine() + `\"`},
		{"unknown machine", `{"agent":"Copier","folder":"solo","on":"mars","prompt":"hi"}`, 400,
			`no machine has the name or id \"mars\"; GET /api/v0/runners lists them`},
		{"a folder on no machine named", fmt.Sprintf(`{"agent":"Copier","folder_ref":%q,"on":"mars","prompt":"hi"}`, ref), 400,
			`no machine has the name or id \"mars\"`},
		{"a path is no name", `{"agent":"Copier","folder":"/srv/solo","prompt":"hi"}`, 400, badTurnFolder},
		{"too long a folder name", `{"agent":"Copier","folder":"` + long + `","prompt":"hi"}`, 400, badTurnFolder},
		{"too long an agent name", `{"agent":"` + long + `","folder":"solo","prompt":"hi"}`, 400, badAgentName},
		{"folder and session", `{"session":"s1","agent":"Copier","folder":"solo","prompt":"hi"}`, 400, turnFolderAndSession},
		{"folder with no agent", `{"folder":"solo","prompt":"hi"}`, 400, turnFolderNoAgent},
		{"folder and folder_ref", fmt.Sprintf(`{"agent":"Copier","folder":"solo","folder_ref":%q,"prompt":"hi"}`, ref), 400, turnFolderBoth},
		{"on alone", `{"session":"s1","agent":"Copier","on":"mars","prompt":"hi"}`, 400, turnOnAlone},
		{"a bad prompt makes no session", `{"agent":"Copier","folder":"solo","prompt":""}`, 400, ""},
	} {
		code, _, raw := postTurnBody(t, e, c.body)
		if code != c.code || !strings.Contains(raw, c.want) {
			t.Errorf("%s: %d %s, want %d with %s", c.name, code, raw, c.code, c.want)
		}
	}
	if n := countKindAPI(t, e, event.SessionCreated); n != sessions {
		t.Fatalf("refused turns made %d sessions", n-sessions)
	}
}
