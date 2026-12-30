package jobs

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

const (
	machineCode = "BCDFGHJK"
	machineHash = "hash-of-the-token"
)

// machineEvents are the record's runner.asked, runner.declined,
// runner.enrolled, runner.gone and runner.back, each as one line. None names
// a session, a code, a token's hash or the machine a request claims; a
// runner's gone and back take turns, a gone first.
func machineEvents(t *testing.T, st *store.Store) []string {
	t.Helper()
	recs, err := st.After(0, store.Filter{}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	last := map[string]event.Kind{}
	for _, r := range recs {
		var e event.Event
		if err := json.Unmarshal(r.Data, &e); err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{machineCode, machineHash, "con_00000000000000cc"} {
			if strings.Contains(string(r.Data), s) {
				t.Errorf("%s carries %q: %s", e.Kind, s, r.Data)
			}
		}
		switch e.Kind {
		case event.RunnerAsked, event.RunnerDeclined:
			if e.Join == nil || e.Session != "" || (e.Kind == event.RunnerAsked) != (e.Join.Expires != nil) {
				t.Errorf("%s: %s", e.Kind, r.Data)
				continue
			}
			out = append(out, strings.TrimSpace(string(e.Kind)+" "+e.Join.Name+" "+e.Join.Reason))
		case event.RunnerGone, event.RunnerBack:
			if e.Runner == "" || e.Session != "" {
				t.Errorf("%s: %s", e.Kind, r.Data)
			}
			if was := last[e.Runner]; was == e.Kind || (was == "" && e.Kind == event.RunnerBack) {
				t.Errorf("%s of %s after %q", e.Kind, e.Runner, was)
			}
			last[e.Runner] = e.Kind
			out = append(out, string(e.Kind)+" "+e.Runner)
		case event.RunnerEnrolled:
			out = append(out, string(e.Kind)+" "+e.Runner)
		}
	}
	return out
}

// A request to join is told once as it is made, and once as it ends: refused,
// withdrawn or expired, or, approved, its runner.enrolled, after its
// runner.asked. A runner is gone once per absence and back once per return,
// after it, however often it asks, when a pass runs between them; with none
// between, the latest absence and return are told, a gone and a back still
// taking turns. One that never named its machine is neither. A stop of
// control between a change and its event loses none, and a control just
// started finds nobody gone.
func TestMachineFactsAreRecordedOnce(t *testing.T) {
	var mu sync.Mutex
	at := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return at }
	move := func(d time.Duration) { mu.Lock(); at = at.Add(d); mu.Unlock() }
	path := filepath.Join(t.TempDir(), "jobs.db")
	open := func() *queue.Queue {
		q, err := openQueue(path, now, "own_0123456789abcdef")
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	q := open()
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close(); st.Close() })
	var want []string
	record := func(step string, more ...string) {
		t.Helper()
		if _, err := RecordDue(q, st, nil); err != nil {
			t.Fatal(err)
		}
		// Facts of one statement, such as two runners found gone at once,
		// are in the order of their rows: compared as a set.
		got := machineEvents(t, st)
		if len(got) != len(want)+len(more) || !slices.Equal(got[:len(want)], want) {
			t.Fatalf("%s: the record holds\n%s\nwant\n%s\nthen %q", step, strings.Join(got, "\n"), strings.Join(want, "\n"), more)
		}
		added := slices.Clone(got[len(want):])
		slices.Sort(added)
		more = slices.Clone(more)
		slices.Sort(more)
		if !slices.Equal(added, more) {
			t.Fatalf("%s: added %q, want %q", step, added, more)
		}
		want = got
	}
	ask := func(name, hash string, caps *queue.Capabilities) queue.Login {
		t.Helper()
		l, err := q.StartLogin(queue.DefaultTeam, name, nil, hash, machineCode, caps)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}

	refused := ask("refused", machineHash, &queue.Capabilities{Machine: "con_00000000000000cc"})
	ask("withdrawn", "hash-w", nil)
	ask("expires", "hash-e", nil)
	approved := ask("approved", "hash-a", &queue.Capabilities{Machine: "con_00000000000000aa"})
	if err := q.RefuseLogin(queue.DefaultTeam, refused.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.WithdrawLogin("hash-w"); err != nil {
		t.Fatal(err)
	}
	if err := q.WithdrawLogin("hash-w"); !errors.Is(err, queue.ErrBadState) {
		t.Fatalf("withdraw again: %v", err)
	}
	if _, err := q.ApproveLogin(queue.DefaultTeam, approved.ID, machineCode); err != nil {
		t.Fatal(err)
	}
	// Control stops before it writes any of it, and starts again.
	q.Close()
	q = open()
	record("the requests to join", "runner.asked refused", "runner.asked withdrawn", "runner.asked expires", "runner.asked approved",
		"runner.declined refused refused", "runner.declined withdrawn withdrawn", "runner.enrolled con_00000000000000aa")
	if i, j := slices.Index(want, "runner.asked approved"), slices.Index(want, "runner.enrolled con_00000000000000aa"); i > j {
		t.Fatalf("enrolled before asked: %q", want)
	}
	record("again")

	one, err := q.RegisterRunner(queue.DefaultTeam, "one", nil, "hash-1", &queue.Capabilities{Machine: "con_0000000000000001"})
	if err != nil {
		t.Fatal(err)
	}
	two, err := q.RegisterRunner(queue.DefaultTeam, "two", nil, "hash-2", &queue.Capabilities{Machine: "con_0000000000000002"})
	if err != nil {
		t.Fatal(err)
	}
	unnamed, err := q.RegisterRunner(queue.DefaultTeam, "unnamed", nil, "hash-3", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Control just started: nobody quiet for a minute is gone yet.
	move(50 * time.Second)
	if gone, err := q.MarkGone(); err != nil || len(gone) != 0 {
		t.Fatalf("gone at start: %v %v", gone, err)
	}
	move(70 * time.Second)
	if err := q.RunnerSeen(two.ID); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := q.MarkGone(); err != nil {
			t.Fatal(err)
		}
	}
	record("one quiet", "runner.gone con_0000000000000001", "runner.gone con_00000000000000aa")
	for range 3 {
		for _, id := range []string{one.ID, two.ID, unnamed.ID} {
			if err := q.RunnerSeen(id); err != nil {
				t.Fatal(err)
			}
		}
	}
	record("one asks again", "runner.back con_0000000000000001")

	// The request past its time expires; nobody asks any more of it.
	move(15 * time.Minute)
	if n, err := q.ExpireLogins(); err != nil || n != 1 {
		t.Fatalf("expire: %d %v", n, err)
	}
	if n, err := q.ExpireLogins(); err != nil || n != 0 {
		t.Fatalf("expire again: %d %v", n, err)
	}
	record("the request expired", "runner.declined expires expired")

	seen := func(ids ...string) {
		t.Helper()
		for _, id := range ids {
			if err := q.RunnerSeen(id); err != nil {
				t.Fatal(err)
			}
		}
	}
	gone := func() {
		t.Helper()
		move(2 * time.Minute)
		if _, err := q.MarkGone(); err != nil {
			t.Fatal(err)
		}
	}
	const m1, m2 = "con_0000000000000001", "con_0000000000000002"
	all := []string{"runner.gone " + m1, "runner.gone " + m2, "runner.back " + m1, "runner.back " + m2}

	// Both flap, with a pass after each round, and control stops between a
	// change and its event: each absence and each return is told.
	for range 2 {
		gone()
		q.Close()
		q = open()
		seen(one.ID, two.ID, one.ID)
		record("a round with a pass", all...)
	}
	// Two rounds with no pass between: the latest absence and return.
	for range 2 {
		gone()
		seen(one.ID, two.ID, one.ID)
	}
	record("two rounds, no pass between", all...)
	// The absence told, its return not, and another round: that return,
	// never a second gone in a row.
	gone()
	record("gone", all[:2]...)
	seen(one.ID, two.ID)
	gone()
	seen(one.ID, two.ID)
	record("the return of a round untold", all[2:]...)
	// An absence and its return untold, and gone again: the latest absence,
	// never a back before its gone.
	gone()
	seen(one.ID, two.ID)
	gone()
	record("gone again before a pass", all[:2]...)
	seen(one.ID, two.ID)
	record("back", all[2:]...)
}
