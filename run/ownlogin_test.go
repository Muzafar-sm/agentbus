package run

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/wall"
)

// errWallSeen stops a turn once its wall is built: these tests read the wall,
// and nothing starts.
var errWallSeen = errors.New("wall seen")

// ownLoginWall is the wall and the home a walled turn of claude gets on a
// compute runner (Personal false, homes of its own), on its tool's own login
// or on a key, with its srt settings as the wall would write them.
func ownLoginWall(t *testing.T, ownLogin bool, access, standIn string) (Wall, map[string]any, string) {
	t.Helper()
	return ownLoginWallAfter(t, ownLogin, access, standIn, false)
}

// ownLoginWallAfter is ownLoginWall for a turn that continues a session whose
// first turn ran on claude's own login (after), or for a first turn.
func ownLoginWallAfter(t *testing.T, ownLogin bool, access, standIn string, after bool) (Wall, map[string]any, string) {
	t.Helper()
	home, data, copies := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	homes := filepath.Join(copies, "homes")
	path := filepath.Join(t.TempDir(), settings.PolicyFile)
	writePerm(t, path, "")
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	var got Wall
	e, err := New(Config{TurnTempRoot: testTurnTempRoot(t), TurnTempOwner: "test", Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(), Settings: settings.NewFiles(filepath.Dir(path)),
		Homes: homes, HomesMade: filepath.Join(data, "homes-made"),
		Wire: func(string, string, Access) (Launch, error) {
			return Launch{Path: "/bin/sh", Env: os.Environ()}, nil
		},
		Wall: func(w Wall, argv []string) ([]string, string, error) {
			got = w
			return nil, "", errWallSeen
		},
		WallFolders: func() ([]string, []string) { return []string{copies}, []string{data} },
		WallFiles:   filepath.Join(copies, "walls"), Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.StopAll)
	folder := filepath.Join(copies, "copy")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	req := Request{Harness: "claude", Folder: folder, Boxed: true, Prompt: "hi", Access: access,
		OwnLogin: ownLogin, StandIn: standIn, Token: "abt_turn", APIURL: "http://127.0.0.1:1"}
	if after {
		// The first turn ran on claude's own login, in the real home: it
		// made no home of the session's.
		for _, ev := range []event.Event{
			{ID: "e1", Kind: event.TurnStarted, Session: "s0000001", Turn: "t_first", Harness: "claude", Folder: folder, Text: "first"},
			{ID: "e2", Kind: event.RunEnded, Session: "s0000001", Turn: "t_first", Harness: "claude", Folder: folder, ResumeID: "resume-in-the-real-home"},
		} {
			if _, _, err := st.Append(ev); err != nil {
				t.Fatal(err)
			}
		}
		req.Session, req.Made = "s0000001", true
	}
	_, err = e.Start(req)
	if err == nil {
		t.Fatal("the turn started past its wall")
	}
	if got.Level == "" {
		t.Fatalf("no wall was built: %v", err)
	}
	spec := wall.Spec{Level: got.Level, Dir: got.Folder, Keep: got.Keep, Own: got.Own, Data: got.Data, Read: got.Read, Hide: got.Hide}
	set, err := spec.Settings()
	if err != nil {
		t.Fatal(err)
	}
	return got, set, home
}

// hidden are the paths a wall's srt settings deny reading.
func hidden(set map[string]any) []string {
	fs := set["filesystem"].(map[string]any)
	return fs["denyRead"].([]string)
}

// An own-login turn's wall hides the data folder and nothing of the tool's
// own login, and runs in the real home of the runner's user (there is no
// clean home on a compute runner for it), which it never writes whole: only
// each CLI's state in it. A key turn on the same runner keeps the
// wall and home it had before 0.6.11: a clean home of the session's, and the
// tool's login files under the real home and that home hidden. Before the
// switch every turn's wall hid them.
func TestOwnLoginWall(t *testing.T) {
	own, ownSet, home := ownLoginWall(t, true, "", "")
	if len(own.Hide) != 0 {
		t.Errorf("an own-login turn's wall hides %v, want none of the tool's login", own.Hide)
	}
	if len(own.Data) != 1 || !slices.Contains(hidden(ownSet), resolvedPath(own.Data[0])) {
		t.Errorf("an own-login turn's wall does not hide the data folder %q: %v", own.Data, hidden(ownSet))
	}
	for _, h := range hidden(ownSet) {
		if strings.HasPrefix(h, resolvedPath(home)) {
			t.Errorf("an own-login turn's wall hides %s, in the real home", h)
		}
	}
	if own.Home != home || slices.Contains(own.Keep, home) {
		t.Errorf("an own-login turn: HOME %s, keep %v; want HOME the real home %s, never kept", own.Home, own.Keep, home)
	}
	// No Keychain folder is hidden from any turn: claude and agy keep their
	// macOS login there (Info.Keychain).
	for _, h := range hidden(ownSet) {
		if strings.Contains(h, "Keychains") {
			t.Errorf("the wall hides %s", h)
		}
	}

	key, _, keyHome := ownLoginWall(t, false, "api", "abs_standin")
	keyCreds := filepath.Join(keyHome, ".claude", ".credentials.json")
	if !slices.Contains(key.Hide, keyCreds) {
		t.Errorf("a key turn's wall does not hide %s: %v", keyCreds, key.Hide)
	}
	if len(key.Hide) != 2 || !strings.HasSuffix(key.Hide[1], filepath.Join(".claude", ".credentials.json")) || key.Hide[1] == keyCreds {
		t.Errorf("a key turn's wall hides %v, want the real home's login file and the session home's", key.Hide)
	}
	if slices.Contains(key.Keep, keyHome) {
		t.Errorf("a key turn runs in the real home on a compute runner: keep %v", key.Keep)
	}
}

// A key turn on a compute runner that continues a session whose first turn
// ran on the tool's own login runs in a clean home of the session's, made for
// it, as every key turn there does: never in the real home (review of 0.6.11
// slice 5, 2026-12-03).
func TestKeyTurnAfterOwnLoginGetsItsHome(t *testing.T) {
	w, _, home := ownLoginWallAfter(t, false, "api", "abs_standin", true)
	if slices.Contains(w.Keep, home) {
		t.Fatalf("a key turn after an own-login turn runs in the real home %s: keep %v", home, w.Keep)
	}
	if len(w.Hide) != 2 {
		t.Fatalf("a key turn after an own-login turn hides %v, want the real home's login file and the session home's", w.Hide)
	}
}

// A key turn's wall is the one wallHide made before 0.6.11, byte for byte:
// the srt settings of a wall built from the same folders with the login files
// the old code listed (both homes' .credentials.json, in that order) are the
// settings the wall now writes.
func TestKeyTurnWallUnchanged(t *testing.T) {
	key, set, _ := ownLoginWall(t, false, "api", "abs_standin")
	h, _ := harness.Get("claude")
	// The old code: the login files under the host HOME, then those under
	// the turn's own home, each once.
	host := []string{"HOME=" + os.Getenv("HOME")}
	var sessionHome string
	for _, k := range key.Keep {
		if strings.Contains(k, "homes") {
			sessionHome = k
		}
	}
	old := harness.LoginFiles(h, host)
	for _, f := range harness.LoginFiles(h, []string{"HOME=" + sessionHome, "CLAUDE_CONFIG_DIR=" + filepath.Join(sessionHome, ".claude")}) {
		if !slices.Contains(old, f) {
			old = append(old, f)
		}
	}
	oldSpec := wall.Spec{Level: key.Level, Dir: key.Folder, Keep: key.Keep, Own: key.Own, Data: key.Data, Read: key.Read, Hide: old}
	oldSet, err := oldSpec.Settings()
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(set)
	b, _ := json.Marshal(oldSet)
	if string(a) != string(b) {
		t.Fatalf("a key turn's wall changed:\nnow    %s\nbefore %s", a, b)
	}
	if got := wallHide(h, host, []string{"HOME=" + sessionHome}, true); got != nil {
		t.Fatalf("own login: wallHide %v, want none", got)
	}
}

// resolvedPath is p with its links resolved, as the wall names it.
func resolvedPath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return p
}

