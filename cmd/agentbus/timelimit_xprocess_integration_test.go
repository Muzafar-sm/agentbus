//go:build integration

package main

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// seed073 puts in home's settings.db, of a control that is stopped, what 0.7.3
// stored for a person who had set a cost cap, a time limit of 45 minutes, idle
// days and instructions (settings.TestStoreOf073IsRead).
func seed073(t *testing.T, home string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(home, "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO settings(name, value, updated) VALUES
		('permissions', '{"limits.max_cost_usd_per_tree":0.01,"limits.max_minutes_per_agent_turn":45,"workspaces.archive_idle_days":7}', '2026-12-24T00:00:00Z'),
		('instructions', '{"text":"Be brief in {session}."}', '2026-12-24T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
}

// A turn an agent asked for stops at 180 minutes, or at the timeout_minutes
// its request named, across processes: control makes the job with the limit
// and a separate runner ends it there (#487). Control starts on a store of
// 0.7.3 whose own limit was 45 minutes, which it reads past. The asked agent
// here never exits. Its runner's limit clock (AGENTBUS_TEST_TIME_LIMIT_MS)
// ends every limit at once, so the test waits on no limit's length, and a turn
// with no limit, the person's, runs on as ever. The asked turn ends failed
// with reason timeout, the asker hears that it ran past its time limit, and
// the person's next message in the shared workspace runs.
func TestXProcAskedTurnEndsAtItsTimeLimit(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ ask, why string }{
		"fixed":         {`{"agent":"claude","prompt":"do the work"}`, "it ran past its time limit of 180 minutes and was stopped"},
		"the request's": {`{"agent":"claude","prompt":"do the work","timeout_minutes":7}`, "it ran past its time limit of 7 minutes and was stopped"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			askedTurnTimesOut(t, tc.ask, tc.why)
		})
	}
}

func askedTurnTimesOut(t *testing.T, ask, why string) {
	folder := t.TempDir()
	asked := filepath.Join(t.TempDir(), "asked")
	x := startServer(t, "claude")
	x.whileStopped(func() { seed073(t, x.serverHome) })
	x.setAgentEnv(
		"ABTEST_FAKE_ASK="+ask,
		"ABTEST_FAKE_ASK_BARE=1",
		"ABTEST_FAKE_ASKED="+asked,
		// The asked agent waits for a file nobody writes: only a stop ends it.
		"ABTEST_FAKE_WAIT="+filepath.Join(t.TempDir(), "never"), "ABTEST_FAKE_WAIT_PROMPT=do the work",
		`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`,
		"AGENTBUS_TEST_TIME_LIMIT_MS=1",
	)
	asker := startAsker(t, x, folder)
	waitFor(t, "the ask", func() bool { _, err := os.Stat(asked); return err == nil })
	_, work := askedSession(t, asked)

	// The asked turn ends failed, saying it ran past its limit.
	var ended struct {
		Turn struct {
			State string `json:"state"`
			Error string `json:"error"`
		} `json:"turn"`
	}
	waitFor(t, "the asked turn's end", func() bool {
		code, b := x.get("/api/v0/turns/" + work)
		return code == 200 && json.Unmarshal(b, &ended) == nil && ended.Turn.State != "submitted" && ended.Turn.State != "working"
	})
	if ended.Turn.State != "failed" || ended.Turn.Error != why {
		t.Fatalf("the asked turn ended %s (%q), want failed (%q)", ended.Turn.State, ended.Turn.Error, why)
	}

	// The asker hears it, in those words.
	var result string
	waitFor(t, "the asked turn's result in the asking session", func() bool {
		h := x.heard(asker, work)
		if len(h) == 1 {
			result = h[0].ID
		}
		return result != ""
	})
	var told struct {
		Turn struct {
			Prompt string `json:"prompt"`
		} `json:"turn"`
	}
	if code, b := x.get("/api/v0/turns/" + result); code != 200 || json.Unmarshal(b, &told) != nil || !strings.Contains(told.Turn.Prompt, "failed ("+why+")") {
		t.Fatalf("the result the asker got: %d %s", code, b)
	}

	// The person's own turn had no limit, so it finished; and the person's
	// next message in the shared workspace runs to its end too.
	if code, st := x.startTurnX(map[string]any{"session": asker, "agent": "claude", "prompt": "next"}); code/100 != 2 {
		t.Fatalf("POST /api/v0/turns next: %d %+v", code, st)
	}
	var own []hearTurn
	waitFor(t, "the person's two turns' ends", func() bool {
		own = own[:0]
		for _, tt := range x.turnsIn(asker) {
			if tt.Origin == nil && tt.State != "submitted" && tt.State != "working" {
				own = append(own, tt)
			}
		}
		return len(own) == 2
	})
	for _, tt := range own {
		if tt.State != "completed" {
			t.Fatalf("the person's turn %s ended %s, want completed", tt.ID, tt.State)
		}
	}
}
