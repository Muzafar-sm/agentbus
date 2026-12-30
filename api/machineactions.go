package api

// Machine actions: one route asks a machine's runner to act, and the kind of
// action is data (DESIGN_packages.md 15.4). POST /api/v0/machine-actions
// queues the job of a kind on one machine and answers 202 at once with its
// id; GET /api/v0/machine-actions/{id} reads its answer. Every kind is a row
// of machineKinds: its name, its input and result types, the grant it needs,
// and whether its result is recorded. A new action is a new row, never a new
// route, and the route's code holds no rule for one kind.
//
// Control never touches a folder: each kind is a job its machine's runner
// does (queue.KindFolder for the three folder kinds), answered through the
// job's result.

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
)

// MachineActionRequest is the body of POST /api/v0/machine-actions.
type MachineActionRequest struct {
	Kind           string          `json:"kind" doc:"What the machine is asked to do: one of the kinds, each with its own input and result."`
	Machine        string          `json:"machine,omitempty" doc:"The machine that acts (con_ and 16 hex digits), from GET /api/v0/runners. Absent: the only machine online; with several online, 400 names each (name and id)."`
	Input          json.RawMessage `json:"input,omitempty" doc:"The kind's input, one JSON object of the kind's own fields. Absent reads as {}."`
	IdempotencyKey string          `json:"idempotency_key,omitempty" doc:"Optional, for a kind that takes one: 1 to 128 characters of A-Z, a-z, 0-9 and . _ : -. A retry with the same key answers the same action and queues nothing new. A kind that takes none refuses it (400)."`
}

// MachineAction is one machine action, as POST /api/v0/machine-actions
// answers it and GET /api/v0/machine-actions/{id} reads it.
type MachineAction struct {
	ID      string          `json:"id" doc:"The action's id (job_ and 16 hex digits). Read it at GET /api/v0/machine-actions/{id}."`
	Kind    string          `json:"kind" doc:"Its kind, as it was asked."`
	Machine string          `json:"machine" doc:"The machine whose runner acts (con_ and 16 hex digits)."`
	State   string          `json:"state" doc:"queued: the machine's runner has not answered yet. done: it did what was asked, and result says what came of it. refused: it did not, and refused says why. The same three for every kind."`
	Result  json.RawMessage `json:"result,omitempty" doc:"With state done: what the kind answers, of the kind's result type. A folder.check made by POST /api/v0/workspaces carries result.workspace from the start. Absent otherwise."`
	Refused string          `json:"refused,omitempty" doc:"With state refused: why, in one sentence that names no path."`
}

// Machine action states (MachineAction.State).
const (
	ActionQueued  = "queued"
	ActionDone    = "done"
	ActionRefused = "refused"
)

// machineKind is one kind of machine action: a row of the table.
type machineKind struct {
	name string
	doc  string
	// input and result are zero values of the kind's input and result
	// types, for the description (spec.go).
	input, result any
	// action is the kind's own action, decided by policy.Decide here, in the
	// handler: the route is a transport at read.
	action string
	// level is the kind's own level (policy.Level), shown in the route's
	// description: the level the vocabulary files action under. Every kind
	// of a folder is write, folder.list too: the narrower of what it needed
	// before 0.7.3 and the design's read is kept (DESIGN_policy.md
	// section 4 names it read).
	level policy.Level
	// keyed says the kind takes an idempotency_key.
	keyed bool
	// stored says its result is recorded on control. False: it is held in
	// memory only, for queue.FolderKeep, since it names paths.
	stored bool
	// parse makes the kind's job from its input, or says why the input is
	// refused. The machine and key are filled in by the route.
	parse func(input []byte) (queue.FolderRequest, string)
	// is says job j is an action of this kind.
	is func(j queue.Job) bool
	// read is what finished job j answers: its result, or why it is refused.
	read func(a *API, j queue.Job) (any, string)
}

