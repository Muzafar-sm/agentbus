package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/store"
)

// reportEnv is a jobs env with two runners that have reported: the env's
// own reporter, holding the folders e.folderRef registers, and "mac", a
// runner enrolled over the runner protocol whose report holds CLIs and a
// folder of its own machine.
func reportEnv(t *testing.T) (e *env, mac jobs.Enrolled, held, other string) {
	t.Helper()
	e = newJobsEnv(t)
	held, _ = e.folderRef(t, t.TempDir())
	other, _ = e.folderRef(t, t.TempDir())
	r := e.req(t, "POST", "/api/v0/runner/register", strings.NewReader(`{"name":"mac","capacity":2,"protocol":26,"capabilities":{"os":"darwin","arch":"arm64","machine":"con_fedcba9876543210"}}`))
	r.Header.Set("Authorization", "Bearer "+enrollTok)
	resp, raw := do(t, r)
	if resp.StatusCode != http.StatusCreated || json.Unmarshal([]byte(raw), &mac) != nil {
		t.Fatalf("register: %d %s", resp.StatusCode, raw)
	}
	hb := e.req(t, "POST", "/api/v0/runner/heartbeat", strings.NewReader(`{"capacity":2,"protocol":26,"generation":7,"probed":true,"capabilities":{"os":"darwin","arch":"arm64","machine":"con_fedcba9876543210",`+
		`"inventory":{"turns":{"total":2},"folder_jobs":{"total":4},"cpus":4},`+
		`"folders":[{"ref":"fld_00000000000000aa","name":"site","method":"clone"}],`+
		`"clis":[{"name":"claude","installed":true,"version":"2.1.319","login":"yes"},{"name":"codex","installed":true,"version":"0.9.0","login":"no"}]}}`))
	hb.Header.Set("Authorization", "Bearer "+mac.Token)
	if resp, raw := do(t, hb); resp.StatusCode != http.StatusOK {
		t.Fatalf("report: %d %s", resp.StatusCode, raw)
	}
	return e, mac, held, other
}

// getAs reads path with bearer tok, which must answer 200.
func getAs(t *testing.T, e *env, tok, path string) string {
	t.Helper()
	code, raw := callAs(t, e, tok, "GET", path, "")
	if code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, code, raw)
	}
	return raw
}

// GET /api/v0/runners/{id} is the runner's row of GET /api/v0/runners, byte
// for byte, for every caller: the owner, and a Copy turn whose folders
// section holds only its own workspace's folder.
func TestRunnerRouteIsItsRow(t *testing.T) {
	t.Parallel()
	e, mac, held, other := reportEnv(t)
	withAgents(t, e)
	grants := map[string]run.Grant{}
	e.api.cfg.RunnerTokens = fakeTurns(e.store, grants)
	s := e.makeSession(t, e.makeWorkspace(t, held, e.fr.Machine(), true))
	grants["tok_copy"] = run.Grant{Session: s, Turn: "t_copy", Root: s}

	for _, tok := range []string{token, "tok_copy"} {
		var list struct {
			Runners []json.RawMessage `json:"runners"`
		}
		if raw := getAs(t, e, tok, "/api/v0/runners"); json.Unmarshal([]byte(raw), &list) != nil || len(list.Runners) != 2 {
			t.Fatalf("GET /api/v0/runners: %s", raw)
		}
		for _, row := range list.Runners {
			var v RunnerInfo
			if err := json.Unmarshal(row, &v); err != nil {
				t.Fatal(err)
			}
			one := getAs(t, e, tok, "/api/v0/runners/"+v.ID)
			if !bytes.Equal(bytes.TrimSpace([]byte(one)), row) {
				t.Errorf("%s: GET /api/v0/runners/%s\n%s\nis not its row\n%s", tok, v.ID, one, row)
			}
			if v.ID == mac.Runner.ID && (v.Generation != 7 || (tok == token && len(v.Folders) != 1)) {
				t.Errorf("%s: mac's generation %d and folders %+v, want 7 and its one folder", tok, v.Generation, v.Folders)
			}
			if v.ID == e.reporter {
				var refs []string
				for _, f := range v.Folders {
					refs = append(refs, f.Ref)
				}
				want := []string{held, other}
				if tok == "tok_copy" {
					want = []string{held} // its reach, as GET /api/v0/folders holds it
				}
				if !sameSet(refs, want) || v.Generation == 0 {
					t.Errorf("%s: the reporter's folders %v (generation %d), want %v", tok, refs, v.Generation, want)
				}
			}
		}
	}
	for _, id := range []string{"run_ffffffffffffffff", "pending"} {
		if code, raw := callAs(t, e, token, "GET", "/api/v0/runners/"+id, ""); code != http.StatusNotFound {
			t.Errorf("GET /api/v0/runners/%s: %d %s", id, code, raw)
		}
	}
	// A connector of a build before 0.5 on a machine a runner reports is not
	// in the list, so it is not served by id either.
	old, err := e.q.RegisterRunner(queue.DefaultTeam, "old", nil, queue.HashToken(queue.NewID("tok_")),
		&queue.Capabilities{Role: queue.RoleConnector, Machine: "con_fedcba9876543210"})
	if err != nil {
		t.Fatal(err)
	}
	if code, raw := callAs(t, e, token, "GET", "/api/v0/runners/"+old.ID, ""); code != http.StatusNotFound {
		t.Errorf("a hidden connector: %d %s", code, raw)
	}
}

