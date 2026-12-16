package settings

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// load reads the policy at path as a turn does: from the file store of its
// folder, then its folders resolved with home.
func load(path, home string) (Policy, error) {
	p, _, err := NewFiles(filepath.Dir(path)).Policy()
	if err != nil {
		return Policy{}, err
	}
	return p.Resolve(home)
}

// samePolicy says p and q have the same limits and history budget.
func samePolicy(p, q Policy) bool {
	l, m := p.Limits, q.Limits
	return *l.MaxCostUSDPerTree == *m.MaxCostUSDPerTree &&
		p.HistoryBudget() == q.HistoryBudget()
}

func writePerm(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReadPolicy(t *testing.T) {
	dir, home := t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, "notes", "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, PolicyFile)

	// A missing file is empty lists and every default.
	def := DefaultPolicy()
	if p, err := load(path, home); err != nil || !slices.Equal(p.Allow, def.Allow) || !slices.Equal(p.Forbid, def.Forbid) || !samePolicy(p, def) {
		t.Fatalf("missing file: %+v %v", p, err)
	}
	if *def.Limits.MaxCostUSDPerTree != 0 || def.HistoryBudget() != 0.4 {
		t.Fatalf("defaults: %+v", def.Limits)
	}
	if !slices.Equal(def.Allow, []string{"*", "tool:*"}) || def.Forbid == nil || len(def.Forbid) != 0 {
		t.Fatalf("default rules: allow %v forbid %v", def.Allow, def.Forbid)
	}
	// The starter parses and writes out every default.
	writePerm(t, path, PolicyStarter)
	if p, err := load(path, home); err != nil || !slices.Equal(p.Allow, def.Allow) || !slices.Equal(p.Forbid, def.Forbid) || !samePolicy(p, def) {
		t.Fatalf("starter: %+v %v", p, err)
	}
	// An older file, with the lists only, keeps its lists and gets the
	// defaults for the rest; a file may set any one value alone.
	writePerm(t, path, "allow = [\"go test\"]\n")
	if p, err := load(path, home); err != nil || !slices.Equal(p.Allow, []string{"go test"}) || !samePolicy(p, def) {
		t.Fatalf("older file: %+v %v", p, err)
	}
	// Retired switches and limits still read, and are left out.
	writePerm(t, path, "edit = \"none\"\n[limits]\nmax_depth = 0\nmax_jobs_per_turn = 1\nmax_jobs_per_tree = 1\nmax_cost_usd_per_tree = 0.25\n[agent_api]\nscope = \"session\"\nstart = false\nrename = false\napply = true\n")
	if p, err := load(path, home); err != nil || *p.Limits.MaxCostUSDPerTree != 0.25 {
		t.Fatalf("set values: %+v %v", p, err)
	}
	writePerm(t, path, "subagents = false\n")
	if p, err := load(path, home); err != nil {
		t.Fatalf("subagents = false: %+v %v", p, err)
	}
	// Commands and comments.
	writePerm(t, path, "allow = [\"go test\", 'make test']\n"+
		"forbid = [\n  \"git push\", # a comment\n]\n")
	p, err := load(path, home)
	if err != nil {
		t.Fatal(err)
	}
	// A colon in an argument is fine: the rule ends at the last ":*".
	writePerm(t, path, "allow = [\"curl http://localhost:3000/health\"]\n")
	if q, err := load(path, home); err != nil || !slices.Equal(q.Allow, []string{"curl http://localhost:3000/health"}) {
		t.Errorf("a colon in an argument: %+v %v", q, err)
	}
	if !slices.Equal(p.Allow, []string{"go test", "make test"}) || !slices.Equal(p.Forbid, []string{"git push"}) {
		t.Errorf("commands %+v", p)
	}

	for _, tc := range []struct{ name, file, want string }{
		{"syntax", "allow = [\"go test\"]\n\nforbid = git push\n", "line 3"},
		{"wrong type", "allow = \"go test\"\n", "a value has the wrong type"},
		{"not strings", "allow = [1]\n", "a value has the wrong type"},
		{"unknown key", "allowed = [\"go test\"]\n", `unknown key "allowed"`},
		{"a table", "[allow]\nx = 1\n", "lists of strings"},
		{"empty command", "allow = [\" \"]\n", `allow entry " " is empty`},
		{"a flag as a command", "forbid = [\"--dangerously-skip-permissions\"]\n", "starts with -"},
		{"comma", "allow = [\"go test,Edit\"]\n", "comma or a parenthesis"},
		{"parenthesis", "forbid = [\"x)\"]\n", "comma or a parenthesis"},
		{"padded", "allow = [\"go test \"]\n", "starts or ends with a space"},
		{"rule syntax in a command", "allow = [\"go test:*\"]\n", "has a star"},
		{"two spaces", "allow = [\"go  test\"]\n", "two spaces in a row"},
		{"tab", "allow = [\"go\\ttest\"]\n", "control character"},
		{"limit negative", "[limits]\nmax_cost_usd_per_tree = -1.0\n", "max_cost_usd_per_tree must be 0"},
		{"limit not a number", "[limits]\nmax_cost_usd_per_tree = \"10\"\n", "wrong type"},
		{"history budget out of range", "[context]\nhistory_budget = 2.0\n", "history_budget must be above 0"},
		{"cost negative", "[limits]\nmax_cost_usd_per_tree = -0.5\n", "max_cost_usd_per_tree must be 0"},
		{"asked turn minutes negative", "[limits]\nmax_minutes_per_asked_turn = -1\n", "max_minutes_per_asked_turn must be from 0"},
		{"asked turn minutes past a day", "[limits]\nmax_minutes_per_asked_turn = 1441\n", "max_minutes_per_asked_turn must be from 0"},
		{"unknown limit", "[limits]\nmax_rounds = 2\n", `unknown key "limits.max_rounds"`},
		{"unknown switch", "[agent_api]\nwrite_permissions = true\n", `unknown key "agent_api.write_permissions"`},
	} {
		writePerm(t, path, tc.file)
		p, err := load(path, home)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %+v %v, want an error with %q", tc.name, p, err, tc.want)
		}
	}
	// A link to a file that is gone is not a missing file.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "gone.toml"), path); err != nil {
		t.Fatal(err)
	}
	if _, err := load(path, home); err == nil || !strings.Contains(err.Error(), "link to a file that does not exist") {
		t.Errorf("a dangling link: %v", err)
	}
	// Something there that is not a readable file.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := load(path, home); err == nil {
		t.Error("a folder in the file's place was read as empty lists")
	}
}