// machineKinds is every kind of machine action. A new action is a new row.
var machineKinds = []machineKind{
	{name: "folder.check", input: FolderCheckInput{}, result: FolderCheckResult{}, action: "checkFolder", level: policy.Write, keyed: true, stored: true,
		doc: "Check a typed folder on its machine and register it: that machine's runner expands ~, checks the folder exists and can be read, registers it and reports it. " +
			"Its result is the folder's reference, and the folder is then listed in GET /api/v0/folders. Control never reads the folder and never stores its path. " +
			"POST /api/v0/workspaces and POST /api/v0/sessions answer a typed folder's check as this kind too.",
		parse: func(in []byte) (queue.FolderRequest, string) {
			var v FolderCheckInput
			if !strictObject(in, &v) || v.Folder == "" {
				return queue.FolderRequest{}, "input must be one JSON object with folder"
			}
			if !typedFolderShape(v.Folder) {
				return queue.FolderRequest{}, badFolder
			}
			return queue.FolderRequest{Paths: []string{v.Folder}}, ""
		},
		is:   func(j queue.Job) bool { return j.Kind == queue.KindFolder && j.Spec.FolderOp == "" },
		read: func(_ *API, j queue.Job) (any, string) { return folderCheckOutcome(j) }},
	{name: "folder.list", input: FolderListInput{}, result: FolderListResult{}, action: "listFolder", level: policy.Write,
		doc: "List the folders inside one folder of a machine, to pick a session's folder: that machine's runner lists the folder at path, or its own user's home when path is empty. " +
			"To go down, list path joined with one of folders; to go up, list parent. Folders only, hidden ones included, names only: no file is listed or read, and the listing stays on that machine. " +
			"Refused with the plain reason when the folder is not there, is a file, or cannot be read.",
		parse: func(in []byte) (queue.FolderRequest, string) {
			var v FolderListInput
			if !strictObject(in, &v) {
				return queue.FolderRequest{}, "input must be one JSON object with optionally path"
			}
			if v.Path != "" && !typedFolderShape(v.Path) {
				return queue.FolderRequest{}, badListPath
			}
			path := v.Path
			if path == "" {
				path = "~" // the runner's home, expanded on its machine
			}
			return queue.FolderRequest{Op: queue.FolderList, Paths: []string{path}}, ""
		},
		is:   func(j queue.Job) bool { return j.Kind == queue.KindFolder && j.Spec.FolderOp == queue.FolderList },
		read: (*API).folderListOutcome},
	{name: "folder.make", input: FolderMakeInput{}, result: FolderMakeResult{}, action: "makeFolder", level: policy.Write, keyed: true,
		doc: "Make a new folder, name, inside the folder at path on a machine: that machine's runner makes it with mode 0755 (under its umask). " +
			"The folder at path must be there; it is never made. A name that is empty, . or .., holds /, or is longer than 255 bytes is refused with 400 before anything is queued. A file or folder already of that name is refused, never reused. " +
			"It makes a folder and nothing more: it registers nothing and starts no session. To start a session in it, type path as folder in POST /api/v0/sessions or POST /api/v0/workspaces. " +
			"A make read once its answer is no longer held may have made its folder: list the folder to see.",
		parse: func(in []byte) (queue.FolderRequest, string) {
			var v FolderMakeInput
			if !strictObject(in, &v) || v.Path == "" {
				return queue.FolderRequest{}, "input must be one JSON object with path and name"
			}
			if !typedFolderShape(v.Path) {
				return queue.FolderRequest{}, badFolder
			}
			if !newFolderName(v.Name) {
				return queue.FolderRequest{}, badMakeName
			}
			return queue.FolderRequest{Op: queue.FolderMake, Paths: []string{v.Path, v.Name}}, ""
		},
		is:   func(j queue.Job) bool { return j.Kind == queue.KindFolder && j.Spec.FolderOp == queue.FolderMake },
		read: (*API).folderMakeOutcome},
}

// machineKindNamed is the kind of that name.
func machineKindNamed(name string) (machineKind, bool) {
	for _, k := range machineKinds {
		if k.name == name {
			return k, true
		}
	}
	return machineKind{}, false
}

// machineKindOf is the kind job j is an action of.
func machineKindOf(j queue.Job) (machineKind, bool) {
	for _, k := range machineKinds {
		if k.is(j) {
			return k, true
		}
	}
	return machineKind{}, false
}

// machineKindList names every kind, for refusals and docs.
func machineKindList() string {
	names := make([]string, len(machineKinds))
	for i, k := range machineKinds {
		names[i] = k.name
	}
	return strings.Join(names, ", ")
}

// machineActionsDoc is POST /api/v0/machine-actions's description, with
// each kind's from the table.
func machineActionsDoc() string {
	var b strings.Builder
	b.WriteString("Ask a machine's runner to act, and answer 202 at once with the action: its id, kind, machine and state queued. " +
		"GET /api/v0/machine-actions/{id} reads its answer: done with the kind's result, or refused with why. Nothing waits for the runner. " +
		"The machine is the one named, or else the only machine online: 503 when it, or every machine, is offline, and 400 naming each when several are online and none is named. " +
		"An action its runner does not take within 15 seconds is refused. " +
		"A turn token may ask only when its own workspace works in that machine's folders as they are (a Direct agent's), as for a typed folder; any other turn token gets 403.\n\n" +
		"The route is at level read, and each kind is decided by its own level, named with it. " +
		"The kinds, each with its input (input) and its result (result):")
	for _, k := range machineKinds {
		b.WriteString("\n\n- " + k.name + ": " + k.doc)
		if !k.stored {
			b.WriteString(" Its result is held in memory only, for 10 minutes, and never stored: read after that, or after control restarts, the action reads refused.")
		}
		if k.keyed {
			b.WriteString(" Takes idempotency_key.")
		}
		b.WriteString(" Level: " + k.level.String() + ".")
	}
	return b.String()
}

