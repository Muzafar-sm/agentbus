package api

// POST /api/v0/workspaces, GET /api/v0/workspaces, GET /api/v0/workspaces/{id}
// and POST /api/v0/sessions. A workspace is where turns run: it owns the
// folder, the machine and the mode. A session is a label that groups a
// workspace's turns into a conversation. Each is created by its own POST, and a
// turn (POST /api/v0/turns) names the session its workspace comes from.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

// requestHash is the SHA-256 of a request's fields, stored on the created
// event so a retry with the same idempotency_key and other fields is refused.
func requestHash(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:])
}

// idempotentCreate is the one idempotency protocol every store-backed POST
// shares (his rule, 2026-11-21, after two review rounds found each hand-rolled
// copy drifting from POST /api/v0/turns). It is key-first: a key already used
// returns its noun through reply with no side effect (resolve is not called),
// or refuses with 409 (conflict) when the key carries other fields. On a fresh
// key it calls resolve to validate the rest, do any side effect and build the
// event with its id and idPath value set; the event is appended atomically
// under the key, and a concurrent first call that lost the race is reconciled
// the same way. hash is over the request's raw fields; resolve returns ok false
// once it has written its own error, and reply writes the created or found
// noun by id.
func (a *API) idempotentCreate(w http.ResponseWriter, r *http.Request, kind event.Kind, idPath, key, hash, conflict, newID string,
	resolve func() (event.Event, bool), reply func(id string)) {
	if key != "" {
		id, hitHash, found, err := a.cfg.Store.CreatedByKey(kind, idPath, key)
		if err != nil {
			a.internal(w)
			return
		}
		if found {
			if hitHash != hash {
				writeError(w, http.StatusConflict, conflict)
				return
			}
			reply(id)
			return
		}
	}
	e, ok := resolve()
	if !ok {
		return
	}
	e.IdempotencyKey, e.RequestHash = key, hash
	var existingID, existingHash string
	var stored bool
	err := a.withLive(r, func() error {
		var err error
		existingID, existingHash, stored, err = a.cfg.Store.AppendForKey(e, idPath)
		return err
	})
	if a.writeKeyEnded(w, r, err) {
		return
	}
	if err != nil {
		a.internal(w)
		return
	}
	if !stored {
		if existingHash != hash {
			writeError(w, http.StatusConflict, conflict)
			return
		}
		reply(existingID)
		return
	}
	reply(newID)
}

const (
	workspaceConflict = "idempotency_key already made a workspace with other fields; send a new key"
	sessionConflict   = "idempotency_key already made a session with other fields; send a new key"
)

const (
	badWorkspace = "the body must be one JSON object with folder (an absolute path or ~/...) or folder_ref, and optionally machine, mode and idempotency_key"
	badFolder    = "folder must be an absolute path or start with ~/, at most 4096 bytes"
	badSession   = "the body must be one JSON object with workspace, or agent with folder or folder_ref, and optionally title and idempotency_key"
	// Refusals of a session made from a folder. Fixed wording.
	sessionFolderAndWorkspace = "send workspace, or folder or folder_ref with agent, not both"
	sessionFolderBoth         = "send folder or folder_ref, not both"
	sessionFolderNoAgent      = "a session made from a folder needs agent: its mode picks the workspace"
	sessionFolderNoKey        = "a session made from a typed folder needs idempotency_key: the answer is 202 until the folder's machine checks it, and the same request sent again makes the session"
)

// WorkspaceRequest is the body of POST /api/v0/workspaces.
type WorkspaceRequest struct {
	Folder    string `json:"folder,omitempty" doc:"An absolute path, or one starting with ~/ for the home of the user that machine's runner runs as, to a directory on the machine named by machine, that the runner can read. Typing it is the grant: that machine's runner checks and registers it, and the workspace keeps only its reference. The request answers 202 with the check, and the workspace is made once the folder is registered. One of folder or folder_ref is required."`
	FolderRef string `json:"folder_ref,omitempty" doc:"A folder's reference (fld_ and 16 hex digits), from GET /api/v0/folders, in place of folder."`
	Machine   string `json:"machine,omitempty" doc:"The machine that holds the folder (con_ and 16 hex digits). With folder: the machine whose runner checks it; absent, the only machine online. With folder_ref: absent, the one machine whose report lists the folder."`
	// FoldersOf, in place of folder and folder_ref: a new workspace of another
	// workspace's folder (start_agent's first step).
	FoldersOf *WorkspaceFoldersOfRequest `json:"folders_of,omitempty" doc:"In place of folder and folder_ref: make a new workspace of the same folder, on the same machine, as another workspace. An empty object names your own turn's workspace; an API key must name one. A workspace you may not read is refused with 403."`
	// Agent: the saved agent the workspace is for, whose mode is the
	// workspace's when mode is left out.
	Agent ids.AgentID `json:"agent,omitempty" doc:"Optional: the saved agent the workspace is made for (its id, from GET /api/v0/agents). With no mode, the workspace takes that agent's mode. start_agent sends it."`
	Mode  string      `json:"mode,omitempty" doc:"The workspace's mode: direct. Turns run in the folder as it is, in the box unless their agent asks for none and its key allows it. Required without agent. Another word is refused with 400."`
	// sentHash: the hash of a request that names an agent, over its fields
	// as sent (agentKeyFirst). Its key is looked up before the agent's
	// mode, which can change, fills a field in, and every path that makes
	// its workspace records this hash, the folder check that makes one too.
	// A request with no agent hashes its fields as resolved.
	sentHash string
	// IdempotencyKey makes a retry safe: the same key returns the same workspace.
	IdempotencyKey string `json:"idempotency_key,omitempty" doc:"Optional, 1 to 128 characters of A-Z, a-z, 0-9 and . _ : -. A retry with the same key returns the workspace the key first created and makes nothing new."`
}