// home_files: empty by default, entries only under ~, written back by
// FormatPolicy.
func TestHomeFilesPolicy(t *testing.T) {
	if p := DefaultPolicy(); p.HomeFiles == nil || len(p.HomeFiles) != 0 {
		t.Fatalf("default home_files: %v", p.HomeFiles)
	}
	p, err := ParsePolicy([]byte("home_files = [\"~/.aws/config\"]\n"))
	if err != nil || len(p.HomeFiles) != 1 {
		t.Fatalf("home_files: %v %v", p.HomeFiles, err)
	}
	if back, err := ParsePolicy(FormatPolicy(p)); err != nil || len(back.HomeFiles) != 1 || back.HomeFiles[0] != "~/.aws/config" {
		t.Errorf("FormatPolicy lost home_files: %v %v", back.HomeFiles, err)
	}
	for _, bad := range []string{`"/etc/passwd"`, `"~/../x"`, `"~/"`, `"~"`} {
		if _, err := ParsePolicy([]byte("home_files = [" + bad + "]\n")); err == nil || !strings.Contains(err.Error(), "home_files") {
			t.Errorf("%s: %v, want a refusal naming home_files", bad, err)
		}
		if _, err := DecodePolicy([]byte(`{"home_files":[` + bad + `]}`)); err == nil || !strings.Contains(err.Error(), "home_files") {
			t.Errorf("JSON %s: %v, want a refusal naming home_files", bad, err)
		}
		// The old [sandbox] read name reads as home_files, and is refused as it.
		if _, err := ParsePolicy([]byte("[sandbox]\nread = [" + bad + "]\n")); err == nil || !strings.Contains(err.Error(), "home_files") {
			t.Errorf("old %s: %v, want a refusal naming home_files", bad, err)
		}
		if _, err := DecodePolicy([]byte(`{"sandbox":{"read":[` + bad + `]}}`)); err == nil || !strings.Contains(err.Error(), "home_files") {
			t.Errorf("old JSON %s: %v, want a refusal naming home_files", bad, err)
		}
	}
}

