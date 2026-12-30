package api

// Refusals in the record. A caller that asks for the same thing again and again,
// such as a script in a loop, would write one action.refused for each try. The
// first is recorded; the same one again within refusalEvery is counted, and the
// next one recorded says how many were left out (event.Event Repeats).

import (
	"crypto/sha256"
	"encoding/json"
	"sync"
	"time"
)

const (
	refusalEvery = time.Minute
	// maxRefusals bounds the refusals remembered. Past it the one recorded
	// longest ago is forgotten, with its count.
	maxRefusals = 1024
)

// refusalCounts are the refusals recorded last, each by its caller, action, object
// and line, as a hash, so a long name takes no more memory than a short one.
type refusalCounts struct {
	mu   sync.Mutex
	last map[[32]byte]refusalCount
}

type refusalCount struct {
	at   time.Time // when it was last recorded
	left int       // how many since were not
}

// note says whether the refusal parts name, made now, is recorded, and then how
// many like it were left out before it. write records it with that number; one
// that could not be written is counted, and the next is tried at once.
func (f *refusalCounts) note(now time.Time, write func(left int) error, parts ...string) {
	b, _ := json.Marshal(parts)
	k := sha256.Sum256(b)
	f.mu.Lock()
	was, seen := f.last[k]
	// A clock set back counts as time passed: nothing is held off for long.
	if d := now.Sub(was.at); seen && d >= 0 && d < refusalEvery {
		was.left++
		f.last[k] = was
		f.mu.Unlock()
		return
	}
	if f.last == nil {
		f.last = map[[32]byte]refusalCount{}
	}
	if !seen && len(f.last) >= maxRefusals {
		var oldest [32]byte
		first := true
		for id, r := range f.last {
			if first || r.at.Before(f.last[oldest].at) {
				oldest, first = id, false
			}
		}
		delete(f.last, oldest)
	}
	f.last[k] = refusalCount{at: now}
	f.mu.Unlock()
	if write(was.left) != nil {
		f.mu.Lock()
		f.last[k] = refusalCount{left: f.last[k].left + was.left + 1}
		f.mu.Unlock()
	}
}