// WorkspaceFoldersOfRequest is POST /api/v0/workspaces' folders_of.
type WorkspaceFoldersOfRequest struct {
	Workspace string `json:"workspace,omitempty" doc:"The workspace whose folder the new one has (ws_ and 16 hex digits). Absent, for an agent's turn token: your own turn's workspace."`
}

// SessionRequest is the body of POST /api/v0/sessions.
type SessionRequest struct {
	Workspace      *string     `json:"workspace,omitempty" doc:"The workspace the session's turns run in (ws_ and 16 hex digits), from POST /api/v0/workspaces. Leave it out and send agent with folder or folder_ref to have AgentBus pick it from the agent's mode. Without either, with agent, a turn token and an API key open one with no folder, in a scratch of its own (scratch). With no agent, a turn token opens it where its own session works. Sent empty, it answers 400 for every token. An agent saved in Copy mode is refused in a workspace with 410."`
	Folder         string      `json:"folder,omitempty" doc:"In place of workspace, with agent: the folder the session works on, an absolute path or one starting with ~/ on the machine named by machine. Its machine's runner checks it first, so it needs idempotency_key: the answer is 202 with the folder check until the folder is registered, and the same request sent again then makes the session (201), or answers the check's refusal (400). AgentBus picks the workspace from the agent's mode, as for folder_ref."`
	FolderRef      string      `json:"folder_ref,omitempty" doc:"In place of workspace, with agent: the folder's reference (fld_ and 16 hex digits), from GET /api/v0/folders. AgentBus picks the workspace from the agent's mode: a direct agent gets the folder itself, and an agent saved in Copy mode, or a command, is refused with 410 (Copy is retired, 0.7.7). A direct agent works in the folder's oldest direct workspace (made the first time). The workspace records which it is (mode), and the reply names it."`
	Machine        string      `json:"machine,omitempty" doc:"With folder or folder_ref: the machine that holds the folder (con_ and 16 hex digits), as POST /api/v0/workspaces reads it. With scratch own: the machine its scratch opens on, one GET /api/v0/runners lists (400 for any other)."`
	Scratch        string      `json:"scratch,omitempty" doc:"For a new session that names no workspace and no folder: where it works. own: a new, empty scratch folder of its own, with agent (400 without). Opened by a turn token, it is on the asking turn's machine, recorded as the session is made, so a path the asker names means the same there; with machine, on that machine instead (a turn that works in no folder may name only its own, 403). Only that machine runs its turns: while it is offline or busy they wait, and when it cannot run the agent (its tool is not installed or not signed in there, or it lacks the wall) the turn ends failed with what is missing. Opened by an API key with no machine, it is on the machine that takes its first turn, as without scratch. When its first agent runs in the box, that scratch is boxed for good: everything that runs in it runs in the box, a person's command too, and git works there as in any folder (clone, config, hooks, commit). An agent of box: none, or one changed to it, is then refused there: its turn ends failed and says to ask it with scratch own, for a scratch of its own. asker: the asking turn's own scratch, 409 when the asking turn works in a folder, and 400 for an API key, which has no asker. Absent, with agent: own. Sent with workspace, folder or folder_ref it is 400; machine goes with own only. ask_agent sends it."`
	Title          string      `json:"title,omitempty" doc:"An optional name for the session, at most 120 characters. GET /api/v0/sessions shows it until a later rename or, without a title, the first message replaces it."`
	IdempotencyKey string      `json:"idempotency_key,omitempty" doc:"Optional, 1 to 128 characters of A-Z, a-z, 0-9 and . _ : -. A retry with the same key returns the session the key first created and makes nothing new."`
	Agent          ids.AgentID `json:"agent,omitempty" doc:"Optional: the session's agent, set as the session is made (event session.agent), so its row shows it from the start. A saved agent, by its id or its name (GET /api/v0/agents), or shell for a session of commands. Without it, the session's first agent's turn sets it. Every agent turn in the session then runs on it, and a turn naming another is refused with 409; a command runs in any session and changes nothing. A session whose agent is shell takes commands only. A removed or unknown agent is refused with 400. For a turn token that leaves workspace and folder out, it also picks the place: a scratch of its own (scratch). A step of an automation's run opens it in the asking turn's workspace, or, for an agent whose mode is narrower, in a new workspace of the agent's mode on the same folders. An agent whose mode AgentBus does not know is refused with 409 before anything is made. ask_agent sends it."`
	Report         string      `json:"report,omitempty" doc:"For a session a turn token opens: when the opening turn's session hears back. done (the default): once, when this session's work is done, with its latest turn's reply; a turn that ends while this session still has something of its own in flight (a turn queued or running, a result delivered into it and not yet read, an ask, review or command it started that has not come back) reports nothing, and a turn that fails or is stopped with nothing in flight reports too. every: each turn's reply as it ends. none: never; read the record (GET /api/v0/turns?session=) or register an on (POST /api/v0/ons). The new session is then below none, so an archive of the opening turn's session leaves it alone. An API key's sessions report to no session whatever it says."`
}

// ReportNone is SessionRequest.Report's choice to hear nothing: no on is made.
const ReportNone = "none"

// CreateSessionResponse is the answer to POST /api/v0/sessions.
type CreateSessionResponse struct {
	Session   string `json:"session" doc:"The new session's id. Name it as session on POST /api/v0/turns to run its turns."`
	Workspace string `json:"workspace,omitempty" doc:"The workspace the session's turns run in. Absent for a session with no folder: it works in scratch."`
	Title     string `json:"title,omitempty" doc:"The session's name, when one was given."`
}

// SessionCreated is the former name of CreateSessionResponse.
type SessionCreated = CreateSessionResponse