// GET /api/v0/harnesses and GET /api/v0/folders are views of the runners'
// reports: each row of theirs is the matching section's row of a runner in
// GET /api/v0/runners, for the owner and for a Copy turn alike, and they
// hold nothing the reports do not.
func TestViewsReadTheRunnerReport(t *testing.T) {
	t.Parallel()
	e, _, held, _ := reportEnv(t)
	withAgents(t, e)
	grants := map[string]run.Grant{}
	e.api.cfg.RunnerTokens = fakeTurns(e.store, grants)
	s := e.makeSession(t, e.makeWorkspace(t, held, e.fr.Machine(), true))
	grants["tok_copy"] = run.Grant{Session: s, Turn: "t_copy", Root: s}

	for _, tok := range []string{token, "tok_copy"} {
		var runners struct {
			Runners []struct {
				ID        string            `json:"id"`
				Name      string            `json:"name"`
				Online    bool              `json:"online"`
				Harnesses []json.RawMessage `json:"harnesses"`
				Folders   []json.RawMessage `json:"folders"`
			} `json:"runners"`
		}
		if err := json.Unmarshal([]byte(getAs(t, e, tok, "/api/v0/runners")), &runners); err != nil {
			t.Fatal(err)
		}
		// Every folder row of every report, in report order: the view lists
		// each machine's folder once, from the first report that holds it.
		var sections []json.RawMessage
		for _, rn := range runners.Runners {
			sections = append(sections, rn.Folders...)
		}
		var folders struct {
			Folders []json.RawMessage `json:"folders"`
		}
		if err := json.Unmarshal([]byte(getAs(t, e, tok, "/api/v0/folders")), &folders); err != nil {
			t.Fatal(err)
		}
		if len(folders.Folders) == 0 || len(folders.Folders) != len(sections) {
			t.Fatalf("%s: %d folders in the view, %d in the reports", tok, len(folders.Folders), len(sections))
		}
		for i := range sections {
			if !bytes.Equal(folders.Folders[i], sections[i]) {
				t.Errorf("%s: folder %d of the view\n%s\nis not the report's\n%s", tok, i, folders.Folders[i], sections[i])
			}
		}

		// Each harness's runners[] row is that runner's harnesses row, with
		// the runner named; none is from anywhere else.
		var hs HarnessList
		if err := json.Unmarshal([]byte(getAs(t, e, tok, "/api/v0/harnesses")), &hs); err != nil {
			t.Fatal(err)
		}
		rows := 0
		for _, h := range hs.Harnesses {
			for _, rh := range h.Runners {
				rows++
				found := false
				for _, rn := range runners.Runners {
					if rn.ID != rh.Runner {
						continue
					}
					for _, raw := range rn.Harnesses {
						var p RunnerProbe
						if json.Unmarshal(raw, &p) != nil || p.Name != h.Name {
							continue
						}
						found = true
						view := RunnerProbe{Name: h.Name, Found: rh.Found, Version: rh.Version, SignedIn: rh.SignedIn, LoginReading: rh.LoginReading}
						if !reflect.DeepEqual(view, p) || rh.Name != rn.Name || !rn.Online {
							t.Errorf("%s: %s on %s: the view %+v, the report %+v", tok, h.Name, rn.Name, view, p)
						}
					}
				}
				if !found {
					t.Errorf("%s: %s on runner %s is in no report", tok, h.Name, rh.Runner)
				}
			}
		}
		if rows != 2 {
			t.Errorf("%s: %d harness rows, want mac's two", tok, rows)
		}
	}
}

// The folders section of GET /api/v0/runners shows a turn token the folders
// its reach holds, as GET /api/v0/folders does, in every mode: a Direct
// turn's machine whole, a Copy turn's own workspace's folder.
func TestRunnerFoldersHeldToReach(t *testing.T) {
	t.Parallel()
	e, _, held, other := reportEnv(t)
	withAgents(t, e)
	grants := map[string]run.Grant{}
	e.api.cfg.RunnerTokens = fakeTurns(e.store, grants)
	for _, mode := range []string{store.ModeDirect, store.ModeCopy} {
		s := e.makeSession(t, e.makeWorkspace(t, held, e.fr.Machine(), mode == store.ModeCopy))
		grants["tok_"+mode] = run.Grant{Session: s, Turn: "t_" + mode, Root: s}
	}
	for tok, want := range map[string][]string{
		token:        {held, other, "fld_00000000000000aa"},
		"tok_direct": {held, other, "fld_00000000000000aa"},
		"tok_copy":   {held},
	} {
		var list RunnerList
		if err := json.Unmarshal([]byte(getAs(t, e, tok, "/api/v0/runners")), &list); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, rn := range list.Runners {
			for _, f := range rn.Folders {
				got = append(got, f.Ref)
			}
		}
		if !sameSet(got, want) {
			t.Errorf("%s sees folders %v, want %v", tok, got, want)
		}
	}
}

// sameSet says a and b hold the same strings, in any order.
func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	n := map[string]int{}
	for _, s := range a {
		n[s]++
	}
	for _, s := range b {
		if n[s] == 0 {
			return false
		}
		n[s]--
	}
	return true
}
