//go:build integration

package main

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/harness"
	engine "github.com/staysup/agentbus/run"
)

// An agent whose program is older than a turn runs on is refused with 400 and
// a reply that says the version found, the one needed and how to install it,
// as a missing program is. Before, opencode 1.19.6 took the turn and ended it
// with its own usage text, since 1.x takes no --standalone (#347). The
// program here is the fake agent, which answers --version from
// ABTEST_FAKE_VERSION.
func TestRunOldProgramIsRefused(t *testing.T) {
	t.Parallel()
	const want = "agent opencode cannot start: the opencode on this machine is version 1.19.6, and a turn needs OpenCode 2 or later. " +
		"Install OpenCode 2 or later (curl -fsSL https://opencode.ai/v2/install | bash), then try again."
	for _, tc := range []struct {
		version string
		refused bool
	}{{"1.19.6", true}, {"2.1.1", false}} {
		t.Run(tc.version, func(t *testing.T) {
			ownEnv(t).Setenv("ABTEST_FAKE_VERSION", tc.version)
			home := t.TempDir()
			svc := openRouterService(t, home, "http://127.0.0.1:1/api")
			tok := readToken(t, home)
			code, ag := sendAPI(t, svc, tok, "POST", "/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "OC",
				"harness": "opencode", "access": "openrouter", "model": "deepseek/deepseek-v4.1-flash", "key_env": "AB_TEST_OR_KEY"})
			if code != http.StatusCreated {
				t.Fatalf("create: %d %v", code, ag)
			}
			code, out, raw := postRun(t, svc, tok, map[string]any{"agent": ag["id"], "folder": t.TempDir(), "prompt": "hi"})
			if tc.refused {
				if msg, _ := out["error"].(string); code != http.StatusBadRequest || msg != want {
					t.Fatalf("%d %s, want 400 %q", code, raw, want)
				}
				return
			}
			session, _ := out["session"].(string)
			if code/100 != 2 || session == "" || strings.Contains(raw, "cannot start") {
				t.Fatalf("%d %s, want the turn started", code, raw)
			}
			waitClosed(t, svc.store, session)
		})
	}
}

// A turn's start reads its program's version from the runner's probe and
// starts no program for it (#347, #349). It asks the program itself only
// when the probe read no version or one that says too old, and then in the
// environment the launch hands the turn: the service's own value of the
// harness's endpoint variable does not reach the program there either. A
// refusal names the program's own answer. A harness that names no oldest
// version is never asked. The program here is a script that writes the
// environment of its --version.
func TestOldProgramIsReadFromTheProbe(t *testing.T) {
	t.Parallel()
	oc, _ := harness.Get("opencode")
	v := oc.Info().OwnEndpointEnv
	for _, tc := range []struct {
		name          string
		agent         string
		probed        string // the probe's reading
		answers       string // what the program says now
		asked, refuse bool
	}{
		{"the probe read a version new enough", "opencode", "2.1.1", "1.19.6", false, false},
		{"no reading, the program is too old", "opencode", "", "1.19.6", true, true},
		{"no reading, the program is new enough", "opencode", "", "2.1.1", true, false},
		{"the probe read too old, and it still is", "opencode", "1.5.0", "1.19.6", true, true},
		{"the probe read too old, installed since", "opencode", "1.19.6", "2.1.1", true, false},
		{"a harness that names no oldest version", "claude", "", "1.19.6", false, false},
		{"the probe read a preview build", "opencode", "0.0.0-beta-19507", "1.19.6", false, false},
		{"no reading, the program is a preview build", "opencode", "", "0.0.0-dev-1439", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			seen, bin := filepath.Join(dir, "seen"), filepath.Join(dir, tc.agent)
			script := "#!/bin/sh\nenv > \"$ABTEST_VERSION_ENV_CAPTURE\"\necho " + tc.answers + "\n"
			if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			parent := []string{"PATH=" + os.Getenv("PATH"), "KEPT=yes", "ABTEST_VERSION_ENV_CAPTURE=" + seen, v + "=the service's own"}
			wire := wireAgent(func(string) string { return "k" }, func() []string { return parent },
				func(string) (string, error) { return bin, nil },
				func(name string) string {
					if name != tc.agent {
						t.Errorf("the probe was read for %q, want %q", name, tc.agent)
					}
					return tc.probed
				})
			acc := engine.Access{Kind: harness.OpenRouter, KeyEnv: "OPENROUTER_API_KEY", Model: "deepseek/deepseek-v4.1-flash"}
			_, err := wire(tc.agent, "http://127.0.0.1:8787/s/s1/t/t1", acc)
			want := ""
			if tc.refuse {
				want = oldProgram(tc.agent, oc.Info(), tc.answers)
			}
			if got := fmt.Sprint(err); (err == nil) == tc.refuse || (tc.refuse && got != want) {
				t.Fatalf("the turn's start said %q, want %q", got, want)
			}
			env, rerr := os.ReadFile(seen)
			if asked := rerr == nil; asked != tc.asked {
				t.Fatalf("the program was asked its version: %v, want %v", asked, tc.asked)
			}
			if tc.asked && (strings.Contains(string(env), v+"=") || !strings.Contains(string(env), "KEPT=yes")) {
				t.Fatalf("--version ran in another environment than the turn's:\n%s", env)
			}
		})
	}
}