// A vendor resume is taken only when the turn runs in the home its last turn
// ran in (review of slice 5: a key turn after an own-login turn picked the
// clean home with the real home's resume id).
func TestResumeElsewhere(t *testing.T) {
	for _, c := range []struct {
		clean, personal, nowOwn, lastOwn, want bool
	}{
		// A compute runner: a key turn always runs in its clean home.
		{false, false, false, true, true},  // key after own login, the home made now (review of slice 5)
		{true, false, false, true, true},   // key after own login, the home there from an earlier key turn
		{true, false, false, false, false}, // key after key: the clean home both times
		{false, false, false, false, true}, // key after key, the home removed: the resume went with it
		{true, false, true, false, true},   // own login after a key turn
		{true, false, true, true, true},    // a plan session from before 0.6.11 ran in the clean home
		{false, false, true, true, false},  // own login after own login: the real home both times
		{false, false, true, false, true},  // own login after a key turn whose clean home is gone now (CodeRabbit)
		// A personal runner: a key turn with no clean home runs in the real home.
		{false, true, false, true, false},  // key after own login: the real home both times
		{false, true, false, false, false}, // key after key, no clean home
		{true, true, false, false, false},  // key after key in the clean home
		{true, true, false, true, true},    // key in the clean home after own login
		{true, true, true, false, true},    // own login after a key turn in the clean home
		{false, true, true, false, false},  // own login after a key turn in the real home
	} {
		if got := resumeElsewhere(c.clean, c.personal, c.nowOwn, c.lastOwn); got != c.want {
			t.Errorf("clean %v, personal %v, now own %v, last own %v: %v, want %v", c.clean, c.personal, c.nowOwn, c.lastOwn, got, c.want)
		}
	}
}