// createWorkspace serves POST /api/v0/workspaces.
func (a *API) createWorkspace(w http.ResponseWriter, r *http.Request) {
	var body WorkspaceRequest
	if !decodeObject(r, &body) {
		writeError(w, http.StatusBadRequest, badWorkspace)
		return
	}
	if msg := checkIdempotencyKey(body.IdempotencyKey); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	if msg := body.checkMode(); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	if body.Agent != "" {
		// The key first: a retry gets what its key made, whatever the
		// agent's mode is now (agentKeyFirst).
		if a.agentKeyFirst(w, r, &body) {
			return
		}
		if !a.agentMode(w, &body) {
			return
		}
	}
	if body.FoldersOf != nil && !a.foldersOf(w, r, &body) {
		return
	}
	// Cheap validation, before the key check: a bad request is refused whether
	// or not it reuses a key, and at no side effect.
	// Where a turn may make a workspace is checked here, once
	// (workspaceAuthority); the workspace records the turn that made it,
	// which is how its session later works in it (worksIn).
	c := callerOf(r)
	if !c.limits.makes(a, w, &body) {
		return
	}
	maker := c.origin()
	if (body.Folder == "") == (body.FolderRef == "") {
		writeError(w, http.StatusBadRequest, "send folder or folder_ref, not both and not neither")
		return
	}
	if body.Machine != "" && !queue.ConnectorShape.MatchString(body.Machine) {
		writeError(w, http.StatusBadRequest, "machine must be "+queue.ConnectorShape.String())
		return
	}
	if body.FolderRef != "" && !queue.FolderRefShape.MatchString(body.FolderRef) {
		writeError(w, http.StatusBadRequest, "folder_ref must be "+queue.FolderRefShape.String())
		return
	}
	sandbox := false
	hash := body.hashOr(requestHash(withMaker([]string{body.Folder, body.FolderRef, body.Machine}, maker)...))
	if body.Folder != "" {
		// A typed folder is checked on its machine first, as a job; the
		// workspace is made once it is registered (typedfolder.go).
		if a.cfg.Queue == nil {
			writeError(w, http.StatusNotFound, noTurns)
			return
		}
		if !typedFolderShape(body.Folder) {
			writeError(w, http.StatusBadRequest, badFolder)
			return
		}
		a.typedWorkspace(w, r, body.Machine, body.Folder, body.IdempotencyKey, hash, body.sentHash,
			event.Event{Sandbox: &sandbox, Mode: store.ModeDirect, Origin: maker})
		return
	}
	id := queue.NewID("ws_")
	a.idempotentCreate(w, r, event.WorkspaceCreated, "$.workspace", body.IdempotencyKey, hash, workspaceConflict, id,
		func() (event.Event, bool) {
			ref, conn := body.FolderRef, body.Machine
			if conn == "" && a.cfg.Queue != nil {
				// A folder_ref with no machine is on the machine whose report
				// holds it, when only one does: control has no machine of its
				// own, in agentbus up as in agentbus server. A bare service with
				// no queue (a test) runs no turns and keeps the empty machine.
				var msg string
				if conn, msg = a.machineOfRef(ref); msg != "" {
					if msg == "internal" {
						a.internal(w)
					} else {
						writeError(w, http.StatusBadRequest, msg)
					}
					return event.Event{}, false
				}
			}
			return event.Event{ID: "wc_" + id, Kind: event.WorkspaceCreated, Time: a.cfg.Now().UTC(),
				Workspace: id, FolderRef: ref, Machine: conn, Sandbox: &sandbox, Mode: store.ModeDirect, Origin: maker}, true
		},
		func(wsID string) { a.replyWorkspace(w, wsID) })
}

// machineOfRef is the machine whose report holds the folder ref, when exactly
// one does; else msg says why not ("internal" for a read that failed).
func (a *API) machineOfRef(ref string) (machine, msg string) {
	all, err := a.cfg.Queue.Folders(queue.DefaultTeam)
	if err != nil {
		return "", "internal"
	}
	for _, f := range all {
		if f.Ref != ref || f.Machine == machine {
			continue
		}
		if machine != "" {
			return "", "folder_ref " + ref + " is on more than one machine; name its machine as machine, from GET /api/v0/folders"
		}
		machine = f.Machine
	}
	if machine == "" {
		return "", "a folder_ref needs machine, from GET /api/v0/folders"
	}
	return machine, ""
}

// badMode: a mode that names none.
const badMode = "mode must be direct"

// checkMode checks the body's mode, which an agent named says when it is left
// out (agentMode). It answers why not, or "".
func (b *WorkspaceRequest) checkMode() string {
	if b.Mode == store.ModeDirect || b.Mode == "" && b.Agent != "" {
		return ""
	}
	return badMode
}

// Refusals of a workspace an agent's turn token may not make. Fixed wording.
const (
	agentNoWorkspace = "a turn token has no workspace, so it has no folders to make a workspace of"
	agentPathRefused = "an agent that works in no folder cannot name one by path"
	// turnWorkspaceRefused: a session opened in a workspace that is not the
	// turn's own (worksIn).
	turnWorkspaceRefused = "a turn that works in no folder opens sessions only in its own scratch and the workspaces its session made: a session's edits land in its workspace"
)

// workspaceAuthority checks that g may make the workspace body asks for, and has
// written the 403 when it may not: a fact of where g's edits land, not of what
// its key allows, which the door asked. A turn that works in the folder as it is
// makes any workspace the person may (his call, 2026-12-10), on the machine of its
// own workspace when body names none. A turn with no folder makes none.
func (a *API) workspaceAuthority(w http.ResponseWriter, g run.Grant, body *WorkspaceRequest) bool {
	ownID, found, err := a.workspaceOf(g.Session)
	if err != nil {
		a.internal(w)
		return false
	}
	var own store.Workspace
	if found {
		if own, found, err = a.cfg.Store.Workspace(ownID); err != nil {
			a.internal(w)
			return false
		}
	}
	if !found || !g.InFolder {
		writeError(w, http.StatusForbidden, agentNoWorkspace)
		return false
	}
	if body.Machine == "" {
		body.Machine = a.machineOf(own)
	}
	return true
}

