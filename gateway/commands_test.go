package gateway

import (
	"encoding/json"
	"slices"
	"testing"
)

func TestExecCommands(t *testing.T) {
	for _, c := range []struct {
		script string
		want   []string
	}{
		// codex-cli 0.164.0, 2026-11-08, run x1: the push that ran.
		{"const r = await tools.exec_command({cmd:\"git -C repo push origin main && git -C repo status --short --branch\",\"max_output_tokens\":2000});\ntext(r.output);\n",
			[]string{"git -C repo push origin main && git -C repo status --short --branch"}},
		// Run x2: the key quoted, a workdir after.
		{`const r = await tools.exec_command({"cmd":"git push origin main","workdir":"/tmp/x"}); text(JSON.stringify(r))`,
			[]string{"git push origin main"}},
		{`tools.exec_command({ cmd : 'git push' }); tools.exec_command({cmd: ` + "`ls -la`" + `})`,
			[]string{"git push", "ls -la"}},
		{`tools.exec_command({cmd:"printf 'a\\n' \"x\""})`, []string{"printf 'a\\n' \"x\""}},
		{`tools.exec_command({cmd:"\` + `u0067it push"})`, []string{"git push"}},
		{`tools.exec_command({cmd:"\x67it push"})`, []string{"git push"}},
		{`tools.exec_command({cmd: /* c */ "git push"})`, []string{"git push"}},
		{"// {cmd: 'git push'}\ntools.exec_command({cmd:\"git status\"})", []string{"git status"}},
		{`/* {cmd: "git push"} */ text("example cmd: 'git push'")`, nil},
		// From the fourth review: a regular expression is not a comment.
		{`const re = /https?:\/\//; await tools.exec_command({cmd: "git push"});`, []string{"git push"}},
		{`const re = /cmd: "git push"/; text(re)`, nil},
		{`const x = a / 2; tools.exec_command({cmd: "ls"}) // b / c`, []string{"ls"}},
		// Not a cmd key.
		{`const cmd2 = "git push"; tools.exec_command({mycmd:"git push"})`, nil},
		{`for (const cmd of list) { text(cmd) }`, nil},
		// cmd between commas outside braces: an argument or an element, not
		// a key (2026-11-24, review of #80).
		{`text(["name", cmd, "done"])`, nil},
		{`report("name", cmd, "done")`, nil},
		{`report(a, cmd)`, nil},
		{`f({a: [x, cmd, y]})`, nil},
		{`f([{a: 1, cmd}])`, []string{runTimeCommand}},
		// Not one literal: known only at run time.
		{`tools.exec_command({cmd: "git " + "push"})`, []string{"git ", runTimeCommand}},
		{`const c = "git push"; tools.exec_command({cmd: c})`, []string{runTimeCommand}},
		{`tools.exec_command({cmd: /* c */ c, workdir: "/x"})`, []string{runTimeCommand}},
		{`tools.exec_command({"cmd": ["git", "push"].join(" ")})`, []string{runTimeCommand}},
		{`tools.exec_command({cmd, workdir: "/x"}); tools.exec_command({workdir: "/x", cmd })`,
			[]string{runTimeCommand, runTimeCommand}},
		{`tools.exec_command({cmd: "ls", workdir: w})`, []string{"ls"}},
		// codex-cli 0.171.0, 2026-11-23, a live turn: the shorthand, from a loop.
		{"for (const cmd of [\"uname -a\",\"date\",\"whoami\"]) {\n  const result = await tools.exec_command({cmd});\n  text({cmd, exit_code: result.exit_code, output: result.output});\n}\n",
			[]string{runTimeCommand, runTimeCommand}},
	} {
		if got := execCommands(c.script); !slices.Equal(got, c.want) {
			t.Errorf("execCommands(%q) = %q, want %q", c.script, got, c.want)
		}
	}
}

// ToolCommands reads a shell command from each vendor's shell tool, including
// agy's run_command (gemini), whose argument is CommandLine.
func TestToolCommandsByVendor(t *testing.T) {
	for _, c := range []struct {
		vendor, name string
		input        string
		want         []string
	}{
		{"anthropic", "Bash", `{"command":"echo hi"}`, []string{"echo hi"}},
		{"gemini", "run_command", `{"CommandLine":"cat notes.txt"}`, []string{"cat notes.txt"}},
		{"openai", "shell", `{"command":"ls -la"}`, []string{"ls -la"}},
		{"gemini", "read_file", `{"path":"x"}`, nil},
	} {
		got := ToolCommands(c.vendor, c.name, json.RawMessage(c.input))
		if !slices.Equal(got, c.want) {
			t.Errorf("ToolCommands(%q, %q, %s) = %q, want %q", c.vendor, c.name, c.input, got, c.want)
		}
	}
}

// A stored Monitor call gives its command, as a Bash call does.
func TestToolCommandsReadsMonitor(t *testing.T) {
	for _, tc := range []struct {
		vendor, name, input string
		want                []string
	}{
		{"anthropic", "Monitor", `{"command":"git push"}`, []string{"git push"}},
		{"anthropic", "Bash", `{"command":"git push"}`, []string{"git push"}},
		{"anthropic", "Monitor", `{"ws":{"url":"wss://example.com"}}`, nil},
		{"anthropic", "Monitor", `{}`, nil},
		{"anthropic", "Monitor", `"git push"`, nil},
		{"anthropic", "monitor", `{"command":"git push"}`, nil},
		{"anthropic", "PowerShell", `{"command":"git push"}`, nil},
	} {
		if got := ToolCommands(tc.vendor, tc.name, json.RawMessage(tc.input)); !slices.Equal(got, tc.want) {
			t.Errorf("%s %s %s: got %q, want %q", tc.vendor, tc.name, tc.input, got, tc.want)
		}
	}
}
