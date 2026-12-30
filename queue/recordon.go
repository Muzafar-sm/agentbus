package queue

import "time"

// Action is what an on does when it fires. The zero Action delivers the subject
// turn's reply (a turn.completed on).
//
// Automation is the id of the automation it starts a run of, Name that one's
// name, and Key the key the run asks with (starts.go).
type Action struct {
	Automation string `json:"automation,omitempty"`
	Name       string `json:"name,omitempty"`
	Key        string `json:"key,omitempty"`
}

// RecordEvent is one record event an on over the record reads: its id, its seq
// in the record, when it was recorded, and the workspace and turn it names.
type RecordEvent struct {
	ID        string
	Seq       int64
	Time      time.Time
	Workspace string
	Turn      string
	Session   string
}

// RecordReader reads the record's events of kind with seq after after, oldest
// first, at most limit.
type RecordReader func(kind string, after int64, limit int) ([]RecordEvent, error)

// recordPage is how many record events are read per tick (FireWatchOns).
const recordPage = 200
