package run

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
)

func TestIDScanner(t *testing.T) {
	const id = "11111111-2222-3333-4444-555555555555"
	result := `{"type":"result","result":"hi","session_id":"` + id + `"}`
	big := `{"type":"result","result":"` + strings.Repeat("a", MaxStdoutLine) + `","session_id":"` + id + `"}`
	for _, tc := range []struct {
		name, agent string
		writes      []string
		want        string
	}{
		{"claude whole", "claude", []string{result + "\n"}, id},
		{"claude split across writes, no final newline", "claude", []string{result[:10], result[10:30], result[30:]}, id},
		{"claude line over the bound is skipped", "claude", []string{big + "\n"}, ""},
		{"a line after a skipped one still counts", "claude", []string{big + "\n" + result + "\n"}, id},
		{"claude takes only the result type", "claude", []string{result + "\n" + `{"type":"assistant","session_id":"other-1"}` + "\n"}, id},
		{"claude ignores codex's shape", "claude", []string{`{"type":"thread.started","thread_id":"` + id + `"}` + "\n"}, ""},
		{"codex takes the first thread.started", "codex", []string{`{"type":"thread.started","thread_id":"` + id + `"}` + "\n" +
			`{"type":"thread.started","thread_id":"other"}` + "\n"}, id},
		{"codex ignores claude's shape", "codex", []string{result + "\n"}, ""},
		{"an id not shaped like one", "claude", []string{`{"type":"result","session_id":"-x"}` + "\n"}, ""},
		{"an id with a slash", "claude", []string{`{"type":"result","session_id":"a/b"}` + "\n"}, ""},
	} {
		s := &idScanner{harness: hn(tc.agent)}
		for _, w := range tc.writes {
			if n, err := s.Write([]byte(w)); n != len(w) || err != nil {
				t.Fatalf("%s: Write %d %v", tc.name, n, err)
			}
		}
		if got := s.ID(); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
		if cap(s.line) > MaxStdoutLine+64<<10 {
			t.Errorf("%s: held %d bytes", tc.name, cap(s.line))
		}
	}
}

// Every turn of a session gets the same instructions, naming that session,
// through the agent's own instruction flag and never inside the prompt: own
// replay and the vendor's prompt cache need the text the same on every turn.
// It names the session and where the turn works, and points to the tools and
// the guide for the rest.
func TestTurnText(t *testing.T) {
	place := placeText("/w/site", "mac")
	got := turnText("abc", place, true)
	want := "You run in AgentBus, in session abc. " + place + "\n" + toolsText
	if got != want {
		t.Fatalf("instructions\n got %q\nwant %q", got, want)
	}
	if strings.Contains(got, "$") || strings.Contains(got, "{") {
		t.Errorf("instructions name a variable or a place left unfilled:\n%s", got)
	}
	for _, resume := range []string{"", "r-1"} {
		a := turnArgs(hn("claude"), got, resume, "", Writes{}, "hi")
		// claude reads the prompt on stdin (harness.StdinPrompter).
		if i := slices.Index(a, "--append-system-prompt"); i < 0 || a[i+1] != want || slices.Contains(a, "hi") {
			t.Errorf("claude resume %q: %q", resume, a)
		}
		a = turnArgs(hn("codex"), got, resume, "", Writes{}, "hi")
		if i := slices.Index(a, "developer_instructions="+quoteTOML(want)); i < 1 || a[i-1] != "-c" || a[len(a)-1] != "-" || slices.Contains(a, "hi") {
			t.Errorf("codex resume %q: %q", resume, a)
		}
	}
}