// sandbox.read moved to home_files in 0.5.2: a permissions.toml or a PUT
// body that still holds it reads with its value as home_files, unless it
// sets home_files too, which wins. A wrong type is still refused. The old
// [sandbox] mode and [network], retired at the Copy level, are dropped
// without error.
func TestSandboxReadMoved(t *testing.T) {
	p, err := ParsePolicy([]byte("[sandbox]\nmode = \"on\"\nread = [\"~/.aws/config\"]\n"))
	if err != nil || len(p.HomeFiles) != 1 || p.HomeFiles[0] != "~/.aws/config" {
		t.Fatalf("file: %v %v", p.HomeFiles, err)
	}
	p, err = DecodePolicy([]byte(`{"sandbox":{"mode":"on","read":["~/.aws/config"]}}`))
	if err != nil || len(p.HomeFiles) != 1 || p.HomeFiles[0] != "~/.aws/config" {
		t.Fatalf("body: %v %v", p.HomeFiles, err)
	}
	p, err = ParsePolicy([]byte("home_files = [\"~/.gitconfig\"]\n[sandbox]\nread = [\"~/.aws/config\"]\n"))
	if err != nil || len(p.HomeFiles) != 1 || p.HomeFiles[0] != "~/.gitconfig" {
		t.Fatalf("file with both: %v %v", p.HomeFiles, err)
	}
	p, err = DecodePolicy([]byte(`{"home_files":["~/.gitconfig"],"sandbox":{"read":["~/.aws/config"]}}`))
	if err != nil || len(p.HomeFiles) != 1 || p.HomeFiles[0] != "~/.gitconfig" {
		t.Fatalf("body with both: %v %v", p.HomeFiles, err)
	}
	if _, err := ParsePolicy([]byte("[sandbox]\nread = \"~/.aws/config\"\n")); err == nil || !strings.Contains(err.Error(), "wrong type") {
		t.Errorf("file with a string: %v", err)
	}
	if _, err := DecodePolicy([]byte(`{"sandbox":{"read":"~/.aws/config"}}`)); err == nil || !strings.Contains(err.Error(), "wrong type") {
		t.Errorf("body with a string: %v", err)
	}
}

