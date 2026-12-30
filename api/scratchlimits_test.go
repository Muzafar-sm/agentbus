package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// Each limit of a turn that works in no folder of the person's (run.Grant.InFolder),
// by the token its own job gives it (jobs.TurnGrant), beside a turn of the same
// agent, on the same key, that works in one: the scratch alone is held.
func TestEachLimitOfAScratchTurn(t *testing.T) {
	t.Parallel()
	x := newTimerEnv(t)
	e := x.env
	ref, machine := e.folderRef(t, namedDir(t, "own"))
	inFolder := e.makeWorkspace(t, ref, machine, false)
	folderRunner(t, e)
	if _, err := e.store.AppendOnce(event.Event{ID: "evt_folder", Kind: event.FolderRegistered, Time: time.Now().UTC(), FolderRef: ref, Machine: machine}); err != nil {
		t.Fatal(err)
	}
	other, err := e.q.RegisterRunner(queue.DefaultTeam, "other", nil, queue.HashToken("abr_other"), &queue.Capabilities{Machine: "con_00000000000000ff", Scratch: true})
	if err != nil {
		t.Fatal(err)
	}
	start := func(body string) Started {
		t.Helper()
		code, st, raw := postTurnBody(t, e, body)
		if code != http.StatusAccepted {
			t.Fatalf("%d %s", code, raw)
		}
		startedOn(t, e, e.reporter, st.Turn) // so it has a machine
		return st
	}
	free := start(fmt.Sprintf(`{"agent":"Writer","prompt":"hi","folder_ref":%q}`, ref))
	held := start(`{"agent":"Writer","prompt":"hi"}`)
	// A session of the same agent's work, in the folder: the key alone refuses
	// neither turn there.
	code, raw := with(t, e, "tok_"+free.Turn, "POST", "/api/v0/turns", fmt.Sprintf(`{"agent":"Writer","prompt":"hi","folder_ref":%q}`, ref))
	mine := startedOf(t, code, raw)
	key := turnJob(t, e, held.Turn).Spec.AgentKey

	n := 0
	for _, c := range []struct {
		limit, method, path, body, says string
	}{
		{"it sends no turn to a session in a folder", "POST", "/api/v0/turns", fmt.Sprintf(`{"session":%q,"prompt":"hi"}`, mine.Session), turnSendFolder},
		{"it has no reply delivered to one", "POST", "/api/v0/ons", fmt.Sprintf(`{"event":"turn.completed","filter":{"session":%q},"session":%q}`, held.Session, mine.Session), turnDeliverRefused},
		{"it opens no session in a workspace not its own", "POST", "/api/v0/sessions", fmt.Sprintf(`{"workspace":%q}`, inFolder), turnWorkspaceRefused},
		{"it opens none on a folder", "POST", "/api/v0/sessions", fmt.Sprintf(`{"agent":"Writer","folder_ref":%q,"machine":%q}`, ref, machine), turnWorkspaceRefused},
		{"it makes no workspace", "POST", "/api/v0/workspaces", fmt.Sprintf(`{"folder_ref":"fld_0000000000000001","machine":%q,"mode":"direct"}`, machine), agentNoWorkspace},
		{"it names no folder by path", "POST", "/api/v0/sessions", fmt.Sprintf(`{"agent":"Writer","folder":"/x","machine":%q,"idempotency_key":"KEY"}`, machine), agentPathRefused},
		{"it asks a machine for no folder's check", "POST", "/api/v0/machine-actions", fmt.Sprintf(`{"kind":"folder.list","machine":%q,"input":{"path":"/x"}}`, machine), agentPathRefused},
		{"its own scratch opens on its own machine only", "POST", "/api/v0/sessions", fmt.Sprintf(`{"agent":"Writer","scratch":"own","machine":%q}`, other.MachineID()), scratchOtherMachine},
		{"its timer works on no folder", "POST", "/api/v0/ons", fmt.Sprintf(`{"every":"1h","key":%q,"turn":{"agent":"Writer","prompt":"hi","folder_ref":%q}}`, key, ref), turnSendFolder},
		{"its timer sends no turn to a session in a folder", "POST", "/api/v0/ons", fmt.Sprintf(`{"every":"1h","key":%q,"turn":{"agent":"Writer","prompt":"hi","session":%q}}`, key, mine.Session), turnSendFolder},
	} {
		n++
		body := strings.Replace(c.body, "KEY", fmt.Sprint("k", n), 1)
		if code, raw := with(t, e, "tok_"+held.Turn, c.method, c.path, body); code != http.StatusForbidden || !strings.Contains(raw, c.says) {
			t.Errorf("%s: %d %s, want 403 %q", c.limit, code, raw, c.says)
		}
		body = strings.Replace(c.body, "KEY", fmt.Sprint("f", n), 1)
		if code, raw := with(t, e, "tok_"+free.Turn, c.method, c.path, body); code == http.StatusForbidden {
			t.Errorf("%s: a turn in the folder is refused too: %s", c.limit, raw)
		}
	}

	// What it is shown: no folder of a machine, in the list or in the events.
	folders := func(turn string) (listed int) {
		t.Helper()
		code, raw := with(t, e, "tok_"+turn, "GET", "/api/v0/runners", "")
		var l struct{ Runners []RunnerInfo }
		if code != http.StatusOK || json.Unmarshal([]byte(raw), &l) != nil || len(l.Runners) == 0 {
			t.Fatalf("runners: %d %s", code, raw)
		}
		for _, r := range l.Runners {
			listed += len(r.Folders)
		}
		return listed
	}
	if h, f := folders(held.Turn), folders(free.Turn); h != 0 || f == 0 {
		t.Errorf("the machines' folders: %d shown to the scratch, %d to the folder's turn; want none, and some", h, f)
	}
	recs, err := e.store.After(0, store.Filter{Kinds: []string{string(event.FolderRegistered)}, Only: true}, 10)
	if err != nil || len(recs) != 1 {
		t.Fatalf("%d folder.registered (%v), want one", len(recs), err)
	}
	sees := func(turn string) bool {
		g, ok := e.api.cfg.RunnerTokens("tok_" + turn)
		if !ok {
			t.Fatal("no grant")
		}
		if g.Chain, err = e.q.Chain(queue.DefaultTeam, g.Acts); err != nil {
			t.Fatal(err)
		}
		_, ok = e.api.eventsFor(e.api.callerFor(g), "listEvents").serves(recs[0].Data)
		return ok
	}
	if sees(held.Turn) || !sees(free.Turn) {
		t.Errorf("folder.registered is served to the scratch %v, to the folder's turn %v; want no, and yes", sees(held.Turn), sees(free.Turn))
	}
	// A machine's home, once the machine is away: the read of a turn in the folder
	// gets as far as that, and waits for no runner.
	x.at = x.at.Add(24 * time.Hour)
	home := "/api/v0/folders/" + ref + "/home-files"
	if code, raw := with(t, e, "tok_"+held.Turn, "GET", home, ""); code != http.StatusForbidden || !strings.Contains(raw, homeRefused) {
		t.Errorf("it reads no machine's home: %d %s, want 403 %q", code, raw, homeRefused)
	}
	if code, raw := with(t, e, "tok_"+free.Turn, "GET", home, ""); code != http.StatusServiceUnavailable {
		t.Errorf("a turn in the folder reads its machine's home: %d %s, want 503 while it is away", code, raw)
	}
}
