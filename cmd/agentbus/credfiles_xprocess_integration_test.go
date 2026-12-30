//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/wall"
)

// credentialPlaces are the places a runner writes a credential to a file
// (for a turn, or its own), each as its path from the runner's folder
// ("TMPDIR/" for the runner's temp folder, "FOLDER/" for the registered
// folder, "TURNTEMPS/" for the runner's folder of walled turns' temp folders,
// engine.TurnTemps). The list only shrinks: a credential found in a file
// no entry names fails TestXProcNoCredentialWhereAnotherWallReads until it
// is listed here, and so does an entry no turn wrote. Each is checked
// against every other turn's wall.
var credentialPlaces = []struct{ where, path string }{
	// run/run.go newToolsFolder: agy reads its tool server, with the
	// turn's token, from a file (harness/agy.go ToolsFiles).
	{"a walled turn's tool server file, in its own temp folder",
		`^TURNTEMPS/[0-9a-f]{8}/agentbus-tools-[0-9a-f]+/\.agents/mcp_config\.json$`},
	{"a Direct turn's tool server file, in the runner's state",
		`^state/tools/agentbus-tools-[0-9a-f]+/\.agents/mcp_config\.json$`},
	// Not a turn's: the runner's own sign-in to control, which no wall
	// reads either.
	{"the runner's own sign-in, in its state", `^state/runner\.json$`},
}

// tokenShape lives in credscan_test.go (findCredTokens).

