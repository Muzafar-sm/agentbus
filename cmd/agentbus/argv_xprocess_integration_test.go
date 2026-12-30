//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/testwait"
)

// A Claude turn on a separate runner carries no secret and no prompt on its
// command line, which on macOS any process of the same user reads: not its
// prompt, not its instructions, not its turn token, and not the gateway's
// settings with the turn in their path. They reach it in files of the turn's
// own, and its prompt on stdin, and the files go when the turn ends.
func TestXProcClaudeArgvHoldsNoSecretOrPrompt(t *testing.T) {
	t.Parallel()
	const prompt, purpose = "zz-xproc-prompt-marker", "zz-xproc-purpose-marker"
	x := startServer(t, "claude")
	report, release := filepath.Join(t.TempDir(), "report"), filepath.Join(t.TempDir(), "release")
	x.setAgentEnv("ABTEST_FAKE_OUT="+report, "ABTEST_FAKE_WAIT="+release, "ABTEST_FAKE_STDOUT=done")
	x.addRunner("far", t.TempDir())
	code, raw := x.post("/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "marked", "harness": "claude",
		"access": "subscription", "description": purpose})
	var a struct{ ID string }
	if code != 201 || json.Unmarshal(raw, &a) != nil || a.ID == "" {
		t.Fatalf("save agent: %d %s", code, raw)
	}
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": a.ID, "folder_ref": fs[0].Ref, "machine": fs[0].Machine, "prompt": prompt})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("start turn: %d %+v", code, st)
	}
	var rep fakeReport
	testwait.Until(t, "the turn's report", func() bool {
		raw, err := os.ReadFile(report)
		return err == nil && json.Unmarshal(raw, &rep) == nil && rep.ToolsToken != ""
	})
	argv := strings.Join(rep.Argv, "\x00")
	for what, v := range map[string]string{"prompt": prompt, "instructions": purpose, "turn token": rep.ToolsToken,
		"gateway settings": "ANTHROPIC_BASE_URL", "turn's gateway path": "/t/" + st.Turn} {
		if strings.Contains(argv, v) {
			t.Errorf("the %s is on the command line: %q", what, rep.Argv)
		}
	}
	// What it read: the prompt on stdin, and the settings and instructions
	// in its files, so the turn still had all of it.
	if n := len(rep.Args); n == 0 || rep.Args[n-1] != prompt {
		t.Errorf("the prompt did not reach the agent on stdin: %q", rep.Args)
	}
	var files []string
	settings, instructions := false, false
	for p, v := range rep.Files {
		files = append(files, p)
		settings = settings || strings.Contains(v, "/t/"+st.Turn)
		instructions = instructions || strings.Contains(v, purpose)
		if strings.Contains(v, rep.ToolsToken) {
			t.Errorf("a file of the turn's holds its token: %s", p)
		}
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v, mode %v, want 0600", p, err, fi)
		}
		if di, err := os.Stat(filepath.Dir(p)); err != nil || di.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, want a folder of 0700", filepath.Dir(p), err)
		}
	}
	if !settings || !instructions {
		t.Errorf("the files hold the gateway settings %t and the instructions %t: %q", settings, instructions, files)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	x.waitTurnEnd(st.Turn, "completed")
	// The turn's files go with it: once its run.ended is stored.
	for _, p := range files {
		testwait.Until(t, "the turn's file "+p+" to go", func() bool {
			_, err := os.Stat(filepath.Dir(p))
			return os.IsNotExist(err)
		})
	}
}