// commands, the switch of the person's "!" commands, is retired in 0.5: a
// permissions.toml or a PUT body from before that still holds it reads as
// if it did not, whatever its value, and the policy written back has no
// such key. Another unknown key is still refused.
func TestCommandsKeyRetired(t *testing.T) {
	for _, src := range []string{"commands = true\n", "commands = false\nsubagents = false\n", "commands = \"no\"\n"} {
		p, err := ParsePolicy([]byte(src))
		if err != nil {
			t.Fatalf("%q: %v", src, err)
		}
		if strings.Contains(string(FormatPolicy(p)), "\ncommands =") {
			t.Errorf("%q: the policy written back holds commands", src)
		}
	}
	p, err := DecodePolicy([]byte(`{"commands":false,"subagents":false}`))
	if err != nil {
		t.Fatalf("JSON with commands: %+v %v", p, err)
	}
	for _, src := range []string{"subscriptions_on_runners = \"own\"\n", "subscriptions_on_runners = \"off\"\n"} {
		p, err := ParsePolicy([]byte(src))
		if err != nil {
			t.Fatalf("%q: %v", src, err)
		}
		if strings.Contains(string(FormatPolicy(p)), "subscriptions_on_runners") {
			t.Errorf("%q: the policy written back holds subscriptions_on_runners", src)
		}
	}
	if _, err := DecodePolicy([]byte(`{"subscriptions_on_runners":"own"}`)); err != nil {
		t.Errorf("JSON with subscriptions_on_runners: %v", err)
	}
	if _, err := ParsePolicy([]byte("command = true\n")); err == nil || !strings.Contains(err.Error(), `unknown key "command"`) {
		t.Errorf("an unknown key: %v", err)
	}
	if _, err := DecodePolicy([]byte(`{"command":true}`)); err == nil {
		t.Error("JSON accepted an unknown key")
	}
}

// unlisted is retired in 0.6.5: a permissions.toml or a PUT body that still
// holds it reads as if it did not, whatever its value, and the policy written
// back has no such key. A command or tool on no list is always held now.
func TestUnlistedKeyRetired(t *testing.T) {
	for _, src := range []string{"unlisted = \"ask\"\n", "unlisted = \"refuse\"\n", "unlisted = true\n"} {
		p, err := ParsePolicy([]byte(src))
		if err != nil {
			t.Fatalf("%q: %v", src, err)
		}
		if strings.Contains(string(FormatPolicy(p)), "\nunlisted =") {
			t.Errorf("%q: the policy written back holds unlisted", src)
		}
	}
	if _, err := DecodePolicy([]byte(`{"unlisted":"refuse"}`)); err != nil {
		t.Errorf("JSON with unlisted: %v", err)
	}
}