// withMaker adds the session of the turn that makes a workspace to its request
// hash's parts: the same idempotency_key sent by another maker is another
// request, never the first maker's workspace handed back. The person's
// requests hash as they always have.
func withMaker(parts []string, o *event.Origin) []string {
	if o == nil {
		return parts
	}
	return append(parts, "maker", o.Session)
}

// getWorkspace serves GET /api/v0/workspaces/{id}. A workspace still being
// made is 404, as before it is made, but says so and names its folder check,
// the state to wait on; one whose check was refused says why.
func (a *API) getWorkspace(w http.ResponseWriter, _ *http.Request, id string) {
	ws, check, refused, found, err := a.workspaceOrPending(ids.WorkspaceID(id))
	switch {
	case err != nil:
		a.internal(w)
	case !found:
		writeError(w, http.StatusNotFound, "no such workspace")
	case check == "":
		writeJSON(w, http.StatusOK, ws)
	case refused == queue.AwaitsGone:
		writeError(w, http.StatusNotFound, refused)
	case refused != "":
		writeError(w, http.StatusNotFound, "this workspace was not made: its folder check "+check+" was refused: "+refused)
	default:
		writeError(w, http.StatusNotFound, "this workspace is still being made: its folder check "+check+" runs; GET /api/v0/machine-actions/"+check+" says when it is done")
	}
}

// workspaceOf is the workspace a session's turns run in, and whether the record
// knows the id as a session at all. It is the ONE door from a session id to a
// workspace id: store.WorkspaceOf (which gives a migrated session its own id as
// its workspace), then, for a session the store does not yet know but whose
// turn the queue holds, queue.SessionWorkspace. found is false only for an id
// neither knows as a session -- a workspace id among them -- and the caller
// answers 404, never a raw cast that would let a workspace id masquerade as a
// session and probe its own copy row.
func (a *API) workspaceOf(session string) (ids.WorkspaceID, bool, error) {
	ws, found, err := a.cfg.Store.WorkspaceOf(ids.SessionID(session))
	if err != nil || found {
		return ws, found, err
	}
	if a.cfg.Queue == nil {
		return "", false, nil
	}
	return a.cfg.Queue.SessionWorkspace(queue.DefaultTeam, ids.SessionID(session))
}

// requireSession resolves session to its workspace and writes 404 ("no such
// session") or 500 when it cannot, so session routes share one existence gate.
func (a *API) requireSession(w http.ResponseWriter, session string) (ids.WorkspaceID, bool) {
	ws, found, err := a.workspaceOf(session)
	if err != nil {
		a.internal(w)
		return "", false
	}
	if !found {
		writeError(w, http.StatusNotFound, "no such session")
		return "", false
	}
	return ws, true
}

// decodeOptional reads an optional JSON object body into a T: an empty body is
// the zero T. It writes the 400 with refusal and returns false on a malformed
// body.
func decodeOptional[T any](w http.ResponseWriter, r *http.Request, refusal string) (T, bool) {
	var body T
	data, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "the body could not be read")
		return body, false
	}
	// A non-empty body must be exactly one JSON object, the same as decodeObject:
	// null decodes into body with no error but is not an object, and a trailing
	// } or ] leaves json.Decoder.More() false, so both are refused here.
	if t := bytes.TrimLeft(data, " \t\r\n"); len(t) > 0 {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if t[0] != '{' || dec.Decode(&body) != nil || dec.More() || dec.Decode(&struct{}{}) != io.EOF {
			writeError(w, http.StatusBadRequest, refusal)
			return body, false
		}
	}
	return body, true
}

// WorkspacesPage is a page of workspaces.
type WorkspacesPage struct {
	Workspaces []store.Workspace `json:"workspaces" doc:"The workspaces the caller's key may read, newest first."`
}

// listWorkspaces serves GET /api/v0/workspaces: the workspaces the caller's
// reach holds, every one for the owner.
func (a *API) listWorkspaces(w http.ResponseWriter, r *http.Request) {
	ws, err := a.cfg.Store.Workspaces()
	if err != nil {
		a.internal(w)
		return
	}
	// Each workspace is asked of the caller's policy, on every session of it
	// (read for the whole list at once).
	{
		c := callerOf(r)
		sessions, err := a.cfg.Store.WorkspaceSessions()
		if err != nil {
			a.internal(w)
			return
		}
		kept := make([]store.Workspace, 0, len(ws))
	each:
		for _, x := range ws {
			in := sessions[ids.WorkspaceID(x.ID)]
			for _, s := range in {
				if !c.keepsIn("listWorkspaces", s) {
					continue each
				}
			}
			if len(in) == 0 && !c.keepsIn("listWorkspaces", "") {
				continue
			}
			kept = append(kept, x)
		}
		ws = kept
	}
	writeJSON(w, http.StatusOK, WorkspacesPage{Workspaces: ws})
}

// createSession serves POST /api/v0/sessions.
func (a *API) createSession(w http.ResponseWriter, r *http.Request) {
	var body SessionRequest
	if !decodeObject(r, &body) {
		writeError(w, http.StatusBadRequest, badSession)
		return
	}
	if msg := checkIdempotencyKey(body.IdempotencyKey); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	if msg := checkReport(body.Report); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	plan := &sessionPlan{}
	if !a.openSession(w, r, body, plan) {
		return
	}
	// A first turn is held to this by firstTurn too. A turn's scratch own is
	// held here as the asker's scratch is: its session is under the asker's copy.
	c := callerOf(r)
	if plan.created != nil && !a.mayAskUnboxed(w, c, plan.scratch, plan.own) {
		return
	}
	var err error
	if a.cfg.Queue == nil {
		err = a.recordPlan(plan)
	} else {
		err = a.cfg.Queue.OpenSession(queue.DefaultTeam, c.actor(), a.opening(plan))
	}
	switch {
	case plan.created == nil && (errors.Is(err, queue.ErrTreeRevoked) || errors.Is(err, queue.ErrRunEnded)):
		// Its key made the session before, and a request sent again is told so, as
		// POST /api/v0/turns tells it. It writes nothing.
	case a.writeKeyEnded(w, r, err):
		return
	case errors.Is(err, errPlanTaken):
		// Another request with its key, sent at once, was first.
		writeError(w, http.StatusConflict, sessionConflict)
		return
	case err != nil:
		a.internal(w)
		return
	}
	ws, title, ok, err := a.cfg.Store.SessionWorkspace(plan.session)
	if err != nil || !ok {
		a.internal(w)
		return
	}
	if _, scratch, err := a.cfg.Store.ScratchAt(ids.WorkspaceID(ws)); err != nil {
		a.internal(w)
		return
	} else if scratch {
		ws = "" // it has a scratch, and no workspace
	}
	writeJSON(w, http.StatusCreated, CreateSessionResponse{Session: plan.session, Workspace: ws, Title: title})
}

