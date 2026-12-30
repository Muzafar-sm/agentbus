package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
)

// Workspace is a workspace as its events describe it. A workspace is where
// turns run: a folder on a machine, and the one line its turns share, those of
// every session in it.
//
// All of it comes from the single workspace.created.
type Workspace struct {
	ID        string `json:"workspace"`
	Folder    string `json:"folder,omitempty" doc:"The person's folder the workspace runs in, for a workspace made before 0.6.11. Absent since: control keeps no path, and GET /api/v0/folders names the folder of folder_ref and machine."`
	FolderRef string `json:"folder_ref,omitempty" doc:"The folder's reference (fld_ and 16 hex digits), as its connector issued it."`
	Machine   string `json:"machine,omitempty" doc:"The machine that owns the folder (con_ and 16 hex digits). Absent only on a workspace recorded before machines were named."`
	// Mode is ModeDirect or ModeCopy, from its workspace.created (modeOf). The
	// place of a scratch has none.
	Mode string `json:"mode" doc:"The mode. direct: turns run in the person's folder as it is. copy: a workspace from before 0.7.7, whose turns ran in a copy of the folder. Copy is retired, so it takes no more turns. One made as sandbox by a release before 0.7.4 reads as copy."`
	// Folders are the workspace's folders, in order: one for a workspace made
	// with one folder (also in Folder and FolderRef, as before), several for
	// one made with several (Folder and FolderRef then empty, so nothing reads
	// one folder as the whole workspace). Empty for a workspace with no folder.
	Folders []WorkspaceFolder `json:"folders,omitempty" doc:"The workspace's folders, in order. One for a workspace with one folder, which folder and folder_ref also name; several for a workspace made with several, whose folder and folder_ref are then absent."`
	Created time.Time         `json:"created" doc:"When the workspace was created."`
	// ScratchOwn, on the place of a scratch only (api's scratchPlace, never
	// stored or shown): its session was asked for with scratch own.
	ScratchOwn bool `json:"-"`
	// From: the workspace's copy is made from another workspace's copy, at one
	// of its checkpoints (workspace.created's made_from). Nil for one made from
	// its folders.
	From *event.WorkspaceFrom `json:"from,omitempty" doc:"For a workspace made from another workspace's copy: that workspace and the checkpoint its copy starts from. Its changes are kept in the record and never applied to the folders. Absent for a workspace made from its folders."`
}

// WorkspaceFolder is one folder of a workspace.
type WorkspaceFolder struct {
	Name      ids.FolderName `json:"name" doc:"The folder's name: where it sits under the copy's top when the workspace has several folders, and the group its files are listed under. Empty for a workspace with one folder, whose copy is the folder itself."`
	Folder    string         `json:"folder,omitempty" doc:"The folder's path, kept only on the machine that owns it."`
	FolderRef string         `json:"folder_ref,omitempty" doc:"The folder's reference (fld_ and 16 hex digits)."`
}

// A workspace's modes (Workspace.Mode).
const (
	ModeDirect = "direct"
	ModeCopy   = "copy"
)

// modeOf is a workspace's mode from its workspace.created's sandbox. That
// event's mode adds nothing: one that says sandbox, from a release before
// 0.7.4, is a copy.
func modeOf(sandbox bool) string {
	if sandbox {
		return ModeCopy
	}
	return ModeDirect
}

// ErrNoWorkspace means no workspace.created names the id.
var ErrNoWorkspace = errors.New("store: no such workspace")

// resolvedWorkspace is the id a turn.started names as its workspace, or the
// session's own id when it names none (a pre-workspace turn, whose session is
// its workspace). A workspace's turns are the turns whose resolved workspace is
// its id.
const resolvedWorkspace = `COALESCE(NULLIF(json_extract(ts.data, '$.workspace'), ''), ts.session)`

// Workspace reads one workspace by id. found is false, with no error, when no
// workspace.created names it.
func (s *Store) Workspace(id ids.WorkspaceID) (w Workspace, found bool, err error) {
	w.ID = string(id)
	var folder, ref, machine, list, from sql.NullString
	var sandbox int
	var created int64
	err = s.r.QueryRow(`SELECT json_extract(data, '$.folder'), json_extract(data, '$.folder_ref'),
			json_extract(data, '$.machine'), COALESCE(json_extract(data, '$.sandbox'), 0), time,
			json_extract(data, '$.folders'), json_extract(data, '$.made_from')
		FROM events WHERE kind = ? AND json_extract(data, '$.workspace') = ? ORDER BY seq LIMIT 1`,
		string(event.WorkspaceCreated), string(id)).Scan(&folder, &ref, &machine, &sandbox, &created, &list, &from)
	if errors.Is(err, sql.ErrNoRows) {
		return w, false, nil
	}
	if err != nil {
		return w, false, fmt.Errorf("store: read workspace: %w", err)
	}
	w.Folder, w.FolderRef, w.Machine = folder.String, ref.String, machine.String
	if list.String != "" {
		var fs []event.WorkspaceFolderEntry
		if err := json.Unmarshal([]byte(list.String), &fs); err != nil {
			return w, false, fmt.Errorf("store: read workspace folders: %w", err)
		}
		for _, f := range fs {
			w.Folders = append(w.Folders, WorkspaceFolder{Name: ids.FolderName(f.Name), Folder: f.Folder, FolderRef: f.FolderRef})
		}
	} else if w.Folder != "" || w.FolderRef != "" {
		// A workspace with one folder, and every one made before several: a list
		// of one, with no name, as its copy is the folder itself.
		w.Folders = []WorkspaceFolder{{Folder: w.Folder, FolderRef: w.FolderRef}}
	}
	if from.String != "" {
		var f event.WorkspaceFrom
		if err := json.Unmarshal([]byte(from.String), &f); err != nil {
			return w, false, fmt.Errorf("store: read workspace source: %w", err)
		}
		w.From = &f
	}
	w.Mode = modeOf(sandbox != 0)
	w.Created = time.Unix(0, created).UTC()
	return w, true, nil
}

