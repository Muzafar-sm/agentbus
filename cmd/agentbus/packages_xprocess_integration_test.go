//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An agent made from a package, across processes (control and a separate
// runner): control serves the package, the agent is made from it with with,
// and its turn on the runner is told the package's whole role, 16 KiB of it,
// as the instructions every turn gets. A wrong input is refused with its
// field named.
func TestXProcAgentFromPackageToldItsWholeRole(t *testing.T) {
	t.Parallel() // its own control, runner, registry folder and data folders; its variables go to its children only
	// The fixture registry, laid out as the registry repository is.
	reg := t.TempDir()
	if err := os.MkdirAll(filepath.Join(reg, "agents"), 0o700); err != nil {
		t.Fatal(err)
	}
	role := "Reviews a change and reports findings.\n\nRead the diff. Edit nothing.\nGive each finding a P level.\n"
	role += strings.Repeat("Check one more thing. ", (16<<10-len(role))/22)
	role = strings.TrimSpace(role)
	quoted, _ := json.Marshal(role)
	pkg := `{"package": "test_role", "kind": "agent", "version": 2, "title": "Test role",
		"description": "Reviews a change.",
		"inputs": {"type": "object", "properties": {"harness": {"type": "string", "enum": ["claude", "codex"]}}, "required": ["harness"]},
		"spec": {"name": "Test role", "description": ` + string(quoted) + `, "harness": "$inputs.harness", "access": "subscription", "mode": "direct"}}`
	if err := os.WriteFile(filepath.Join(reg, "agents", "test_role.yaml"), []byte(pkg), 0o600); err != nil {
		t.Fatal(err)
	}

	x := startServerEnv(t, []string{"AGENTBUS_TEST_PACKAGES=" + reg}, "claude")
	code, raw := x.get("/api/v0/packages?kind=agent")
	if code != 200 || !strings.Contains(string(raw), `"package":"test_role"`) || strings.Contains(string(raw), "Check one more thing") {
		t.Fatalf("the list: %d %s", code, raw)
	}
	code, raw = x.post("/api/v0/agents", map[string]any{"from": map[string]any{"package": "test_role"}, "with": map[string]any{"harness": "gemini"}})
	if code != 400 || !strings.Contains(string(raw), "with.harness: must be one of claude, codex") {
		t.Fatalf("a wrong input: %d %s", code, raw)
	}
	code, raw = x.post("/api/v0/agents", map[string]any{"from": map[string]any{"package": "test_role"}, "with": map[string]any{"harness": "claude"}})
	var made struct {
		ID          string `json:"id"`
		Description string `json:"description"`
		Mode        string `json:"mode"`
		From        *struct {
			Kind, Package string
			Version       int
		} `json:"from"`
	}
	if code != 201 || json.Unmarshal(raw, &made) != nil || made.ID == "" || made.Description != role || made.Mode != "direct" ||
		made.From == nil || made.From.Package != "test_role" || made.From.Version != 2 {
		t.Fatalf("made from the package: %d %.300s", code, raw)
	}

	report := filepath.Join(t.TempDir(), "report")
	x.setAgentEnv("ABTEST_FAKE_OUT="+report, `ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"pkg"}`)
	x.addRunner("far", t.TempDir())
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": made.ID, "folder_ref": fs[0].Ref, "machine": fs[0].Machine, "prompt": "review it"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("the turn: %d %+v", code, st)
	}
	x.waitTurnEnd(st.Turn, "completed")
	args := strings.Join(readReport(t, report).Args, "\n")
	if !strings.Contains(args, `You are the AgentBus agent "Test role". What you are for: `+role) {
		t.Fatalf("the turn was not told its whole role (%d bytes); its args are %d bytes", len(role), len(args))
	}
}