// checkReport is the one check of a report a request sends, on POST
// /api/v0/sessions and on a first turn: why it is refused, or "".
func checkReport(report string) string {
	switch report {
	case "", queue.OnReportDone, queue.OnReportEvery, ReportNone:
		return ""
	}
	return "report must be done, every or none"
}

// openSession plans the session body asks for, or finds the one its
// idempotency key made: plan then holds it. Any other outcome (a refusal,
// a typed folder's 202) is answered on w, and ok is false. It is the one
// place a session is opened: POST /api/v0/sessions and every first turn (POST
// /api/v0/turns and a timer's, firstTurn) come here, so where a session opens
// is decided once (TestOneDoorOpensASession). body.Report is checked (checkReport).
// Nothing is written: what opening it writes (the workspace, the session
// with its key, its agent, the opener's on) is put in plan, for one write of the
// queue to keep whole or not at all (opening): queue.OpenSession's, or its first
// turn's.
func (a *API) openSession(w http.ResponseWriter, r *http.Request, body SessionRequest, plan *sessionPlan) (ok bool) {
	// A workspace sent empty names no workspace: it is refused, never read
	// as left out (gap 12-07: "workspace":"" made a session a turn was then
	// queued in).
	if body.Workspace != nil && *body.Workspace == "" {
		writeError(w, http.StatusBadRequest, "workspace must name a workspace: leave it out or send a workspace id, never an empty one")
		return false
	}
	// The session's agent, read as it is now, once the key is known to make
	// a new session (resolve, below): a retry of a key that made one answers
	// it even when its agent was removed since. It is set once the session
	// is recorded (store.SetSessionAgent), a retry's too.
	var own agents.Agent
	// named: body.Agent may still be a name, as sent.
	named := body.Agent != "" && !a.isAgentID(body.Agent)
	readOwn := func() bool {
		if body.Agent == "" {
			return true
		}
		// By its id or its name, as a first turn takes it. The key's hash has
		// what was sent, so a retry finds its session once the agent has
		// another name.
		var msg string
		if body.Agent, msg = a.namedAgentID(body.Agent); msg != "" {
			writeError(w, http.StatusBadRequest, msg)
			return false
		}
		named = false
		var err error
		if own, err = a.resolveAgent(body.Agent); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return false
		}
		return true
	}
	// A turn token creates a session in its own workspace (the ask opens one
	// beside the asker, in the same copy) or in one its session made; the main
	// token names any. The
	// keys it belongs to are recorded on the session, which say whose turns may
	// send to it (sendRefusal), now that asks share one workspace.
	c := callerOf(r)
	if c.step != nil {
		body.Report = ReportNone // what a step starts reports to its run
	}
	// A session made from a folder names no workspace: the agent's mode
	// picks it (agentWorkspace), once the request is known to be new.
	fromFolder := body.Folder != "" || body.FolderRef != ""
	switch {
	case body.Scratch != "" && body.Scratch != ScratchOwn && body.Scratch != ScratchAsker:
		writeError(w, http.StatusBadRequest, scratchBad)
		return false
	case body.Scratch != "" && (body.Workspace != nil || fromFolder):
		writeError(w, http.StatusBadRequest, scratchBeside)
		return false
	case body.Scratch == ScratchOwn && body.Agent == "":
		writeError(w, http.StatusBadRequest, scratchNoAgent)
		return false
	case body.Scratch == ScratchOwn && body.Machine != "" && !queue.ConnectorShape.MatchString(body.Machine):
		writeError(w, http.StatusBadRequest, "machine must be "+queue.ConnectorShape.String())
		return false
	}
	if fromFolder {
		switch {
		case body.Workspace != nil:
			writeError(w, http.StatusBadRequest, sessionFolderAndWorkspace)
			return false
		case body.Folder != "" && body.FolderRef != "":
			writeError(w, http.StatusBadRequest, sessionFolderBoth)
			return false
		case body.Agent == "":
			writeError(w, http.StatusBadRequest, sessionFolderNoAgent)
			return false
		case body.Machine != "" && !queue.ConnectorShape.MatchString(body.Machine):
			writeError(w, http.StatusBadRequest, "machine must be "+queue.ConnectorShape.String())
			return false
		case body.FolderRef != "" && !queue.FolderRefShape.MatchString(body.FolderRef):
			writeError(w, http.StatusBadRequest, "folder_ref must be "+queue.FolderRefShape.String())
			return false
		case body.Folder != "" && !typedFolderShape(body.Folder):
			writeError(w, http.StatusBadRequest, badFolder)
			return false
		case body.Folder != "" && body.IdempotencyKey == "":
			writeError(w, http.StatusBadRequest, sessionFolderNoKey)
			return false
		case a.cfg.Queue == nil:
			writeError(w, http.StatusNotFound, noTurns)
			return false
		}
	} else if body.Machine != "" && body.Scratch != ScratchOwn {
		writeError(w, http.StatusBadRequest, "machine goes with folder or folder_ref, or with scratch own")
		return false
	}
	// byDefault says the scratch own is AgentBus's choice, not the request's.
	byDefault, askedFrom := false, ids.WorkspaceID("")
	if !fromFolder && body.Workspace == nil && body.Scratch == "" {
		var ok bool
		if body.Scratch, askedFrom, ok = a.askScratch(w, c, body.Agent); !ok {
			return false
		}
		byDefault = body.Scratch != ""
	}
	var wsID ids.WorkspaceID
	if body.Workspace != nil {
		wsID = ids.WorkspaceID(*body.Workspace)
	}
	if wsID == "" && !fromFolder && body.Scratch != ScratchOwn {
		// The grant's home when the body names none: an ask opens its session
		// beside the asker, in its own workspace.
		home, ok := c.limits.home(a, w)
		if !ok {
			return false
		}
		wsID = home
	}
	if body.Scratch == ScratchAsker && !a.askerHasScratch(w, wsID) {
		return false
	}
	// No folder and no turn to open beside, or scratch own: the session has a
	// scratch of its own, for its agent. With no agent the request names no
	// place at all.
	ownScratch := body.Scratch == ScratchOwn || wsID == "" && !fromFolder && body.Agent != ""
	if wsID != "" {
		// The session's turns put their edits there.
		if !a.mayWorkIn(w, c, wsID, turnWorkspaceRefused) {
			return false
		}
	}
	if !fromFolder && !ownScratch && !sessionID.MatchString(string(wsID)) {
		writeError(w, http.StatusBadRequest, "workspace must be "+sessionID.String()+", or send agent, with or without a folder")
		return false
	}
	asker := c.origin()
	from := asker
	if l, ok := c.limits.(timerLimits); ok {
		// A timer made in a turn says so on the session it opens, or that
		// session would leave the copy the turn was held to (store.UnderCopy).
		from = l.origin()
	} else if asker != nil && body.Report == ReportNone {
		// Nothing comes back, so it is no ask: the session is below none, and an
		// archive of the turn's leaves it alone. So it is with a step's, whose
		// result is its run's.
		root := *asker
		root.Session, root.MadeIn = "", asker.Session
		from = &root
	}
	title := ""
	if body.Title != "" {
		var msg string
		if title, msg = normalizeTitle(body.Title); msg != "" {
			writeError(w, http.StatusBadRequest, msg)
			return false
		}
	}
	// The asker is part of the request: two turn tokens (or a turn token and the
	// API key) reusing one idempotency_key and title in the same workspace are
	// different asks, so the hash separates them (a shared key would otherwise
	// hand the second caller the first's session, with the wrong asker).
	askerSession := ""
	if asker != nil {
		askerSession = asker.Session
	}
	report := body.Report
	if report == "" {
		report = queue.OnReportDone
	}
	parts := []string{string(wsID), title, askerSession, "report=" + report, "agent=" + string(body.Agent)}
	switch {
	case byDefault:
		// The place was left out, so the hash says only where the ask came
		// from, whatever the default is: a retry finds the session its first
		// send made, and works where that one does.
		parts[0] = string(askedFrom)
	case ownScratch:
		parts[0] = "scratch"
	}
	if body.Scratch != "" && !byDefault {
		// Sent, it is part of the ask, and so are who asks and the machine as
		// sent; left out it adds nothing.
		parts = append(parts, "scratch="+body.Scratch, "asker="+askerSession, "machine="+body.Machine)
	}
	if fromFolder {
		// The folder is the request's place in place of a workspace.
		parts = append(parts, "folder="+body.Folder, "folder_ref="+body.FolderRef, "machine="+body.Machine)
	}
	// Only a session that leaves its workspace to AgentBus may get a narrower
	// one: a request naming the same workspace is another.
	narrow := body.Agent != "" && body.Workspace == nil && !fromFolder && body.Scratch != ScratchOwn && asker != nil
	if body.Agent != "" && (narrow || byDefault) {
		parts = append(parts, "narrow")
	}
	hash := requestHash(parts...)
	id := queue.NewID("")
	if body.IdempotencyKey != "" {
		// From the key: two sends of one request plan one session, so the
		// second finds what the first wrote, its job too.
		id = requestHash("turn session", body.IdempotencyKey, hash)[:16]
	}
	// resolve is the session.created to write, once the key is known to make a
	// new session.
	resolve := func() (event.Event, bool) {
		if !readOwn() {
			return event.Event{}, false
		}
		owners, err := a.ownersOf(c)
		if a.writeKeyEnded(w, r, err) {
			return event.Event{}, false
		}
		if err != nil {
			a.internal(w)
			return event.Event{}, false
		}
		if fromFolder {
			// An agent saved in Copy mode is refused here, before its folder
			// is checked or anything is made (copyAgentRefused).
			if a.copyAgentRefused(w, own) {
				return event.Event{}, false
			}
			p, ok := a.folderPlace(w, r, c, body)
			if !ok {
				return event.Event{}, false
			}
			p.plan = plan
			made, ok := a.agentWorkspace(w, c, own, p)
			if !ok {
				return event.Event{}, false
			}
			wsID = ids.WorkspaceID(made)
		}
		if ownScratch {
			// The machine a scratch own is on from the start (scratchMachine),
			// read once the key is known to make a new session; "" leaves it to
			// the runner that takes its first turn.
			scratchOn := ""
			if body.Scratch == ScratchOwn {
				var ok bool
				if scratchOn, ok = a.scratchMachine(w, c, body.Machine); !ok {
					return event.Event{}, false
				}
			}
			owner := ids.SessionID(id)
			plan.workspace, plan.scratch = scratchPlace(owner, scratchOn, body.Scratch == ScratchOwn), owner
			return event.Event{ID: "sc_" + id, Kind: event.SessionCreated, Time: a.cfg.Now().UTC(), Session: id, Workspace: id, Machine: scratchOn, ScratchOwn: body.Scratch == ScratchOwn,
				Title: title, Origin: from, Owners: owners}, true
		}
		// A workspace still being made (its folder is being checked)
		// takes the session: its turns wait for the workspace
		// (pendingWorkspace). One whose check was refused does not.
		// A turn whose session has no folder opens one that shares its scratch.
		ws, scratch, _, refused, ok, err := a.place(wsID)
		if scratch != "" && body.Workspace != nil {
			ok = false // a scratch is no workspace to name
		}
		if fromFolder {
			ws, ok, err = plan.workspace, true, nil // as planned, written or not
		} else {
			// The asker's own place; askedWorkspace, below, plans another for a
			// narrower agent.
			plan.workspace, plan.scratch = ws, scratch
		}
		if err != nil {
			a.internal(w)
			return event.Event{}, false
		}
		if !ok {
			writeError(w, http.StatusNotFound, "no such workspace")
			return event.Event{}, false
		}
		if refused != "" {
			writeError(w, http.StatusBadRequest, refused)
			return event.Event{}, false
		}
		// No session opens in a copy: its turns would never run.
		if scratch == "" && ws.Mode == store.ModeCopy && a.cfg.Queue != nil && !a.turnMayRun(w, queue.Spec{Workspace: ids.WorkspaceID(ws.ID), Isolate: true}, "") {
			return event.Event{}, false
		}
		switch {
		case fromFolder:
			// Picked from the agent's mode (agentWorkspace).
		case narrow:
			if ws.ID, ok = a.askedWorkspace(w, c, ws, scratch, string(body.Agent), plan); !ok {
				return event.Event{}, false
			}
		case body.Agent != "":
			// The caller named this workspace, and the session's agent is
			// bound with it, so a workspace that gives it more room than
			// its mode is refused now, as its first turn would be
			// (queue.ModeRefusal), before anything is recorded.
			// agentWorkspace holds every path where AgentBus picks.
			where := queue.Spec{AgentID: body.Agent, AgentName: own.Name, AgentMode: own.Mode}
			placeOn(&where, ws, scratch)
			if no := queue.ModeRefusal(queue.KindTurn, where); no != nil {
				writeTurnRefused(w, no)
				return event.Event{}, false
			}
		}
		return event.Event{ID: "sc_" + id, Kind: event.SessionCreated, Time: a.cfg.Now().UTC(),
			Session: id, Workspace: ws.ID, Title: title, Origin: from, Owners: owners}, true
	}
	found := false
	if body.IdempotencyKey != "" {
		var made, hitHash string
		var err error
		if made, hitHash, found, err = a.cfg.Store.CreatedByKey(event.SessionCreated, "$.session", body.IdempotencyKey); err != nil {
			a.internal(w)
			return false
		}
		if found && hitHash != hash {
			writeError(w, http.StatusConflict, sessionConflict)
			return false
		}
		if found {
			plan.session = made
			in, there, err := a.cfg.Store.WorkspaceOf(ids.SessionID(made))
			if err == nil && there {
				plan.workspace, plan.scratch, _, _, _, err = a.place(in)
			}
			if err != nil {
				a.internal(w)
				return false
			}
		}
	}
	if !found {
		e, ok := resolve()
		if !ok {
			return false
		}
		e.IdempotencyKey, e.RequestHash = body.IdempotencyKey, hash
		plan.created, plan.session = &e, id
	} else if body.Agent != "" {
		// A retry that sent a name: its session has the agent that name was
		// then. One with none, as a fault left it, takes the one it is now.
		had, bound, err := a.cfg.Store.SessionAgent(ids.SessionID(plan.session))
		switch {
		case err != nil:
			a.internal(w)
			return false
		case !bound:
			if !readOwn() {
				return false
			}
		case named:
			body.Agent = had
		case had != body.Agent:
			writeError(w, http.StatusConflict, otherAgent(had, body.Agent))
			return false
		}
	}
	plan.agent, plan.own = body.Agent, own
	if asker != nil && body.Report != ReportNone {
		plan.ons = append(plan.ons, a.reportBackOn(plan.session, body.Report, "session/"+plan.session, c, asker))
	}
	return true
}