// A vendor sign-in file is refused in home_files, in words that say why,
// however it is written; the usual config list holds none.
func TestHomeFilesSignInRefused(t *testing.T) {
	for _, f := range []string{"~/.claude/.credentials.json", "~/.codex/auth.json", "~/.codex//auth.json", "~/.codex/./auth.json",
		"~/.gemini/antigravity-cli/antigravity-oauth-token", "~/.gemini/oauth_creds.json", "~/.claude/.claude.json"} {
		_, err := ParsePolicy([]byte("home_files = [" + strconv.Quote(f) + "]\n"))
		if err == nil || !strings.Contains(err.Error(), "sign-ins stay with control") {
			t.Errorf("%s: %v, want a refusal", f, err)
		}
	}
	for _, f := range UsualHomeFiles {
		if SignInFile(f) != "" {
			t.Errorf("the usual list holds the sign-in %s", f)
		}
		if _, err := ParsePolicy([]byte("home_files = [" + strconv.Quote(f) + "]\n")); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
}

// TestA15OldSwitchInBodyChangesNoList: the retired switches agent_api.tools,
// subagents and edit in a PUT or PATCH body are left out, as every retired key
// is, and write no rule: there is one way to write the lists.
func TestA15OldSwitchInBodyChangesNoList(t *testing.T) {
	bodies := []string{`{"subagents":true}`, `{"subagents":false}`, `{"agent_api":{"tools":false}}`,
		`{"agent_api":{"tools":true}}`, `{"edit":"none"}`, `{"edit":"session"}`, `{"edit":"no-edits"}`, `{"agent_api":{"tools":null}}`}
	def := DefaultPolicy()
	for _, b := range bodies {
		p, err := DecodePolicy([]byte(b))
		if err != nil {
			t.Fatalf("PUT %s: %v", b, err)
		}
		if !slices.Equal(p.Allow, def.Allow) || !slices.Equal(p.Ask, def.Ask) || !slices.Equal(p.Forbid, def.Forbid) {
			t.Errorf("PUT %s changed a list: allow %v ask %v forbid %v", b, p.Allow, p.Ask, p.Forbid)
		}
	}
	d, err := openDB(filepath.Join(home(t), DBFile), fixedNow, len(upgradeSteps))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	set := Policy{Allow: []string{"git status", "tool:*"}, Forbid: []string{"rm -rf /"}, Ask: []string{"deploy"}}
	want, v, err := d.SetPolicy(set, Any)
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range bodies {
		change, err := DecodePolicyChange([]byte(b))
		if err != nil {
			t.Fatalf("PATCH %s: %v", b, err)
		}
		got, gv, err := d.ChangePolicy(change, Any)
		if err != nil {
			t.Fatalf("PATCH %s: %v", b, err)
		}
		if gv != v || !slices.Equal(got.Allow, want.Allow) || !slices.Equal(got.Ask, want.Ask) || !slices.Equal(got.Forbid, want.Forbid) {
			t.Errorf("PATCH %s changed the policy: allow %v ask %v forbid %v", b, got.Allow, got.Ask, got.Forbid)
		}
	}
	if cs, _, _ := d.Changes(); len(cs) != 1 {
		t.Errorf("%d changes, want only the PUT's: the old switches made a change", len(cs))
	}
}

// TestA16AbsentForbidIsDefault: a forbid left out is the default list, and an
// empty one stays empty, whatever allow holds. fill() no longer puts
// tool:subagent back into a forbid the person sent.
func TestA16AbsentForbidIsDefault(t *testing.T) {
	p, err := DecodePolicy([]byte(`{"allow":["*","tool:*","tool:subagent"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(p.Forbid, defaultForbid) {
		t.Errorf("forbid left out = %v, want the default %v", p.Forbid, defaultForbid)
	}
	p, err = DecodePolicy([]byte(`{"forbid":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	if p.Forbid == nil || len(p.Forbid) != 0 {
		t.Errorf("an empty forbid = %v, want it empty", p.Forbid)
	}
	d, err := openDB(filepath.Join(home(t), DBFile), fixedNow, len(upgradeSteps))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, _, err := d.SetPolicy(p, Any); err != nil {
		t.Fatal(err)
	}
	if got, _, err := d.Policy(); err != nil || len(got.Forbid) != 0 {
		t.Errorf("an empty forbid read back = %v %v, want it empty", got.Forbid, err)
	}
}

// TestIsolationRetired: the isolation setting retired in 0.6.12, with every
// value it had ("none" was retired before it). Wherever an older build's
// value is read (a PUT, a PATCH, the database, a permissions.toml, a server's
// reply, the rules a turn took), the key is left out and every other key
// reads as it was stored.
func TestIsolationRetired(t *testing.T) {
	for _, v := range []string{"none", "auto", "copy", "overlay", "git", "everywhere"} {
		b := `{"isolation":"` + v + `","forbid":["git push"]}`
		if p, err := DecodePolicy([]byte(b)); err != nil || !slices.Equal(p.Forbid, []string{"git push"}) {
			t.Errorf("PUT %s: %v %v, want it read with isolation left out", b, p.Forbid, err)
		}
		if p, err := DecodePolicyChange([]byte(b)); err != nil || !slices.Equal(p.Forbid, []string{"git push"}) {
			t.Errorf("PATCH %s: %v %v, want it read with isolation left out", b, p.Forbid, err)
		}
		if p, err := ParsePolicy([]byte("isolation = \"" + v + "\"\nforbid = [\"git push\"]\n")); err != nil || !slices.Equal(p.Forbid, []string{"git push"}) {
			t.Errorf("a file's isolation %s: %v %v, want it read with isolation left out", v, p.Forbid, err)
		}
	}
	// Stored in the database by an older build, before the upgrade step ran.
	dir := home(t)
	d, err := openDB(filepath.Join(dir, DBFile), fixedNow, len(upgradeSteps))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.db.Exec(`INSERT INTO settings(name, value, updated) VALUES ('permissions', '{"isolation":"git","forbid":["git push"]}', 'x')`); err != nil {
		t.Fatal(err)
	}
	p, _, err := d.Policy()
	if err != nil || !slices.Equal(p.Forbid, []string{"git push"}) {
		t.Fatalf("stored isolation: forbid %v %v, want the stored forbid", p.Forbid, err)
	}
	// A PATCH of another key still works on it.
	if _, _, err := d.ChangePolicy(Policy{Ask: []string{"deploy"}}, Any); err != nil {
		t.Errorf("a PATCH beside a stored isolation: %v", err)
	}
	// A server older than this runner sends the key in its JSON.
	var rs RunnerSettings
	if err := json.Unmarshal([]byte(`{"permissions":{"isolation":"git","forbid":["git push"]}}`), &rs); err != nil {
		t.Fatal(err)
	}
	if snap, err := FromRunner(rs); err != nil || !slices.Equal(snap.Policy.Forbid, []string{"git push"}) {
		t.Errorf("a server's isolation: %v %v, want the forbid it sent", snap.Policy.Forbid, err)
	}
	// The rules a turn took under an older build.
	if _, err := d.db.Exec(`INSERT INTO rules(version, policy, kept) VALUES ('v_old', '{"isolation":"git","forbid":["git push"]}', 'x')`); err != nil {
		t.Fatal(err)
	}
	if kept, found, err := d.Rules("v_old"); err != nil || !found || !slices.Equal(kept.Forbid, []string{"git push"}) {
		t.Errorf("kept rules: %v %v %v, want the kept forbid", kept.Forbid, found, err)
	}
	// Nothing this build writes names it.
	if strings.Contains(string(FormatPolicy(p)), "isolation") {
		t.Error("the starter layout still names isolation")
	}
	if out, _ := json.Marshal(p); strings.Contains(string(out), "isolation") {
		t.Errorf("a policy's JSON still names isolation: %s", out)
	}
}

// TestA17StarterSaysOnlyWhatHolds: the starter text no longer claims the
// gateway decides every turn's commands, nor that "none" is the folder
// itself, and the unknown-key error points at no README.
func TestA17StarterSaysOnlyWhatHolds(t *testing.T) {
	for _, stale := range []string{"none", "for claude\nand codex alike", "decides every shell command", "max_depth", "max_jobs_per", "README"} {
		if strings.Contains(PolicyStarter, stale) {
			t.Errorf("the starter still says %q", stale)
		}
	}
	if _, err := ParsePolicy([]byte("allowed = []\n")); err == nil || strings.Contains(err.Error(), "README") {
		t.Errorf("the unknown-key error: %v", err)
	}
}

// TestA12PutAwaySaysCopy: the put-away doc line says "copy", not the old
// "sandbox workspace": it covers Copy sessions too.
func TestA12PutAwaySaysCopy(t *testing.T) {
	f, ok := reflect.TypeOf(Workspaces{}).FieldByName("PutAwayAfterMinutes")
	if !ok {
		t.Fatal("no PutAwayAfterMinutes")
	}
	doc := f.Tag.Get("doc")
	if strings.Contains(doc, "sandbox workspace") || !strings.Contains(doc, "copy") {
		t.Errorf("put_away_after_minutes doc = %q", doc)
	}
}

func TestB16TOMLFalseSubagents(t *testing.T) {
	p, err := ParsePolicy([]byte("allow = [\"tool:subagent\"]\nsubagents = false\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(p.Forbid, "tool:subagent") {
		t.Errorf("subagents=false did not produce Forbid tool:subagent; forbid=%v", p.Forbid)
	}
	if slices.Contains(p.Allow, "tool:subagent") {
		t.Errorf("subagents=false did not remove tool:subagent from Allow; allow=%v", p.Allow)
	}
}
