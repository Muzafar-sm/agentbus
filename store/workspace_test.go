package store

import (
	"slices"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
)

func ptrBool(b bool) *bool { return &b }

// wsCreated appends a session's workspace.created, the session's own id as
// the workspace's, in a copy (sandbox) or direct.
func wsCreated(t *testing.T, s *Store, session, folder, ref string, sandbox bool) {
	t.Helper()
	mustAppend(t, s, event.Event{ID: "wc_" + session, Kind: event.WorkspaceCreated, Workspace: session,
		Folder: folder, FolderRef: ref, Sandbox: &sandbox, Mode: modeOf(sandbox)})
}

// wsStarted appends a turn.started with a real folder and reference, the way an
// existing (pre-workspace) session's events look.
func wsStarted(t *testing.T, s *Store, session, turn, folder, ref string, at time.Time) {
	t.Helper()
	mustAppend(t, s, event.Event{ID: turn, Kind: event.TurnStarted, Session: session, Turn: turn,
		Text: "hi", Harness: "claude", Folder: folder, FolderRef: ref, Time: at})
}

func sessionIn(t *testing.T, s *Store, id string) *Session {
	t.Helper()
	snap, err := s.Sessions(-1, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i := range snap.Sessions {
		if snap.Sessions[i].ID == id {
			return &snap.Sessions[i]
		}
	}
	return nil
}

// EnsureDirectWorkspace creates a session's direct workspace carrying the
// folder's machine, so a turn's place (folder AND machine) is the one
// workspace record's -- a multi-runner apply of a gateway or hook session's
// direct workspace routes to the runner that holds it, not an empty machine
// (his rule, 2026-11-21, finishing rule 3). It is idempotent on wc_<session>,
// so the first machine wins and a later turn changes nothing.
func TestEnsureDirectWorkspaceCarriesMachine(t *testing.T) {
	s := newStore(t)
	if err := s.EnsureDirectWorkspace("s_gw", "/src/app", "fld_1111111111111111", "con_2222222222222222"); err != nil {
		t.Fatal(err)
	}
	got, found, err := s.Workspace(ids.WorkspaceID("s_gw"))
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("no workspace after EnsureDirectWorkspace")
	}
	if got.Machine != "con_2222222222222222" {
		t.Fatalf("machine %q, want the folder's machine", got.Machine)
	}
	if got.Mode != ModeDirect || got.Folder != "/src/app" || got.FolderRef != "fld_1111111111111111" {
		t.Fatalf("direct workspace folder %q ref %q mode %q, want /src/app fld_1111111111111111 direct",
			got.Folder, got.FolderRef, got.Mode)
	}
	// Its record names its mode, direct.
	if made, found, err := s.EventByID("", "", "wc_s_gw"); err != nil || !found || made.Mode != ModeDirect {
		t.Fatalf("workspace.created mode %q (%v %v), want direct", made.Mode, found, err)
	}
	// A later turn of the same session keeps the first machine (idempotent): an
	// empty machine does not erase it.
	if err := s.EnsureDirectWorkspace("s_gw", "/src/app", "fld_1111111111111111", ""); err != nil {
		t.Fatal(err)
	}
	got, _, err = s.Workspace(ids.WorkspaceID("s_gw"))
	if err != nil {
		t.Fatal(err)
	}
	if got.Machine != "con_2222222222222222" {
		t.Fatalf("after re-run machine %q, want the first machine kept", got.Machine)
	}
	// An empty session is a no-op, not an error.
	if err := s.EnsureDirectWorkspace("", "/x", "", ""); err != nil {
		t.Fatalf("empty session: %v", err)
	}
}

// The snapshot folds each session's workspace and its sandbox mode. A migrated
// session's workspace is its own id; a session whose turn.started names a
// workspace (an explicitly created one, the shape of a turn from W2 on) reports
// that workspace's mode, and it is reported while the turn is only queued or
// running, before any changeset.
func TestSnapshotFoldsWorkspaceAndSandbox(t *testing.T) {
	s := newStore(t)
	base := time.Date(2026, 11, 21, 14, 0, 0, 0, time.UTC)
	wsStarted(t, s, "s_sb", "t_sb", "/src/app", "fld_1111111111111111", base)
	wsStarted(t, s, "s_dir", "t_dir", "/src/lib", "fld_2222222222222222", base.Add(time.Minute))
	wsCreated(t, s, "s_sb", "/src/app", "fld_1111111111111111", true)
	wsCreated(t, s, "s_dir", "/src/lib", "fld_2222222222222222", false)

	if x := sessionIn(t, s, "s_sb"); x == nil || x.Workspace != "s_sb" || x.Mode != ModeCopy {
		t.Fatalf("sandbox session: %+v", x)
	}
	if x := sessionIn(t, s, "s_dir"); x == nil || x.Workspace != "s_dir" || x.Mode != ModeDirect {
		t.Fatalf("direct session: %+v", x)
	}

	// An explicitly created workspace (W2 shape): workspace.created first, then
	// a turn.started that names it. No turn.changed yet -- the turn is still
	// running -- and the session already reports the workspace's sandbox mode.
	ok, err := s.AppendOnce(event.Event{ID: "wc_ws_explicit", Kind: event.WorkspaceCreated, Workspace: "ws_explicit",
		Folder: "/src/new", FolderRef: "fld_4444444444444444", Sandbox: ptrBool(true), Time: base.Add(2 * time.Minute)})
	if err != nil || !ok {
		t.Fatalf("workspace.created: ok=%v err=%v", ok, err)
	}
	mustAppend(t, s, event.Event{ID: "t_new", Kind: event.TurnStarted, Session: "s_new", Turn: "t_new",
		Text: "hi", Harness: "claude", Folder: "/src/new", FolderRef: "fld_4444444444444444",
		Workspace: "ws_explicit", Time: base.Add(3 * time.Minute)})
	if x := sessionIn(t, s, "s_new"); x == nil || x.Workspace != "ws_explicit" || x.Mode != ModeCopy {
		t.Fatalf("explicit-workspace session while running: %+v", x)
	}
}

