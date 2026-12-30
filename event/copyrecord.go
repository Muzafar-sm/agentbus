package event

import (
	"time"
)

// What the record holds of the copies releases before 0.7.7 worked in: read as it
// was written. Nothing writes these any more.

// LeftFile is one path an update's write did not make as its merge has it:
// a folder was in the way, it is a nested repository, it changed after the
// update saved the copy, or what it held was replaced and kept. Hash is what
// the path held when the write left it, as a changeset names a file's
// content; empty when it held no file. The copy at that path is then not the
// merge's, so an apply would write the difference into the person's folder as
// the session's own work. It is unresolved while the copy still holds Hash
// there: a turn that changes the path resolves it.
type LeftFile struct {
	Path string `json:"path" doc:"The path, from the copy's top."`
	Hash string `json:"sha256,omitempty" doc:"What the path held when the update left it: the SHA-256 of a file's content, as a changeset names it. Absent when it held no file."`
	// Update is the update that left it, by its merged checkpoint:
	// an apply resolves the entry of the update it was planned against, never
	// a later update's entry for the same path and content.
	Update string `json:"update,omitempty" doc:"The update that left the path: its merged checkpoint. Absent on a record written before 0.6.10."`
}

// Against is what an apply was planned against: the update
// in force, the updates whose conflict markers were unresolved, and the
// paths updates left. The apply job and its workspace.applied carry it, and
// a successful apply resolves only these. An update recorded after the plan,
// by a turn that ran meanwhile, still stands after the apply, with its
// markers and its paths.
type Against struct {
	Update  string     `json:"update,omitempty" doc:"The update in force when the apply was planned (its merged checkpoint), absent when none was."`
	Markers []string   `json:"markers,omitempty" doc:"The updates whose conflict markers were unresolved when the apply was planned."`
	Left    []LeftFile `json:"left,omitempty" doc:"The paths updates left as they were when the apply was planned, each with what it held then and the update that left it."`
}

// AppliableTurn is one appliable turn: its changeset and its end checkpoint.
type AppliableTurn struct {
	Turn       string `json:"turn" doc:"The turn."`
	Changeset  string `json:"changeset" doc:"The copy at the turn's end, from its base: what an apply up to the turn writes, unless the turn heads an update in force, whose merge it writes then."`
	Checkpoint string `json:"checkpoint,omitempty" doc:"The copy's checkpoint at the turn's end."`
}

// UpdateInForce is a clean update: until the next apply the folder holds From, and an
// apply up to HeadTurn writes To. TheirsCheckpoint and MergedCheckpoint are the
// copy's checkpoints of From and To.
type UpdateInForce struct {
	From             string `json:"from" doc:"The folder as the update read it: the next apply's baseline."`
	To               string `json:"to" doc:"The merge: what an apply up to head_turn writes."`
	HeadTurn         string `json:"head_turn,omitempty" doc:"The latest unapplied turn when the update ran."`
	TheirsCheckpoint string `json:"theirs_checkpoint,omitempty" doc:"The copy's checkpoint of from."`
	MergedCheckpoint string `json:"merged_checkpoint,omitempty" doc:"The copy's checkpoint of to."`
}

// AppliedSnapshot is what a copy workspace's outcomes added up to when control
// took it (workspace.snapshot): 0.6.6 wrote one, once, for a workspace whose
// record was older.
type AppliedSnapshot struct {
	Turns       []AppliableTurn `json:"turns" doc:"The appliable turns, in the order they ended."`
	Unrecorded  []string        `json:"unrecorded,omitzero" doc:"Turns whose work still needs the copy. Empty when no such work remains. Absent on a legacy snapshot."`
	Mark        int             `json:"mark" doc:"The index in turns of the furthest turn a successful apply went up to; -1 when none was."`
	AppliedTurn string          `json:"applied_turn,omitempty" doc:"The turn the latest successful apply went up to."`
	AppliedTo   string          `json:"applied_to,omitempty" doc:"The changeset the latest successful apply wrote: what the folder holds."`
	Applied     bool            `json:"applied" doc:"An apply succeeded."`
	Update      *UpdateInForce  `json:"update,omitempty" doc:"The clean update setting the folder's baseline, when no successful apply or discard came after it."`
	Markers     bool            `json:"markers,omitempty" doc:"A merge left conflict markers in the copy since the latest successful apply or discard."`
	MarkedBy    []string        `json:"marked_by,omitempty" doc:"The updates (their merged checkpoints) whose conflict markers no apply resolved yet. Absent on a snapshot written before 0.6.10."`
	Left        []LeftFile      `json:"left,omitempty" doc:"The paths an update left as they were since the latest successful apply or discard: an apply refuses one that still holds what it held then."`
	DiscardedAt *time.Time      `json:"discarded_at,omitempty" doc:"When the latest apply-or-discard was a discard."`
	ClosedAt    *time.Time      `json:"closed_at,omitempty" doc:"When the copy was closed, until a later turn starts."`
	Changed     []string        `json:"changed" doc:"Every turn that recorded a changeset, dropped or folded ones too."`
	// TurnCheckpoints and MergeCheckpoints map a changeset to the copy
	// checkpoint holding it, from turns and from updates.
	TurnCheckpoints  map[string]string `json:"turn_checkpoints" doc:"Each turn's changeset and the checkpoint the turn ended with."`
	MergeCheckpoints map[string]string `json:"merge_checkpoints" doc:"Each update's from and to changesets and the copy's checkpoints of them."`
}