// Fixed wording of the machine actions route.
const (
	badAction     = "the body must be one JSON object with kind, and optionally machine, input and idempotency_key"
	badActionKind = "kind must be one of the machine action kinds: "
	actionNoKey   = "this kind takes no idempotency_key"
	noAction      = "no such machine action"
)

// strictObject decodes in, one JSON object with no field v does not know,
// into v. Empty in reads as {}.
func strictObject(in []byte, v any) bool {
	t := bytes.TrimSpace(in)
	if len(t) == 0 {
		return true
	}
	if t[0] != '{' {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(t))
	dec.DisallowUnknownFields()
	return dec.Decode(v) == nil && !dec.More()
}

// startMachineAction serves POST /api/v0/machine-actions: the kind's job,
// queued on its machine and answered 202 at once.
func (a *API) startMachineAction(w http.ResponseWriter, r *http.Request) {
	var body MachineActionRequest
	if !decodeObject(r, &body) || body.Kind == "" {
		writeError(w, http.StatusBadRequest, badAction)
		return
	}
	k, ok := machineKindNamed(body.Kind)
	if !ok {
		writeError(w, http.StatusBadRequest, badActionKind+machineKindList())
		return
	}
	c := callerOf(r)
	if !c.decide(a, w, k.action, "") {
		return
	}
	if body.IdempotencyKey != "" && !k.keyed {
		writeError(w, http.StatusBadRequest, actionNoKey)
		return
	}
	if msg := checkIdempotencyKey(body.IdempotencyKey); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	req, msg := k.parse(body.Input)
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	if a.cfg.Queue == nil {
		writeError(w, http.StatusNotFound, noTurns)
		return
	}
	machine, status, msg := a.typedMachine(body.Machine)
	if msg != "" {
		a.typedRefused(w, status, msg)
		return
	}
	// A runner acts on its machine with no box, so a turn asks for it only when it
	// works in the folder as it is: a walled agent never probes the disk.
	if reach, err := c.limits.machines(a); err != nil {
		a.internal(w)
		return
	} else if !reach.home(machine) {
		writeError(w, http.StatusForbidden, agentPathRefused)
		return
	}
	req.Machine, req.Key = machine, body.IdempotencyKey
	job, ok := a.checkFolders(w, r, req)
	if !ok {
		return
	}
	act, _ := a.machineActionOf(job)
	writeJSON(w, http.StatusAccepted, act)
}

// machineAction serves GET /api/v0/machine-actions/{id}.
func (a *API) machineAction(w http.ResponseWriter, r *http.Request, id string) {
	if !noBody(w, r) {
		return
	}
	if a.cfg.Queue == nil || !strings.HasPrefix(id, "job_") {
		writeError(w, http.StatusNotFound, noAction)
		return
	}
	j, err := a.cfg.Queue.Get(queue.DefaultTeam, id)
	switch {
	case errors.Is(err, queue.ErrNotFound):
		writeError(w, http.StatusNotFound, noAction)
		return
	case err != nil:
		a.internal(w)
		return
	}
	act, ok := a.machineActionOf(j)
	if !ok {
		writeError(w, http.StatusNotFound, noAction)
		return
	}
	if reach, err := callerOf(r).limits.machines(a); err != nil {
		a.internal(w)
		return
	} else if !reach.home(j.Spec.Machine) {
		writeError(w, http.StatusNotFound, noAction)
		return
	}
	writeJSON(w, http.StatusOK, act)
}

// machineActionOf is job j as a machine action, and false when j is no
// machine action's job.
func (a *API) machineActionOf(j queue.Job) (MachineAction, bool) {
	k, ok := machineKindOf(j)
	if !ok {
		return MachineAction{}, false
	}
	act := MachineAction{ID: j.ID, Kind: k.name, Machine: j.Spec.Machine, State: ActionQueued}
	if j.Ended == nil {
		// A check that makes a workspace names it from the start.
		if len(j.Spec.MakeWorkspace) > 0 {
			act.Result, _ = json.Marshal(FolderCheckResult{Workspace: queue.WorkspaceOfJob(j.ID)})
		}
		return act, true
	}
	res, refused := k.read(a, j)
	if refused != "" {
		act.State, act.Refused = ActionRefused, refused
		return act, true
	}
	b, err := json.Marshal(res)
	if err != nil {
		act.State, act.Refused = ActionRefused, checkFailed
		return act, true
	}
	act.State, act.Result = ActionDone, b
	return act, true
}

// jobRefused is why ended job j did not finish, or "" when it finished:
// the runner's own reason, or the fixed wording of a job nobody took or
// that failed.
func jobRefused(j queue.Job) string {
	res, _ := queue.ReadResult(j.Result)
	switch {
	case res.Refused != "":
		return res.Refused
	case j.State == queue.Cancelled:
		return checkSlow
	case j.State != queue.Finished:
		return checkFailed
	}
	return ""
}
