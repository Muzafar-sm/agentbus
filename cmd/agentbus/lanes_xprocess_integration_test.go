//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

// The person's turns are not counted, through control and a separate runner:
// with one delegated place on the machine's row, three turns sent to three
// sessions all run at once. The runner is started with -capacity 1, retired in
// 0.6.11: it starts, and the flag changes nothing. GET /api/v0/runners says
// how the delegated lane stands, and a change of the machine's turns at once
// shows there at once, with no restart of either process. The order
// inside one workspace (the person's message ahead of queued builders) is
// control's alone, tested in queue/lanes_test.go and, with a runner over HTTP,
// TestPersonsMessageGoesAheadOfAskedBuilders.
func TestXProcPersonsTurnsStartAtOnce(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	x := &xproc{t: t, bin: agentbusBinary(t), serverHome: t.TempDir(), agentEnv: fakeLoginVars(t)}
	env := append(ownEnv(t).Environ(), usedHome(t, x.serverHome))
	addr := x.spawn(t, "server", []string{"server", "-listen", "127.0.0.1:0", "-replay=false"}, env, reListening)
	x.base, x.tok = "http://"+addr, readToken(t, x.serverHome)
	release := filepath.Join(t.TempDir(), "release")
	t.Cleanup(func() { os.WriteFile(release, nil, 0o600) })
	x.setAgentEnv("ABTEST_FAKE_WAIT="+release, `ABTEST_FAKE_STDOUT={"type":"result","session_id":"lanes-test","result":"done"}`)
	runnerHome := t.TempDir()
	signInRunner(t, x.base, x.tok, runnerHome, "far")
	fakeDir := fakeAgentDir(t)
	runnerEnv := append(ownEnv(t).Environ(), runnerFolderEnv(runnerHome),
		"PATH="+fakeDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"ABTEST_FAKE_AGENT=1", "ANTHROPIC_BASE_URL=", "OPENAI_BASE_URL=", "CODEX_HOME="+t.TempDir())
	runnerEnv = append(runnerEnv, x.agentEnv...)
	x.spawn(t, "runner:far", []string{"runner", "-server", x.base, "-name", "far", "-capacity", "1", "-folder", folder, "-replay=false"}, runnerEnv, reRunnerReady)
	x.waitFolders(1)
	f := x.folders()[0]
	// Copy turns go to a runner once it has reported its wall: what is
	// timed below is the turns starting at once, not the runner's start.
	waitWallReport(t, x, "far")
	type lane struct {
		AtOnce  int `json:"at_once"`
		Busy    int `json:"busy"`
		Waiting int `json:"waiting"`
	}
	type row struct {
		ID          string `json:"id"`
		Capacity    int    `json:"capacity"`
		CapacitySet bool   `json:"capacity_set"`
		Inventory   struct {
			Turns struct {
				Total int `json:"total"`
			} `json:"turns"`
			CPUs int `json:"cpus"`
		} `json:"inventory"`
		Delegated lane `json:"delegated"`
	}
	runners := func() (lane, row) {
		code, raw := x.get("/api/v0/runners")
		var l struct {
			Runners   []row `json:"runners"`
			Delegated lane  `json:"delegated"`
		}
		if code != 200 || json.Unmarshal(raw, &l) != nil || len(l.Runners) != 1 {
			t.Fatalf("runners: %d %s", code, raw)
		}
		return l.Delegated, l.Runners[0]
	}
	// -capacity 1 changed nothing: the machine holds its default from its
	// own CPUs.
	_, r0 := runners()
	if want := min(max(r0.Inventory.CPUs/2, 2), 8); r0.Inventory.CPUs < 1 || r0.Capacity != want || r0.CapacitySet || r0.Inventory.Turns.Total != want {
		t.Fatalf("a runner started with -capacity 1: %+v, want its default from its CPUs", r0)
	}
	if code, raw := x.do("PUT", "/api/v0/runners/"+r0.ID+"/turns-at-once", map[string]any{"turns_at_once": 1}); code != 200 {
		t.Fatalf("set 1 at once: %d %s", code, raw)
	}

	var turns []string
	for i := range 3 {
		code, turn := x.startTurnX(map[string]any{"machine": f.Machine, "folder_ref": f.Ref, "agent": "claude", "prompt": "p" + strconv.Itoa(i)})
		if code/100 != 2 || turn.Turn == "" {
			t.Fatalf("turn %d: %d %+v", i, code, turn)
		}
		turns = append(turns, turn.Turn)
	}
	running := func() int {
		n := 0
		for _, id := range turns {
			code, raw := x.get("/api/v0/turns/" + id)
			var s struct {
				Turn struct {
					State string `json:"state"`
				} `json:"turn"`
			}
			if code != 200 || json.Unmarshal(raw, &s) != nil {
				t.Fatalf("turn %s: %d %s", id, code, raw)
			}
			if s.Turn.State == "working" {
				n++
			}
		}
		return n
	}
	waitFor(t, "the person's three turns to run at once", func() bool { return running() == 3 })

	all, one := runners()
	if all != (lane{}) || one.Delegated != (lane{AtOnce: 1}) || one.Capacity != 1 || !one.CapacitySet {
		t.Fatalf("runners: %+v, runner %+v; want 1 at once, none busy or waiting", all, one)
	}
	// A change shows at once, with no restart of either process.
	if code, raw := x.do("PUT", "/api/v0/runners/"+one.ID+"/turns-at-once", map[string]any{"turns_at_once": 3}); code != 200 {
		t.Fatalf("set 3 at once: %d %s", code, raw)
	}
	if _, one := runners(); one.Delegated.AtOnce != 3 || one.Capacity != 3 {
		t.Fatalf("after the change: %+v, want 3 at once", one)
	}
	if code, raw := x.do("PUT", "/api/v0/runners/"+one.ID+"/turns-at-once", map[string]any{"turns_at_once": 65}); code != 400 {
		t.Fatalf("65 at once: %d %s, want 400", code, raw)
	}
	os.WriteFile(release, nil, 0o600)
	waitFor(t, "the turns to end", func() bool { return running() == 0 })
}