// Workspaces lists every workspace, newest first. Low volume: one read per
// workspace.
func (s *Store) Workspaces() ([]Workspace, error) {
	rows, err := s.r.Query(`SELECT json_extract(data, '$.workspace') FROM events
		WHERE kind = ? ORDER BY seq DESC`, string(event.WorkspaceCreated))
	if err != nil {
		return nil, fmt.Errorf("store: list workspaces: %w", err)
	}
	var wsIDs []ids.WorkspaceID
	for rows.Next() {
		var id sql.NullString
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list workspaces: %w", err)
		}
		if id.String != "" {
			wsIDs = append(wsIDs, ids.WorkspaceID(id.String))
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list workspaces: %w", err)
	}
	rows.Close()
	out := make([]Workspace, 0, len(wsIDs))
	for _, id := range wsIDs {
		w, found, err := s.Workspace(id)
		if err != nil {
			return nil, err
		}
		if found {
			out = append(out, w)
		}
	}
	return out, nil
}

// CreatedByKey reads the id (at idPath) and request_hash of the noun an
// idempotency key first created: the first event of kind whose idempotency_key
// is key. It is the key-first check a store-backed POST runs before any side
// effect, so a retry does no work. found is false for an empty key or a key no
// event of that kind carries.
func (s *Store) CreatedByKey(kind event.Kind, idPath, key string) (id, hash string, found bool, err error) {
	if key == "" {
		return "", "", false, nil
	}
	var gotID, gotHash sql.NullString
	err = s.r.QueryRow(`SELECT json_extract(data, '`+idPath+`'), json_extract(data, '$.request_hash')
		FROM events WHERE kind = ? AND json_extract(data, '$.idempotency_key') = ? ORDER BY seq LIMIT 1`,
		string(kind), key).Scan(&gotID, &gotHash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("store: created by key: %w", err)
	}
	return gotID.String, gotHash.String, true, nil
}

// WorkspaceOf resolves the workspace a session's turns run in: the workspace
// its session.created or turn.started names, or, for a session migrated from
// before workspaces (no workspace field on its events), the session's own id,
// which the migration records as its workspace. found is false for a session
// the record does not know. It is the single resolver a turn uses to find where
// it runs, so the API and the runner agree with the snapshot's fold.
func (s *Store) WorkspaceOf(session ids.SessionID) (workspace ids.WorkspaceID, found bool, err error) {
	var ws sql.NullString
	err = s.r.QueryRow(`SELECT json_extract(data, '$.workspace') FROM events
		WHERE session = ? AND kind IN ('session.created', 'turn.started')
			AND COALESCE(json_extract(data, '$.workspace'), '') <> '' ORDER BY seq DESC LIMIT 1`, string(session)).Scan(&ws)
	if err == nil {
		return ids.WorkspaceID(ws.String), true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, fmt.Errorf("store: workspace of: %w", err)
	}
	// A session with no workspace field is a migrated one: its workspace is its
	// own id. It is the session only when the record knows the session. This is
	// the one place a session becomes its own workspace id by conversion.
	known, err := s.Known(string(session))
	if err != nil {
		return "", false, err
	}
	if known {
		return ids.WorkspaceID(session), true, nil
	}
	return "", false, nil
}

// SessionWorkspace reads the workspace a session.created bound a session to,
// and its title. found is false when the session has no session.created (a
// session the record knows only through its turns, or an unknown one).
func (s *Store) SessionWorkspace(session string) (workspace, title string, found bool, err error) {
	var ws, t sql.NullString
	err = s.r.QueryRow(`SELECT json_extract(data, '$.workspace'), json_extract(data, '$.title') FROM events
		WHERE kind = ? AND session = ? ORDER BY seq LIMIT 1`, string(event.SessionCreated), session).Scan(&ws, &t)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("store: read session workspace: %w", err)
	}
	return ws.String, t.String, true, nil
}

