package queue

import "time"

// The storage section of a runner's report (DESIGN_packages 16.12 part 5):
// what the runner's own folder holds, by kind, and the free space on its
// disk. The runner walks its folder and reports; control only reads it. No
// path is in it.
//
// The runner manages its own disk (0.7.1 item 14, his decisions 2026-12-21):
// it works out two marks from the disk's size, clears what rebuilds itself
// when free space is under the tight one, and asks for no new turns under
// the full one. It says so in state, taking and why. Control reads taking
// and hands such a runner no turn (TakesTurns); it decides nothing of it.

// Storage kinds, as a runner reports them.
const (
	StorageStore        = "store"
	StorageCaches       = "caches"
	StorageTemps        = "temps"
	StorageAgentHomes   = "agent_homes"
	StorageSessionHomes = "session_homes"
	StorageScratch      = "scratch"
	StorageLogs         = "logs"
	StorageUnrecorded   = "unrecorded"
)

// StorageKinds are the kinds a report lists, in the order it lists them.
var StorageKinds = []string{StorageStore, StorageCaches, StorageTemps,
	StorageAgentHomes, StorageSessionHomes, StorageScratch, StorageLogs, StorageUnrecorded}

// StorageReport is what a runner's folder holds, as its last walk found.
type StorageReport struct {
	MeasuredAt time.Time     `json:"measured_at" doc:"When the runner's walk that found these figures ended, by the runner's clock. The runner walks its folder at start, after each job, and once a probe interval; a walk measures again only what a job touched since, and the rest once every 30 minutes."`
	DiskFree   int64         `json:"disk_free" doc:"Bytes free on the disk that holds the runner's folder, as the runner's user may use them. The true figure."`
	DiskTotal  int64         `json:"disk_total" doc:"Bytes the disk that holds the runner's folder has in all."`
	Low        bool          `json:"low" doc:"True when state is tight or full."`
	TightMark  int64         `json:"tight_mark,omitempty" doc:"Free bytes under which the disk is tight: 15% of disk_total or 20 GB, whichever is less. Under it the runner clears what rebuilds itself."`
	FullMark   int64         `json:"full_mark,omitempty" doc:"Free bytes under which the disk is full: 5% of disk_total or 5 GB, whichever is less. Under it the runner asks for no new turns."`
	State      string        `json:"state,omitempty" doc:"ok, tight or full, from disk_free against the marks. tight: the runner clears, in this order, the caches of agents with no running turn (least recently used first), its store's free pages while no job runs, and its rotated service logs, oldest first and never one it writes now (never a session's run log, which goes only by its age), until free space is back above tight_mark plus 5% of the disk. It never removes an agent's home, or anything outside the runner's folder. full: as tight, and the runner asks for no new turns. Whatever the state, the runner also clears an agent's cache with no turn of the agent for 24 hours, and a session's run log unwritten for 30 days. It never removes a session's home: a home can hold a conversation the record cannot rebuild, so a home goes only when a person removes it. Each removal is made while no job uses what goes, after the facts it rests on are read again, never while a job of it runs. Empty when the disk could not be read."`
	Taking     *bool         `json:"taking,omitempty" doc:"Whether the runner asks for new turns. False under the full mark: control hands it no turn, and turns already running carry on. Commands are still taken, as they need little, and a held turn holds no place in its workspace's order, so those made after it run first. Absent from a runner before protocol 17, which takes turns."`
	Why        string        `json:"why,omitempty" doc:"In words, what state and taking come from: the free space and the mark it is under, and what the runner does about it."`
	FreedBytes int64         `json:"freed_bytes,omitempty" doc:"Bytes the runner cleared to make room since it started, all kinds together; each kind's row says its part."`
	Outside    int64         `json:"outside_bytes,omitempty" doc:"Bytes used on the disk by what is not the runner's folder: the person's own caches, vendor transcripts, other programs, and control's record when it shares the disk. The runner never touches them; this says how much of the disk they take. On macOS it also holds the blocks files of the folder share with each other, which no kind counts (Kinds bytes)."`
	Bytes      int64         `json:"bytes" doc:"Bytes the runner's folder takes on disk, whole: every kind, and the rest of its state folder (its identity, outbox, wall files and home records)."`
	Kinds      []StorageKind `json:"kinds" doc:"What the folder holds, one row per kind, always in this order: store, caches, temps, agent_homes, session_homes, scratch, logs, unrecorded."`
}

// StorageKind is one kind of what a runner's folder holds.
type StorageKind struct {
	Kind  string `json:"kind" doc:"store: the runner's own record (events.db). caches: the agents' build and package caches, one folder for each agent, which all its turns in the box use. temps: the private temp folders of turns. agent_homes: the homes of agents whose home is their own; the runner never removes one. session_homes: the sessions' homes; the runner never removes one, since a home can hold a conversation the record cannot rebuild. scratch: the folders of sessions with no working folder; one goes when the last open session that works in it is archived. logs: its logs. unrecorded: what is in its work folder that it has no record of, such as a folder made by hand there; the runner never uses it and never removes it."`
	Bytes int64  `json:"bytes" doc:"Bytes the kind takes on disk. On macOS a file counts its own bytes, those no other file shares; a file whose own bytes cannot be read counts by its blocks, and the runner logs that once. On Linux a file counts by its blocks allocated. A file linked twice is counted twice."`
	Count *int   `json:"count,omitempty" doc:"How many there are: agent homes, session homes, scratch folders, and unrecorded top-level names. Absent for the other kinds."`
	Freed int64  `json:"freed_bytes,omitempty" doc:"Bytes of this kind the runner cleared since it started, to make room or as their time came: temps, caches, store and logs only."`
}

// Disk states, as a runner reports them (StorageReport.State).
const (
	DiskOK    = "ok"
	DiskTight = "tight"
	DiskFull  = "full"
)

// TakesTurns says the runner that reported s asks for new turns: every
// runner does but one whose report says taking is false (the full mark).
// Control reads it at every take (laneFilter) and decides nothing of it.
func (s *StorageReport) TakesTurns() bool {
	return s == nil || s.Taking == nil || *s.Taking
}

// Bounds of a storage report.
const (
	maxStorageKinds = 16
	maxStorageWhy   = 512
)

func (s *StorageReport) check() string {
	if s == nil {
		return ""
	}
	if len(s.Kinds) > maxStorageKinds {
		return "capabilities.storage lists too much"
	}
	if s.DiskFree < 0 || s.DiskTotal < 0 || s.Bytes < 0 || s.TightMark < 0 || s.FullMark < 0 || s.FreedBytes < 0 || s.Outside < 0 {
		return "capabilities.storage counts no negative bytes"
	}
	switch s.State {
	case "", DiskOK, DiskTight, DiskFull:
	default:
		return "capabilities.storage state is ok, tight or full"
	}
	if len(s.Why) > maxStorageWhy {
		return "capabilities.storage why is at most 512 bytes"
	}
	for _, k := range s.Kinds {
		if len(k.Kind) > 32 || k.Bytes < 0 || k.Freed < 0 || (k.Count != nil && *k.Count < 0) {
			return "each capabilities.storage kind has a name of at most 32 bytes and no negative bytes or count"
		}
	}
	return ""
}

// Kind is the row of kind k, and whether the report has one.
func (s *StorageReport) Kind(k string) (StorageKind, bool) {
	if s == nil {
		return StorageKind{}, false
	}
	for _, r := range s.Kinds {
		if r.Kind == k {
			return r, true
		}
	}
	return StorageKind{}, false
}