// askedWorkspace is the workspace an asked session opens in: the asker's
// own (ws), unless the asked agent's mode refuses it there. An agent that is not saved,
// or no saved agents, leaves ws: its turn names it and is refused there as
// before. false once it has answered why not.
func (a *API) askedWorkspace(w http.ResponseWriter, c *caller, ws store.Workspace, scratch ids.SessionID, agent string, plan *sessionPlan) (string, bool) {
	if a.cfg.Agents == nil {
		return ws.ID, true
	}
	ag, err := a.cfg.Agents.Get(ids.AgentID(agent))
	if err != nil {
		return ws.ID, true
	}
	return a.agentWorkspace(w, c, ag, sessionPlace{asker: &ws, scratch: scratch, plan: plan})
}

// sessionPlace is what a session that names no workspace starts from: the
// asker's own workspace (an ask), or one folder on its machine (a session
// made from a folder).
type sessionPlace struct {
	asker     *store.Workspace
	scratch   ids.SessionID // the session whose scratch asker is, "" for a workspace
	folderRef string
	machine   string
	// plan takes the workspace's write (openSession).
	plan *sessionPlan
}

// agentWorkspace is the one rule for the workspace of a session whose
// caller leaves it to AgentBus: the agent's mode picks it, so the agent
// never has more room than its mode (queue.ModeRefusal).
//
// From an asker's workspace: that workspace. From a folder: a direct agent gets
// the folder itself (folderDirectWorkspace). An agent saved in Copy mode, and a
// command from a folder, which has no mode, are refused, and nothing is made
// (copyAgentRefused). An agent whose mode AgentBus does not know is refused with
// 409 before anything is made. false once it has answered why not.
func (a *API) agentWorkspace(w http.ResponseWriter, c *caller, ag agents.Agent, p sessionPlace) (string, bool) {
	where := queue.Spec{AgentID: ag.ID, AgentName: ag.Name, AgentMode: ag.Mode}
	if ws := p.asker; ws != nil {
		placeOn(&where, *ws, p.scratch)
		if no := queue.ModeRefusal(queue.KindTurn, where); no != nil {
			writeTurnRefused(w, no)
			return "", false
		}
		return ws.ID, true
	}
	if a.copyAgentRefused(w, ag) {
		return "", false
	}
	if no := queue.ModeRefusal(queue.KindTurn, where); no != nil {
		writeTurnRefused(w, no)
		return "", false
	}
	return a.folderDirectWorkspace(w, c, p)
}