// SessionOpening is what session's session.created says of who opened it: its
// origin, whose Session is the one it is below, and the keys it belongs to. Both are
// empty for a session with none; no owners also for one from before 0.7.6.
func (s *Store) SessionOpening(session string) (by event.Origin, owners []string, err error) {
	var origin, keys string
	err = s.r.QueryRow(`SELECT COALESCE(json_extract(data, '$.origin'), '{}'), COALESCE(json_extract(data, '$.owners'), '[]') FROM events
		WHERE kind = ? AND session = ? ORDER BY seq LIMIT 1`, string(event.SessionCreated), session).Scan(&origin, &keys)
	if errors.Is(err, sql.ErrNoRows) {
		return by, nil, nil
	}
	if err == nil {
		err = errors.Join(json.Unmarshal([]byte(origin), &by), json.Unmarshal([]byte(keys), &owners))
	}
	if err != nil {
		return event.Origin{}, nil, fmt.Errorf("store: read who opened a session: %w", err)
	}
	return by, owners, nil
}

// WorkspaceMaker is the session whose turn made workspace id (its
// workspace.created origin), or "" for a workspace the person made, or none.
func (s *Store) WorkspaceMaker(id ids.WorkspaceID) (session string, err error) {
	var m sql.NullString
	err = s.r.QueryRow(`SELECT json_extract(data, '$.origin.session') FROM events
		WHERE kind = ? AND json_extract(data, '$.workspace') = ? ORDER BY seq LIMIT 1`,
		string(event.WorkspaceCreated), string(id)).Scan(&m)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("store: read workspace maker: %w", err)
	}
	return m.String, nil
}

// EnsureDirectWorkspace creates a direct (sandbox false) workspace for a
// session that has none, using the session's own id as its workspace id. It
// is how a gateway or hook session gets its
// workspace at birth: whatever records such a session's first turn creates its
// workspace explicitly, so the one workspace reader never has a missing case
// (his rule, 2026-11-21). Idempotent (AppendOnce under wc_<session>), so a
// later turn of the same session changes nothing.
//
// machine is the connector that owns the folder, so the one workspace record
// carries where a turn runs (folder and machine), the way POST /workspaces
// does, and a multi-runner apply or preview of a direct workspace routes to the
// runner that holds it instead of misrouting on an empty machine. Empty means
// this service's own machine, as it does on every workspace.created.
func (s *Store) EnsureDirectWorkspace(session, folder, folderRef, machine string) error {
	if session == "" {
		return nil
	}
	sb := false
	_, err := s.AppendOnce(event.Event{ID: "wc_" + session, Kind: event.WorkspaceCreated,
		Time: time.Now().UTC(), Workspace: session, Folder: folder, FolderRef: folderRef, Machine: machine, Sandbox: &sb, Mode: ModeDirect})
	return err
}

// workspaceSessionsSQL is every (workspace, session) pair the record binds:
// a session.created or a turn.started that names its workspace. A session of
// no workspace field (from before workspaces) is its own workspace.
const workspaceSessionsSQL = `SELECT DISTINCT COALESCE(NULLIF(json_extract(data, '$.workspace'), ''), session), session FROM events
	WHERE kind IN ('session.created', 'turn.started') AND session <> ''`

// SessionsIn are the sessions of workspace ws, in one read: those whose
// session.created or turn.started names it, and ws itself when the record
// knows a session of that id from before workspaces. A policy's rule on a
// session holds for the workspace that holds it (api, decideWorkspace).
func (s *Store) SessionsIn(ws ids.WorkspaceID) ([]string, error) {
	rows, err := s.r.Query(`SELECT session FROM events WHERE json_extract(data, '$.workspace') = ?1 AND kind IN ('session.created', 'turn.started') AND session <> ''
		UNION SELECT session FROM events WHERE session = ?1 AND kind IN ('session.created', 'turn.started') AND COALESCE(json_extract(data, '$.workspace'), '') = ''
		ORDER BY 1`, string(ws))
	if err != nil {
		return nil, fmt.Errorf("store: read the workspace's sessions: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: read the workspace's sessions: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read the workspace's sessions: %w", err)
	}
	return out, nil
}

// WorkspaceSessions are the sessions of every workspace, by workspace, in one
// read: what a list of workspaces asks a policy about, once per request.
func (s *Store) WorkspaceSessions() (map[ids.WorkspaceID][]string, error) {
	rows, err := s.r.Query(workspaceSessionsSQL)
	if err != nil {
		return nil, fmt.Errorf("store: read the workspaces' sessions: %w", err)
	}
	defer rows.Close()
	out := map[ids.WorkspaceID][]string{}
	for rows.Next() {
		var ws, session string
		if err := rows.Scan(&ws, &session); err != nil {
			return nil, fmt.Errorf("store: read the workspaces' sessions: %w", err)
		}
		out[ids.WorkspaceID(ws)] = append(out[ids.WorkspaceID(ws)], session)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read the workspaces' sessions: %w", err)
	}
	return out, nil
}