// No credential is placed where a walled turn other than its owner can read
// it (reported privately 2026-12-17), with control and a runner in separate
// processes. A Copy turn's wall is built first; then a Copy agy turn in a
// workspace made after it, and a Direct agy turn, run beside it, each with
// its token in a tool server file. Every file in the runner's folder or its
// temp folder or the registered folder that holds a token is at a listed
// place, and no wall reads it but the wall of the turn the token is for, the
// wall built earlier included. Whose a token is comes from the turn (the
// stand-in wall logs its AGENTBUS_TOKEN), never from where the file is.
// What it sees is the files there while the turns wait: a file written and
// gone before (a write through a temp file and a rename) is not seen.
func TestXProcNoCredentialWhereAnotherWallReads(t *testing.T) {
	t.Parallel()
	x := startServer(t)
	tmp, err := filepath.EvalSymlinks(shortHome(t))
	if err != nil {
		t.Fatal(err)
	}
	log, release := filepath.Join(t.TempDir(), "walls.jsonl"), filepath.Join(t.TempDir(), "release")
	x.setAgentEnv("ABTEST_FAKE_WAIT="+release, "ABTEST_FAKE_WALL_LOG="+log, "TMPDIR="+tmp)
	folder := realTemp(t)
	x.addRunner("far", folder)
	waitWallReport(t, x, "far")
	root, err := filepath.EvalSymlinks(x.runnerHomes["far"])
	if err != nil {
		t.Fatal(err)
	}
	machine := ""
	for _, f := range x.folders() {
		machine = f.Machine
	}
	start := func(agent string) turnStart {
		t.Helper()
		var ws struct{ Workspace string }
		if code, wb := x.post("/api/v0/workspaces", map[string]any{"folder_ref": folders.Ref(folder), "machine": machine, "mode": "direct"}); code != 201 || json.Unmarshal(wb, &ws) != nil {
			t.Fatalf("a workspace: %d %s", code, wb)
		}
		code, sb := x.post("/api/v0/sessions", map[string]any{"workspace": ws.Workspace})
		var s struct{ Session string }
		if code != 201 || json.Unmarshal(sb, &s) != nil {
			t.Fatalf("a session: %d %s", code, sb)
		}
		code, st := x.startTurnX(map[string]any{"session": s.Session, "agent": agent, "prompt": "hi"})
		if code/100 != 2 || st.Turn == "" {
			t.Fatalf("a turn of %s: %d %+v", agent, code, st)
		}
		return st
	}
	type built struct {
		reads func(string) bool
		token string
	}
	walls := func() []built {
		b, _ := os.ReadFile(log)
		var out []built
		for _, l := range bytes.Split(bytes.TrimSpace(b), []byte("\n")) {
			var w struct {
				Settings json.RawMessage `json:"settings"`
				Dir      string          `json:"dir"`
				Token    string          `json:"token"`
			}
			if len(l) == 0 || json.Unmarshal(l, &w) != nil || inProbe(w.Dir) {
				continue
			}
			reads, err := wall.Reads(w.Settings)
			if err != nil {
				t.Fatalf("a wall's settings: %v", err)
			}
			if !tokenShape.MatchString(w.Token) {
				t.Fatalf("a wall's turn has no token in its log line")
			}
			out = append(out, built{reads, w.Token})
		}
		return out
	}
	type found struct {
		path, rel string
		tokens    []string
	}
	realFolder, err := filepath.EvalSymlinks(folder)
	if err != nil {
		t.Fatal(err)
	}
	turnTemps := x.turnTempsOf(x.runnerHomes["far"])
	if r, err := filepath.EvalSymlinks(turnTemps); err == nil {
		turnTemps = r
	}
	scan := func() []found {
		var out []found
		// The runner's folder of turns' temp folders first, in the test's
		// own root (turnTempsOf), and a file there is named by it.
		listed := map[string]bool{}
		for _, top := range []struct{ dir, as string }{{turnTemps, "TURNTEMPS/"}, {root, ""}, {tmp, "TMPDIR/"}, {realFolder, "FOLDER/"}} {
			_ = filepath.WalkDir(top.dir, func(p string, d fs.DirEntry, err error) error {
				if err == nil && d.Type().IsRegular() && !listed[p] {
					listed[p] = true
					var b []byte
					if b, err = os.ReadFile(p); err == nil {
						if toks := findCredTokens(b); len(toks) > 0 {
							rel, _ := filepath.Rel(top.dir, p)
							out = append(out, found{p, top.as + filepath.ToSlash(rel), toks})
						}
					}
				}
				if scanMissed(err) {
					t.Errorf("a file the scan could not read: %s: %v", p, err)
				}
				return nil
			})
		}
		return out
	}
	toolFiles := func() int {
		n := 0
		for _, f := range scan() {
			if strings.HasSuffix(f.rel, "/mcp_config.json") {
				n++
			}
		}
		return n
	}

	// A walled agy on its own login needs a Keychain item on macOS; on a key
	// it starts anywhere.
	x.setModelKey("gemini", "AIzaFakeKeyForTheTest0123456789abcdef")
	agyKey := boxedAgent(t, x, map[string]any{"name": "agy on its key", "harness": "agy", "access": "api"})
	earlier := start(boxedAgent(t, x, map[string]any{"name": "Boxed", "harness": "claude", "access": "subscription"}))
	waitFor(t, "the first Copy turn's wall", func() bool { return len(walls()) == 1 })
	later := start(agyKey)
	direct := start("agy")
	waitFor(t, "both agy turns' tool server files and the second wall", func() bool { return len(walls()) == 2 && toolFiles() == 2 })

	ws := walls()
	seen, ownFiles := map[int]bool{}, 0
	for _, f := range scan() {
		place := -1
		for i, p := range credentialPlaces {
			if regexp.MustCompile(p.path).MatchString(f.rel) {
				place = i
			}
		}
		where := "no listed place"
		if place < 0 {
			t.Errorf("a credential in %s, at no listed place: list it in credentialPlaces and check it", f.rel)
		} else {
			seen[place] = true
			where = credentialPlaces[place].where
		}
		for i, w := range ws {
			mine, others := false, false
			for _, tok := range f.tokens {
				if tok == w.token {
					mine = true
				} else {
					others = true
				}
			}
			if mine && !w.reads(f.path) {
				t.Errorf("wall %d cannot read its own turn's %s", i, f.rel)
			}
			if others && w.reads(f.path) {
				t.Errorf("wall %d (of %d, the first built before the others) reads a credential not its turn's in %s (%s)", i, len(ws), f.rel, where)
			}
			if mine {
				ownFiles++
			}
		}
	}
	// The walled agy turn's file holds its own token, so the check above
	// read it against its own wall as well as the others.
	if ownFiles != 1 {
		t.Errorf("%d files hold a walled turn's own token, want 1 (the Copy agy turn's)", ownFiles)
	}
	for i, p := range credentialPlaces {
		if !seen[i] {
			t.Errorf("credentialPlaces lists %q, which no turn wrote: remove it", p.where)
		}
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, st := range []turnStart{earlier, later, direct} {
		waitFor(t, "turn "+st.Turn+" ended", func() bool { return hasKind(x.recordKinds(st.Session), "run.ended") })
	}
}