// copyAgentRefused refuses work on a folder with no workspace for an agent saved
// in Copy mode (queue.CopyAgentRetired) and for a command, which has no mode
// (queue.CommandNoMode). Neither is put in the folder as it is for it: that edits
// the person's folder at once, and nobody chose that. true once it has answered.
func (a *API) copyAgentRefused(w http.ResponseWriter, ag agents.Agent) bool {
	switch ag.Mode {
	case "":
		writeError(w, http.StatusGone, queue.CommandNoMode)
	case settings.ModeCopy:
		writeError(w, http.StatusGone, queue.CopyAgentRetired(ag.Name))
	default:
		return false
	}
	return true
}

// folderDirectWorkspace is the workspace of a direct agent's session made
// from a folder: the folder itself, in the folder's oldest direct workspace
// on its machine (one folder, not made from a copy), so every direct
// session of a folder shares one. With none, one is made, under an id from
// the machine and the folder, so two sessions made at once make one. A
// turn token opens it only where its edits may land: one it makes is checked by
// workspaceAuthority, one it finds as any named workspace is (worksIn). false once it
// has answered why not.
func (a *API) folderDirectWorkspace(w http.ResponseWriter, c *caller, p sessionPlace) (string, bool) {
	all, err := a.cfg.Store.Workspaces()
	if err != nil {
		a.internal(w)
		return "", false
	}
	found := ""
	for _, x := range all {
		// Newest first, so the last match is the oldest.
		if x.Mode == store.ModeDirect && x.FolderRef == p.folderRef && x.Machine == p.machine && len(x.Folders) <= 1 && x.From == nil {
			found = x.ID
		}
	}
	if found != "" {
		if !a.mayWorkIn(w, c, ids.WorkspaceID(found), turnWorkspaceRefused) {
			return "", false
		}
		ws, ok, err := a.cfg.Store.Workspace(ids.WorkspaceID(found))
		if err != nil || !ok {
			a.internal(w)
			return "", false
		}
		p.plan.workspace = ws
		return found, true
	}
	sb := false
	body := WorkspaceRequest{Mode: store.ModeDirect, Machine: p.machine, FolderRef: p.folderRef}
	if !c.limits.makes(a, w, &body) {
		return "", false
	}
	id := "ws_" + requestHash("direct workspace", body.Machine, body.FolderRef)[:16]
	e := event.Event{ID: "wc_" + id, Kind: event.WorkspaceCreated, Time: a.cfg.Now().UTC(),
		Workspace: id, FolderRef: body.FolderRef, Machine: body.Machine, Sandbox: &sb, Mode: store.ModeDirect, Origin: c.origin()}
	p.plan.planWorkspace(e)
	return id, true
}

