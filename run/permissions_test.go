package run

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

func writePerm(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The exact arguments each agent gets, with and without an edit folder, resume
// and model.
func TestTurnArgs(t *testing.T) {
	// The whole Bash tool is allowed: no rule reads a command.
	bash := []string{"--allowedTools", "Bash"}
	// No edit rule: every tool that edits files is denied, whatever the
	// person's own settings allow. Subagents are off on every turn.
	noSub := []string{"Task", "Agent", "Workflow"}
	noEdit := []string{"--disallowedTools", strings.Join(append([]string{"Edit", "Write", "NotebookEdit"}, noSub...), ",")}
	// Every turn loads the person's own MCP servers (no --strict-mcp-config);
	// Claude in Chrome is off on every turn.
	noChrome := []string{"--no-chrome"}
	cat := func(parts ...[]string) []string { return slices.Concat(parts...) }
	head := []string{"-p", "--output-format", "json"}
	edit := Writes{Edit: []string{"/w/repo"}, Protect: []string{"/data/permissions.toml", "/data/token"}}
	for _, tc := range []struct {
		name, agent, resume, model string
		w                          Writes
		want                       []string
	}{
		{"claude", "claude", "", "", Writes{}, cat(head, bash, noChrome, noEdit)},
		// The edit rule: Edit and Write in the session's folder, and a deny
		// on each protected file, which wins over it.
		{"claude edits its folder", "claude", "", "", edit, cat(head,
			[]string{"--allowedTools", "Edit(//w/repo/**),Bash", "--no-chrome",
				"--disallowedTools", "Edit(//data/permissions.toml),Edit(//data/token),Task,Agent,Workflow"})},
		{"claude resume and model", "claude", "r-1", "opus", Writes{},
			cat(head, []string{"--resume", "r-1"}, bash, noChrome, noEdit, []string{"--model", "opus"})},
		// codex writes, with network, only with an edit folder; without one it
		// runs the read-only sandbox with no network.
		{"codex edits", "codex", "", "", edit, []string{"exec", "--skip-git-repo-check", "--json", "--sandbox", "workspace-write",
			"-c", "sandbox_workspace_write.network_access=true", "--disable", "apps", "--disable", "plugins", "-c", "agents.enabled=false", "--disable", "multi_agent", "--disable", "multi_agent_v2", "--", "-"}},
		{"codex, no edit rule", "codex", "", "", Writes{}, []string{"exec", "--skip-git-repo-check", "--json", "--sandbox", "read-only", "--disable", "apps", "--disable", "plugins", "-c", "agents.enabled=false", "--disable", "multi_agent", "--disable", "multi_agent_v2", "--", "-"}},
		{"codex resume and model", "codex", "r-1", "gpt-5", edit, []string{"exec", "--skip-git-repo-check", "--sandbox", "workspace-write",
			"-c", "sandbox_workspace_write.network_access=true", "--disable", "apps", "--disable", "plugins", "-c", "agents.enabled=false", "--disable", "multi_agent", "--disable", "multi_agent_v2", "resume", "--json", "--model", "gpt-5", "--", "r-1", "-"}},
	} {
		got := turnArgs(hn(tc.agent), "", tc.resume, tc.model, tc.w, "hi")
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n got %q\nwant %q", tc.name, got, tc.want)
		}
	}
}

// writesFor gives an edit rule for the turn's folder; a folder that cannot go
// in a rule gets none; codex gets none for a folder that holds a protected
// file, which its sandbox could not keep out.
func TestWritesFor(t *testing.T) {
	folder := t.TempDir()
	real, _ := filepath.EvalSymlinks(folder)
	data := filepath.Join(t.TempDir(), "home")
	protect := []string{filepath.Join(data, settings.PolicyFile)}
	w, why := writesFor(hn("claude"), folder, protect)
	if why != "" || len(w.Edit) == 0 || w.Edit[0] != folder || !slices.Contains(w.Edit, real) || len(w.Protect) == 0 {
		t.Fatalf("claude: %+v %q", w, why)
	}
	if w, _ := writesFor(hn("codex"), folder, protect); len(w.Edit) == 0 {
		t.Fatalf("codex: %+v", w)
	}
	odd := filepath.Join(t.TempDir(), "a,b")
	if err := os.Mkdir(odd, 0o700); err != nil {
		t.Fatal(err)
	}
	if w, why := writesFor(hn("claude"), odd, protect); len(w.Edit) != 0 || why != "folder_shape" {
		t.Fatalf("a comma in the folder: %+v %q", w, why)
	}
	// codex takes any folder name: its sandbox needs no rule.
	if w, why := writesFor(hn("codex"), odd, protect); len(w.Edit) == 0 || why != "" {
		t.Fatalf("codex, a comma in the folder: %+v %q", w, why)
	}
	// A data folder named relative to the service's own folder is still
	// found inside the session's folder.
	wd, _ := os.Getwd()
	t.Chdir(filepath.Dir(data))
	if w, why := writesFor(hn("codex"), filepath.Dir(data), []string{filepath.Join("home", settings.PolicyFile)}); len(w.Edit) != 0 || why != "data_folder_inside" {
		t.Fatalf("codex, a relative data folder inside: %+v %q", w, why)
	}
	t.Chdir(wd)
	// The data folder inside the session's folder.
	parent := filepath.Dir(data)
	if w, why := writesFor(hn("codex"), parent, protect); len(w.Edit) != 0 || why != "data_folder_inside" {
		t.Fatalf("codex over the data folder: %+v %q", w, why)
	}
	if w, why := writesFor(hn("claude"), parent, protect); len(w.Edit) == 0 || why != "" || len(w.Protect) == 0 {
		t.Fatalf("claude over the data folder keeps the deny rules: %+v %q", w, why)
	}
	// A protected file that cannot go in a deny rule leaves edits out.
	if w, why := writesFor(hn("claude"), folder, []string{"/data/a(b"}); len(w.Edit) != 0 || why != "protected_file_shape" {
		t.Fatalf("an odd protected file: %+v %q", w, why)
	}
}

