package queue

import (
	"encoding/json"

	"github.com/staysup/agentbus/workspace"
)

// Result is what a finished job's result holds: how its turn ended, and what
// it changed in its workspace. The runner writes it; the queue and the API
// read it back. It is the one declaration of that format.
type Result struct {
	// Session is the session the turn ran in. For a turn job it is the job's
	// own session; a review runs in a session of its own.
	Session   string `json:"session,omitempty"`
	State     string `json:"state,omitempty"`
	ExitCode  *int   `json:"exit_code,omitempty"`
	Stopped   bool   `json:"stopped,omitempty"`
	Unsettled bool   `json:"unsettled,omitempty"`
	Error     string `json:"error,omitempty"`
	// ErrorOf is who wrote Error, as the record's error_of. Absent, as from an
	// older runner: AgentBus.
	ErrorOf    json.RawMessage `json:"error_of,omitempty"`
	ModelCalls int             `json:"model_calls,omitempty"`
	CostUSD    *float64        `json:"cost_usd,omitempty" doc:"The turn's cost, as the turn in the record states it. Absent when it is unknown, never 0 for an unknown cost."`
	// Output, OutputBytes, TimedOut and DurationMS, for an exec job: the end
	// of what the command wrote to stdout and stderr together (at most
	// MaxCommandOutput bytes, the end kept), all the bytes it wrote, whether
	// it ran past its time and was stopped, and how long it ran. ExitCode is
	// its exit code, or 128 plus the signal that ended it; Stopped says a
	// person or an agent stopped it.
	Output      string `json:"output,omitempty"`
	OutputBytes int64  `json:"output_bytes,omitempty"`
	TimedOut    bool   `json:"timed_out,omitempty"`
	DurationMS  int64  `json:"duration_ms,omitempty"`
	// Refused: why the turn did not start, and the status that says what
	// kind (run.Refusal).
	Refused string `json:"refused,omitempty"`
	Status  int    `json:"status,omitempty"`
	// The turn's reply is not copied here: it lives once in the record (the
	// model.responded event). A review's verdict and an asked result's reply
	// are read from there by its turn (store.TurnText), and the single turn
	// GET /api/v0/turns/{id} serves the whole reply.
	//
	// Folder: the job's workspace.
	Folder string `json:"folder,omitempty"`
	// DeliveredTo, for a turn job that ended with ReasonDelivered: the turn
	// of its session that was given its message as a note (notes.go).
	DeliveredTo string `json:"delivered_to,omitempty"`
	// FolderRef, for a folder job: the reference the machine's runner
	// registered the typed folder under; FolderRefs, each typed folder's,
	// in order, for a job of several.
	FolderRef  string   `json:"folder_ref,omitempty"`
	FolderRefs []string `json:"folder_refs,omitempty"`
	// Workspace, for a folder job that made a workspace
	// (Spec.MakeWorkspace): the workspace control made once the folders were
	// registered. Written by control's finisher, never by a runner.
	Workspace string `json:"workspace,omitempty"`
	// Places, with Workspace, for a made workspace of several folders: each
	// folder's name and reference, as the record holds them, so a turn that
	// waited for the workspace (awaits.go) gets them. A workspace of one
	// folder is named by FolderRef. Written by control's finisher.
	Places []workspace.Place `json:"places,omitempty"`
	// Home, for a home job: the usual config files its machine's home
	// holds. Names, kinds and sizes only.
	Home []HomeFile `json:"home,omitempty"`
	// Listing, for a folder list job, and Made, for a folder make job (the
	// new folder's path): what the machine's runner answered. They name
	// paths, so control keeps them in memory only (Queue.FolderShown), never
	// in the job's stored result.
	Listing *FolderListing `json:"listing,omitempty"`
	Made    string         `json:"made,omitempty"`
	// Processes, for a processes job: the turn's processes its machine's
	// runner found. Their command lines may hold what a person typed, so
	// control keeps them in memory only (Queue.ProcessesShown), never in
	// the job's stored result.
	Processes *ProcessList `json:"processes,omitempty"`

	// Control's record holds every outcome once; the job only names it. An old
	// job names more of them (applied_event and the like), read as stored.
	//
	// Removed, for a remove job: what its machine removed. RemovedEvent is
	// its files.removed in the record, in place of Removed.
	Removed      *RemovedFiles `json:"removed,omitempty"`
	RemovedEvent string        `json:"removed_event,omitempty"`
	// OutcomeDue: the job ended with no finish (its runner was lost), so
	// no finisher wrote its outcome; control's sweep writes it to the
	// record and sets the pointer in its place (OutcomesDue, KeepOutcome).
	OutcomeDue bool `json:"outcome_due,omitempty"`
}

// MaxCommandOutput bounds the end of a command's output an exec job's result
// keeps, and so what its delivery and command.ended carry.
const MaxCommandOutput = 16 << 10

// ReadResult reads a job's result. An empty one is the zero Result.
func ReadResult(raw json.RawMessage) (Result, error) {
	var r Result
	if len(raw) == 0 {
		return r, nil
	}
	err := json.Unmarshal(raw, &r)
	return r, err
}

// HomeFile is one config path a home job found (KindHome): its name, what
// it is and its size, never its content.
type HomeFile struct {
	Path  string `json:"path" doc:"As home_files takes it, such as ~/.aws/config; a folder's ends in /."`
	Kind  string `json:"kind" doc:"file or folder."`
	Size  int64  `json:"size" doc:"Bytes: a file's size, or a folder's files' in all, the vendor sign-in files left out."`
	Files int    `json:"files,omitempty" doc:"For a folder: how many files it holds, at any depth."`
	Part  string `json:"part,omitempty" doc:"Set when only a part of the file is copied: mcpServers for ~/.claude.json."`
	Over  bool   `json:"over,omitempty" doc:"A folder with more files or bytes than home_files copies (10000 files, 64 MiB): listing it would refuse each turn."`
}