// A turn is told where it works, and nothing untrue for it: its working folder
// and its runner, or that it has none, and nothing of a copy; a Copy turn
// nothing of edits landing at once. With the tools it is pointed to the
// guide; without them it is told it cannot reach AgentBus. Whether the turn
// may apply is no input of the text: the guide says it, so the text never
// offers applying or says the turn cannot.
func TestTurnTextSaysWhereItWorks(t *testing.T) {
	for _, tc := range []struct {
		name, folder, runner string
		say, deny            []string
	}{
		{"a folder", "/w/site", "mac", []string{"Your working folder is /w/site on the runner mac.", "your edits land there at once"},
			[]string{"copy", "Copy", "applied", "no working folder", "Your mode"}},
		{"a runner with no name", "/w/site", "", []string{"Your working folder is /w/site. "},
			[]string{"runner", "copy", "Copy"}},
		{"no folder", "", "vm", []string{"You have no working folder of the person's.", "the session's scratch folder on the runner vm, your current folder"},
			[]string{"copy", "Copy", "the person's own", "land there"}},
	} {
		for _, tools := range []bool{true, false} {
			got := turnText("abc", placeText(tc.folder, tc.runner), tools)
			for _, s := range tc.say {
				if !strings.Contains(got, s) {
					t.Errorf("%s, tools %v: lacks %q:\n%s", tc.name, tools, s, got)
				}
			}
			// Never untrue for the turn, and never a fact the guide or a
			// tool owns: no route, no app, no apply rule.
			for _, s := range append(tc.deny, "/apply", "you cannot", "may apply", "/api/v0/", "run_command", "ask_agent", "start_agent", "{mode}", "{tools}") {
				if strings.Contains(got, s) {
					t.Errorf("%s, tools %v: says %q:\n%s", tc.name, tools, s, got)
				}
			}
			if tools != strings.Contains(got, "read_api /docs/llms.txt") || tools == strings.Contains(got, "no AgentBus tools") {
				t.Errorf("%s, tools %v: how it reaches AgentBus:\n%s", tc.name, tools, got)
			}
			if n := strings.Count(got, "\n"); tools && n != 2 || !tools && n != 1 {
				t.Errorf("%s, tools %v: %d lines:\n%s", tc.name, tools, n+1, got)
			}
		}
	}
}

// turnEnv passes none of AgentBus's variables from the runner's environment:
// not a main token the person exported, the service's address, who asked,
// or the data folder AGENTBUS_HOME names. The run adds
// the turn's own key after (TestTurnKeyEveryHarness). PATH is the runner's
// own, with nothing of AgentBus put first.
// A turn is told its saved agent's name, and its description when it has
// one; a turn with no saved agent is told nothing.
func TestAgentText(t *testing.T) {
	if got, want := agentText("Reviewer", "Reviews Go changes.\n"), "You are the AgentBus agent \"Reviewer\". What you are for: Reviews Go changes."; got != want {
		t.Errorf("with a description: %q, want %q", got, want)
	}
	for _, d := range []string{"", " \n"} {
		if got, want := agentText("Reviewer", d), `You are the AgentBus agent "Reviewer".`; got != want {
			t.Errorf("description %q: %q, want %q", d, got, want)
		}
	}
	if got := agentText("", "Reviews Go changes."); got != "" {
		t.Errorf("no saved agent: %q", got)
	}
	// A role of many lines, at the 16 KiB limit, is told whole.
	role := "Reviews Go changes.\n\nRead the diff.\nReport findings with P levels.\n"
	role += strings.Repeat("r", 16<<10-len(role))
	if got, want := agentText("Reviewer", role), "You are the AgentBus agent \"Reviewer\". What you are for: "+strings.TrimSpace(role); got != want {
		t.Errorf("a long role is not told whole: %d bytes, want %d", len(got), len(want))
	}
}

func TestTurnEnv(t *testing.T) {
	parent := []string{"A=1", "AGENTBUS_TOKEN=main", "AGENTBUS_URL=x", "AGENTBUS_ASKED_BY_SESSION=old",
		"AGENTBUS_ASKED_BY_TURN=old", "AGENTBUS_HOME=/data", "AGENTBUS_VERSION=0.6.12",
		"AGENTBUS_SOMETHING_ELSE=set", "PATH=/usr/bin:/bin"}
	if got := turnEnv(nil, parent); strings.Join(got, " ") != "A=1 PATH=/usr/bin:/bin" {
		t.Errorf("turnEnv: %v", got)
	}
	if got := turnEnv([]string{"B=2", "AGENTBUS_TOKEN=w"}, parent); strings.Join(got, " ") != "B=2" {
		t.Errorf("turnEnv of the wire's env: %v", got)
	}
}