// WorkspaceOf resolves a session's workspace: the one its session.created or
// turn.started names, or the session's own id for a migrated session, and not
// found for an unknown session.
func TestWorkspaceOf(t *testing.T) {
	s := newStore(t)
	base := time.Date(2026, 11, 21, 20, 0, 0, 0, time.UTC)
	// A session created in an explicit workspace.
	if _, err := s.AppendOnce(event.Event{ID: "sc_s_a", Kind: event.SessionCreated, Session: "s_a",
		Workspace: "ws_a", Time: base}); err != nil {
		t.Fatal(err)
	}
	// A migrated session: a turn with no workspace field.
	wsStarted(t, s, "s_b", "t_b", "/src/app", "fld_8888888888888888", base.Add(time.Minute))

	for _, c := range []struct {
		session, want string
		found         bool
	}{
		{"s_a", "ws_a", true},    // from session.created
		{"s_b", "s_b", true},     // migrated: its own id
		{"s_unknown", "", false}, // not in the record
	} {
		got, found, err := s.WorkspaceOf(ids.SessionID(c.session))
		if err != nil {
			t.Fatal(err)
		}
		if found != c.found || string(got) != c.want {
			t.Errorf("WorkspaceOf(%q) = %q,%v, want %q,%v", c.session, got, found, c.want, c.found)
		}
	}
}

// Renaming a session that was created with a title records that title as the
// old one, not an empty string or the first message.
func TestRenameKeepsCreatedTitleAsOld(t *testing.T) {
	s := newStore(t)
	base := time.Date(2026, 11, 21, 19, 0, 0, 0, time.UTC)
	if _, err := s.AppendOnce(event.Event{ID: "sc_s_t", Kind: event.SessionCreated, Session: "s_t",
		Workspace: "ws_t", Title: "First name", Time: base}); err != nil {
		t.Fatal(err)
	}
	out, err := s.Rename(event.Event{ID: "r1", Session: "s_t", Title: "Second name", Time: base.Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if out.OldTitle != "First name" {
		t.Fatalf("old_title %q, want the session.created title", out.OldTitle)
	}
}

// A workspace's sessions, one workspace at a time and all at once, agree:
// those a session.created names it in, and a session from before workspaces
// as its own. A policy's rule on a session holds for the workspace that holds
// it (api, decideWorkspace).
func TestSessionsIn(t *testing.T) {
	s := newStore(t)
	base := time.Date(2026, 11, 21, 20, 0, 0, 0, time.UTC)
	for _, sc := range []struct{ session, ws string }{{"s_a", "ws_a"}, {"s_c", "ws_a"}, {"s_d", "ws_d"}} {
		if _, err := s.AppendOnce(event.Event{ID: "sc_" + sc.session, Kind: event.SessionCreated, Session: sc.session, Workspace: sc.ws, Time: base}); err != nil {
			t.Fatal(err)
		}
	}
	wsStarted(t, s, "s_b", "t_b", "/src/app", "fld_8888888888888888", base.Add(time.Minute))
	all, err := s.WorkspaceSessions()
	if err != nil {
		t.Fatal(err)
	}
	for ws, want := range map[ids.WorkspaceID][]string{"ws_a": {"s_a", "s_c"}, "ws_d": {"s_d"}, "s_b": {"s_b"}, "ws_none": nil} {
		got, err := s.SessionsIn(ws)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, want) {
			t.Errorf("SessionsIn(%s) = %v, want %v", ws, got, want)
		}
		each := slices.Clone(all[ws])
		slices.Sort(each)
		if !slices.Equal(each, want) {
			t.Errorf("WorkspaceSessions()[%s] = %v, want %v", ws, each, want)
		}
	}
}