// A broken permissions.toml stops the turn before anything is stored, with
// the file and the line in the refusal. The file is read for every turn, so a
// fix applies to the next one.
func TestBrokenPermissionsRefusesTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), settings.PolicyFile)
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	var wired atomic.Int32
	e, err := New(Config{TurnTempRoot: testTurnTempRoot(t), TurnTempOwner: "test", Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(), Settings: settings.NewFiles(filepath.Dir(path)),
		Wire: func(agent, baseURL string, _ Access) (Launch, error) { wired.Add(1); return Launch{}, ErrNotFound }})
	if err != nil {
		t.Fatal(err)
	}
	start := func() *Refusal {
		_, err := e.Start(Request{Harness: "claude", Folder: t.TempDir(), Prompt: "hi"})
		var r *Refusal
		if !errors.As(err, &r) {
			t.Fatalf("Start: %v, want a refusal", err)
		}
		return r
	}
	// Missing: empty lists, and the turn goes on to start its agent.
	if r := start(); r.Status != 400 || !strings.Contains(r.Msg, "is not on the service's PATH") || wired.Load() != 1 {
		t.Fatalf("missing file: %+v, wire %d", r, wired.Load())
	}
	writePerm(t, path, "# mine\nhome_files = mine\n")
	if r := start(); r.Status != 400 || !strings.Contains(r.Msg, "permissions.toml") || !strings.Contains(r.Msg, "line 2") {
		t.Fatalf("broken file: %+v, want 400 naming the file and line 2", r)
	}
	if wired.Load() != 1 {
		t.Errorf("broken file: the agent was wired")
	}
	if snap, _ := st.Snapshot(); len(snap.Sessions) != 0 {
		t.Errorf("broken file: %d sessions stored, want none", len(snap.Sessions))
	}
	writePerm(t, path, "home_files = []\n")
	if r := start(); r.Status != 400 || !strings.Contains(r.Msg, "is not on the service's PATH") || wired.Load() != 2 {
		t.Fatalf("fixed file: %+v, wire %d", r, wired.Load())
	}
}

// An access the engine does not know is refused before a slot is taken, so
// the refusal holds none: with one slot, the next turn still gets it.
func TestUnknownAccessHoldsNoSlot(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e, err := New(Config{TurnTempRoot: testTurnTempRoot(t), TurnTempOwner: "test", Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(),
		Wire: func(agent, baseURL string, _ Access) (Launch, error) { return Launch{}, ErrNotFound }})
	if err != nil {
		t.Fatal(err)
	}
	for i, access := range []string{"bogus", "bogus", ""} {
		_, err := e.Start(Request{Harness: "claude", Folder: t.TempDir(), Prompt: "hi", Access: access})
		var r *Refusal
		if !errors.As(err, &r) {
			t.Fatalf("%d: %v", i, err)
		}
		want := "access must be"
		if access == "" {
			want = "is not on the service's PATH" // past the slot: it was free
		}
		if r.Status != 400 || !strings.Contains(r.Msg, want) {
			t.Fatalf("%d (%q): %+v, want 400 %q", i, access, r, want)
		}
	}
}

// A runner whose server cannot be reached starts no turn: the refusal says
// the server's settings could not be had, and nothing is stored.
func TestUnreachableSettingsRefuseTurn(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	remote := &settings.Remote{Server: "http://127.0.0.1:1", Local: t.TempDir()}
	remote.Enrolled("rn_1", "rt_x")
	var wired atomic.Int32
	e, err := New(Config{TurnTempRoot: testTurnTempRoot(t), TurnTempOwner: "test", Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(), Settings: remote,
		Wire: func(agent, baseURL string, _ Access) (Launch, error) { wired.Add(1); return Launch{}, ErrNotFound }})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.Start(Request{Harness: "claude", Folder: t.TempDir(), Prompt: "hi"})
	var r *Refusal
	if !errors.As(err, &r) || r.Status != 400 || !strings.Contains(r.Msg, "the server's settings cannot be used, so the turn did not start: the server could not be reached") {
		t.Fatalf("Start: %v", err)
	}
	if wired.Load() != 0 {
		t.Error("the agent was wired")
	}
	if snap, _ := st.Snapshot(); len(snap.Sessions) != 0 {
		t.Errorf("%d sessions stored, want none", len(snap.Sessions))
	}
}

// A folder reached through a symlink has two names; both are listed. A file
// that does not exist yet gets its folder's real path.
func TestAppendReal(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(root, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if got := appendReal([]string{"x"}, link); !slices.Equal(got, []string{"x", link, real}) {
		t.Errorf("symlinked folder: %v, want both names after x", got)
	}
	if got := appendReal(nil, real); !slices.Equal(got, []string{real}) {
		t.Errorf("plain folder: %v, want one name", got)
	}
	// Missing file: its folder's real path joins the name.
	missing := filepath.Join(link, "new.txt")
	if got := appendReal(nil, missing); !slices.Equal(got, []string{missing, filepath.Join(real, "new.txt")}) {
		t.Errorf("missing file: %v", got)
	}
}
