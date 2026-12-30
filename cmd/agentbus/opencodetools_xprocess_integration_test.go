//go:build integration

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/testwait"
)

// An opencode turn outside the box, on a runner of its own process, allows
// exactly the tools control lists for it (tools.listed), each by its whole
// name. No rule of it matches a tool of a server the person named
// agentbus_reports, so their own rule for that server decides.
func TestXProcOpencodeAllowsOnlyAgentBusTools(t *testing.T) {
	t.Parallel()
	x := startServer(t)
	x.setModelKey("openrouter", testORKey)
	code, raw := x.post("/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "GLM", "harness": "opencode",
		"access": "openrouter", "model": "z-ai/glm-5.3-flash", "key_env": "AB_TEST_OR_KEY"})
	var ag struct{ ID string }
	if code != http.StatusCreated || json.Unmarshal(raw, &ag) != nil || ag.ID == "" {
		t.Fatalf("save the agent: %d %s", code, raw)
	}
	report := filepath.Join(t.TempDir(), "report")
	x.setAgentEnv("ABTEST_FAKE_OUT="+report, "ABTEST_FAKE_STDOUT=done")
	x.addRunner("far", t.TempDir())
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": ag.ID, "folder_ref": fs[0].Ref, "machine": fs[0].Machine, "prompt": "hello"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("start: %d %+v", code, st)
	}
	var rep fakeReport
	testwait.Until(t, "the agent's report", func() bool {
		b, err := os.ReadFile(report)
		return err == nil && json.Unmarshal(b, &rep) == nil
	})
	cfgText, _ := envValue(rep.Env, "OPENCODE_CONFIG_CONTENT")
	var cfg struct {
		Agent map[string]struct {
			Permission map[string]any
		}
	}
	if err := json.Unmarshal([]byte(cfgText), &cfg); err != nil {
		t.Fatalf("opencode's config: %v", err)
	}
	var listed []string
	testwait.Until(t, "tools.listed", func() bool {
		_, b := x.get("/api/v0/sessions/" + st.Session + "/events")
		var page struct{ Events []event.Event }
		if json.Unmarshal(b, &page) != nil {
			return false
		}
		for _, e := range page.Events {
			if e.Kind == event.ToolsListed {
				listed = e.Tools
			}
		}
		return listed != nil
	})
	if !slices.Contains(listed, "call_api") {
		t.Fatalf("control listed %q", listed)
	}
	perm := cfg.Agent["agentbus"].Permission
	allowed := func(tool string) bool {
		for rule := range perm {
			if ok, _ := path.Match(rule, tool); ok {
				return true
			}
		}
		return false
	}
	for _, n := range listed {
		if perm["agentbus_"+n] != "allow" {
			t.Errorf("%s is not allowed: %v", n, perm)
		}
	}
	for _, theirs := range []string{"agentbus_reports_read", "agentbus_reports_call_api"} {
		if allowed(theirs) {
			t.Errorf("a rule of the turn's decides the person's %s: %v", theirs, perm)
		}
	}
}