// folderPlace is the folder of a session made from one, by its reference
// and machine. A typed folder is checked on its machine first, as a
// folder.check machine action checks one, under the request's key: until it
// is registered this answers 202 with the check, and the same request sent
// again finds it. Only a turn that works in the folder as it is types a folder
// (agentLimits.machines). false once it has answered.
func (a *API) folderPlace(w http.ResponseWriter, r *http.Request, c *caller, body SessionRequest) (sessionPlace, bool) {
	if body.Folder == "" {
		machine := body.Machine
		if machine == "" {
			var msg string
			if machine, msg = a.machineOfRef(body.FolderRef); msg == "internal" {
				a.internal(w)
				return sessionPlace{}, false
			} else if msg != "" {
				writeError(w, http.StatusBadRequest, msg)
				return sessionPlace{}, false
			}
		}
		return sessionPlace{folderRef: body.FolderRef, machine: machine}, true
	}
	machine, status, msg := a.typedMachine(body.Machine)
	if msg != "" {
		a.typedRefused(w, status, msg)
		return sessionPlace{}, false
	}
	if reach, err := c.limits.machines(a); err != nil {
		a.internal(w)
		return sessionPlace{}, false
	} else if !reach.home(machine) {
		writeError(w, http.StatusForbidden, agentPathRefused)
		return sessionPlace{}, false
	}
	job, ok := a.checkFolders(w, r, queue.FolderRequest{Machine: machine, Paths: []string{body.Folder}, Key: "session." + body.IdempotencyKey})
	if !ok {
		return sessionPlace{}, false
	}
	if job.Ended == nil {
		act, _ := a.machineActionOf(job)
		writeJSON(w, http.StatusAccepted, act)
		return sessionPlace{}, false
	}
	res, refused := folderCheckOutcome(job)
	if refused != "" {
		writeError(w, http.StatusBadRequest, refused)
		return sessionPlace{}, false
	}
	return sessionPlace{folderRef: res.FolderRef, machine: machine}, true
}

// typedFolderShape is whether a typed folder has a usable shape: absolute, or
// ~ or ~/... for the home of the folder's machine. Control only checks the
// shape and passes ~ on as typed: the folder may be on another machine,
// whose runner expands it against its own home (folders.Expand) and says
// whether the folder exists.
func typedFolderShape(f string) bool {
	return len(f) <= MaxFolder && (filepath.IsAbs(f) || f == "~" || strings.HasPrefix(f, "~/"))
}
