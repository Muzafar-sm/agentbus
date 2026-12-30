//go:build integration

package runner

import (
	"encoding/json"
	"syscall"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// burnBytes is what the fake agent's burn touches.
const burnBytes = 64 << 20

// fakeBurn touches burnBytes of memory, one byte a 4 KiB page so each page
// is resident, then spends CPU over a small slice until its own user time,
// as the OS counts it, reaches 50 ms. It reads its own counter, never a
// clock. Both stay cheap under -race.
func fakeBurn() {
	b := make([]byte, burnBytes)
	for i := 0; i < len(b); i += 4096 {
		b[i] = 1
	}
	small := make([]int, 256)
	var ru syscall.Rusage
	x := 0
	for {
		for range 1000 {
			for i := range small {
				x += small[i] + i
			}
		}
		if syscall.Getrusage(syscall.RUSAGE_SELF, &ru) != nil || ru.Utime.Sec > 0 || ru.Utime.Usec >= 50_000 {
			break
		}
	}
	b[0] = byte(x)
}

// A turn records what its own processes used: its run.ended and the turn,
// as GET /api/v0/turns/{id} serves it (store.Turn), carry the agent's CPU
// time and peak memory, read by the runner from the agent's process state
// (run.ResourcesOf).
func TestTurnRecordsItsCPUAndPeakMemory(t *testing.T) {
	w := newWorld(t, 1)
	j := w.create(t, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "burn"})
	waitFor(t, "the turn to end", func() bool { return w.job(t, j.ID).Ended != nil })
	turn := w.job(t, j.ID).Turn
	recs, _, err := w.st.Page(0, store.Filter{Turn: turn}, 1000, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	var ended *event.Event
	for _, r := range recs {
		if r.Kind == event.RunEnded {
			var e event.Event
			if err := json.Unmarshal(r.Data, &e); err != nil {
				t.Fatal(err)
			}
			ended = &e
		}
	}
	if ended == nil {
		t.Fatalf("turn %s has no run.ended", turn)
	}
	check := func(where string, r *event.Resources) {
		t.Helper()
		if r == nil {
			t.Fatalf("%s: no resources", where)
		}
		// 50 ms burnt in user mode reads as at least 50 (the OS's count, in ms).
		if r.CPUUserMS < 50 {
			t.Errorf("%s: cpu_user_ms %d, want at least 50", where, r.CPUUserMS)
		}
		if r.PeakMemoryBytes == nil {
			t.Fatalf("%s: no peak_memory_bytes", where)
		}
		if *r.PeakMemoryBytes < burnBytes {
			t.Errorf("%s: peak_memory_bytes %v, want at least %d", where, r.PeakMemoryBytes, burnBytes)
		}
	}
	check("run.ended", ended.Resources)
	list, err := w.st.Turns(store.TurnQuery{Turn: turn, Limit: 1})
	if err != nil || len(list.Turns) != 1 {
		t.Fatalf("the turn: %v %+v", err, list)
	}
	check("the turn", list.Turns[0].Resources)
	if r, v := ended.Resources, list.Turns[0].Resources; r.CPUUserMS != v.CPUUserMS || r.CPUSystemMS != v.CPUSystemMS || *r.PeakMemoryBytes != *v.PeakMemoryBytes {
		t.Errorf("the turn's resources %+v differ from its run.ended's %+v", *v, *r)
	}
}