// The line names who asked, and with tools the asking turn's diff and its
// session's turns through read_api; nothing for a turn nobody asked for. A
// turn token may always read its own request tree, so there is no setting
// that leaves it out. It names no variable and no program.
func TestAskedLine(t *testing.T) {
	o := &event.Origin{Kind: event.OriginAsked, Session: "s1", Turn: "t_1"}
	line := askedLine(askedBy(o), true, false, false)
	for _, want := range []string{"session s1, turn t_1", `read_api "/api/v0/turns/t_1/tools?session=s1"`, `read_api "/api/v0/turns?session=s1"`} {
		if !strings.Contains(line, want) {
			t.Errorf("line lacks %q: %s", want, line)
		}
	}
	if line := askedLine(askedBy(o), false, false, false); line != "Another agent asked for this work, from session s1, turn t_1." {
		t.Errorf("no tools: %s", line)
	}
	// In its asker's scratch: the files are there, and no change is recorded to read.
	shared := askedLine(askedBy(o), true, true, false)
	if !strings.Contains(shared, "same scratch folder as that agent") || strings.Contains(shared, "read_api") {
		t.Errorf("in the asker's scratch: %s", shared)
	}
	// In a scratch of its own: none of the asker's files, no read of changes it
	// does not hold, and the three ways the work can reach it.
	own := askedLine(askedBy(o), true, false, true)
	for _, want := range []string{"scratch folder of your own", "none of that agent's files", "push a branch", "folder named", "scratch asker"} {
		if !strings.Contains(own, want) || strings.Contains(own, "read_api") {
			t.Errorf("in a scratch of its own, want %q and no read_api: %s", want, own)
		}
	}
	for _, line := range []string{line, askedLine(askedBy(o), false, false, false), shared, own} {
		if strings.Contains(line, "AGENTBUS_") || strings.Contains(line, "agentbus-api") || strings.Contains(line, "curl") {
			t.Errorf("the line names the shell path: %s", line)
		}
	}
	for _, o := range []*event.Origin{nil, {Kind: event.OriginResult, Session: "s1", Turn: "t_1"}, {Kind: event.OriginAsked, Session: "s1"}} {
		if line := askedLine(askedBy(o), true, false, false); line != "" {
			t.Errorf("%v: %s", o, line)
		}
	}
}

// The whole Bash tool is allowed, and no rule names an AgentBus program.
func TestNoAPIClientRule(t *testing.T) {
	a := turnArgs(hn("claude"), "", "", "", Writes{}, "hi")
	got := strings.Join(a, " ")
	if !strings.Contains(got, "Bash") || strings.Contains(got, "Bash(") || strings.Contains(got, "agentbus-api") {
		t.Errorf("want the whole Bash tool allowed and no per-command Bash rule: %s", got)
	}
}

// hn is the registered harness name.
func hn(name string) harness.Harness {
	h, ok := harness.Get(name)
	if !ok {
		panic("no harness " + name)
	}
	return h
}

// quoteTOML is a TOML basic string, as codex's -c value is quoted.
func quoteTOML(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// Codex review, P1 (2026-12-04): git's own variables in the runner's
// environment (GIT_DIR, GIT_WORK_TREE, GIT_CONFIG_*) reached a turn and a
// command, and git there wrote into the repo they named, the person's,
// whatever copy it ran in. None passes; a name that only starts like one does.
func TestNoGitVariablePasses(t *testing.T) {
	parent := []string{"A=1", "GIT_DIR=/person/.git", "GIT_WORK_TREE=/person", "GIT_COMMON_DIR=/person/.git",
		"GIT_INDEX_FILE=/person/.git/index", "GIT_OBJECT_DIRECTORY=/person/.git/objects", "GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.worktree", "GIT_CONFIG_VALUE_0=/person", "GIT_CONFIG_PARAMETERS='core.hooksPath'='/x'",
		"GITHUB_TOKEN=keep", "MYGIT_DIR=keep"}
	want := "A=1 GITHUB_TOKEN=keep MYGIT_DIR=keep"
	if got := turnEnv(nil, parent); strings.Join(got, " ") != want {
		t.Errorf("turn: %v", got)
	}
	if got := commandEnv(parent, "/d"); strings.Join(got, " ") != want+" PWD=/d" {
		t.Errorf("command: %v", got)
	}
}
