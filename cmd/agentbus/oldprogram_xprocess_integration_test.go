//go:build integration

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A turn's start reads the version a separate runner's probe read of its
// program. A runner whose opencode is 1.x has its turn refused with why; one
// whose opencode is new enough starts its turn and asks the program nothing
// more.
func TestXProcOpenCodeVersionGateUsesRunnerProbe(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(opencodeStreamedReply))
	}))
	t.Cleanup(upstream.Close)

	for _, tc := range []struct {
		version string
		state   string
		refused bool
	}{
		{version: "1.19.6", state: "failed", refused: true},
		{version: "2.1.1", state: "completed"},
	} {
		t.Run(tc.version, func(t *testing.T) {
			versionLog := filepath.Join(t.TempDir(), "versions")
			x := startServerEnv(t, []string{
				"AGENTBUS_TEST_OPENROUTER_UPSTREAM=" + upstream.URL,
				"AGENTBUS_TEST_PROBE_MS=600000",
			})
			x.setModelKey("openrouter", testORKey)
			x.setAgentEnv(
				"ABTEST_FAKE_VERSION="+tc.version,
				"ABTEST_FAKE_VERSION_LOG="+versionLog,
				"ABTEST_FAKE_OPENCODE_BODY="+freshOpencodeBody("@PROMPT@"),
			)
			x.addRunner("version", t.TempDir())

			var readsBefore int
			waitFor(t, "the separate runner's OpenCode version probe", func() bool {
				r, ok := x.runnerNamed("version")
				if !ok {
					return false
				}
				for _, h := range r.Harnesses {
					if h.Name == "opencode" && h.Found && h.Version == tc.version {
						readsBefore = fakeVersionReadCount(t, versionLog, "opencode")
						return readsBefore > 0
					}
				}
				return false
			})

			code, raw := x.post("/api/v0/agents", map[string]any{
				"mode": "direct", "box": "none", "name": "GLM", "harness": "opencode",
				"access": "openrouter", "model": "z-ai/glm-5.3-flash", "key_env": "AB_TEST_OR_KEY",
			})
			var agent struct {
				ID string `json:"id"`
			}
			if code != http.StatusCreated || json.Unmarshal(raw, &agent) != nil || agent.ID == "" {
				t.Fatalf("create OpenCode agent: %d %s", code, raw)
			}

			f := x.folders()[0]
			code, turn := x.startTurnX(map[string]any{
				"agent": agent.ID, "folder_ref": f.Ref, "machine": f.Machine,
				"prompt": "check the runner's version",
			})
			if code != http.StatusAccepted || turn.Turn == "" {
				t.Fatalf("start OpenCode turn: %d %+v", code, turn)
			}

			var state, failure string
			waitFor(t, "the OpenCode turn to finish", func() bool {
				code, body := x.get("/api/v0/turns/" + turn.Turn)
				var view struct {
					Turn struct {
						State string `json:"state"`
						Error string `json:"error"`
					} `json:"turn"`
				}
				if code != http.StatusOK || json.Unmarshal(body, &view) != nil {
					return false
				}
				state, failure = view.Turn.State, view.Turn.Error
				return state == "completed" || state == "failed" || state == "canceled"
			})
			if state != tc.state {
				t.Fatalf("turn state %q, want %q (error %q)", state, tc.state, failure)
			}
			if tc.refused && (!strings.Contains(failure, "version 1.19.6") || !strings.Contains(failure, "OpenCode 2 or later")) {
				t.Fatalf("turn error %q does not explain the old OpenCode version", failure)
			}

			if tc.refused {
				// A turn that ended failed makes its runner probe again at
				// once (attempt.finish), and that probe asks --version too.
				// How often it ran by now depends on when it is read, so it
				// is not counted here: TestOldProgramIsReadFromTheProbe
				// counts the turn's own question.
				return
			}
			if after := fakeVersionReadCount(t, versionLog, "opencode"); after != readsBefore {
				t.Fatalf("opencode --version ran %d times, %d of them since the probe; want none: the probe's reading is new enough", after, after-readsBefore)
			}
		})
	}
}

func fakeVersionReadCount(t *testing.T, path, program string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fake version log: %v", err)
	}
	n := 0
	for _, line := range strings.Split(string(b), "\n") {
		if line == program {
			n++
		}
	}
	return n
}
