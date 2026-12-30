package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/queue/queuetest"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/testwait"
)

// recordWith makes a record at path holding turns of session s, each with
// its events, a call and a reply.
func recordWith(t *testing.T, path string, turns ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Unix(1_765_000_000, 0).UTC()
	for _, turn := range turns {
		x := "x-" + turn
		for _, e := range []event.Event{
			{ID: "s-" + turn, Kind: event.TurnStarted, Session: "s", Turn: turn, Time: now},
			{ID: "q-" + turn, Kind: event.ModelRequested, Session: "s", Turn: turn, Exchange: x, Time: now},
			{ID: "e-" + turn, Kind: event.RunEnded, Session: "s", Turn: turn, Time: now},
		} {
			if _, _, err := st.Append(e); err != nil {
				t.Fatal(err)
			}
		}
		if err := st.KeepCall(body.Call{Exchange: x, Session: "s", Vendor: "anthropic", Time: now, Size: 10,
			Request: body.Request{Top: json.RawMessage(`{"model":"m","system":"` + strings.Repeat("s", 400) + `"}`), Pieces: []body.Piece{
				{Kind: body.Message, Label: "user", JSON: json.RawMessage(`{"role":"user","content":"` + turn + `"}`)}}}}); err != nil {
			t.Fatal(err)
		}
		if err := st.KeepReply(body.Reply{Exchange: x, Status: 200, Stop: "end_turn", Time: now, Message: json.RawMessage(`{"r":"` + turn + `"}`)}); err != nil {
			t.Fatal(err)
		}
	}
}

func sumOf(t *testing.T, path string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

// record runs the command once; a held lock is refused at its first try.
// runnerStateIn is the runner's state folder a test of home keeps beside
// control's files: the runner's own folder, never control's.
func runnerStateIn(home string) string { return filepath.Join(home, "agentbus-runner", runnerStateDir) }

func record(home string, args ...string) (int, string, string) {
	return recordWaiting(home, func() bool { return false }, args...)
}

func recordWaiting(home string, wait lockWait, args ...string) (int, string, string) {
	return recordIn(home, recordEnv{wait: wait}, args...)
}

// recordIn runs the command with env; what env leaves out is filled as
// record does: no waiting, no signals, a sync that works.
func recordIn(home string, env recordEnv, args ...string) (int, string, string) {
	if env.wait == nil {
		env.wait = func() bool { return false }
	}
	if env.syncDir == nil {
		env.syncDir = syncDir
	}
	if env.free == nil {
		env.free = func(string) (int64, error) { return 1 << 50, nil }
	}
	var out, errb syncBuffer
	code := runRecordWith(args, home, runnerStateIn(home), &out, &errb, env)
	return code, out.String(), errb.String()
}

// syncBuffer is a buffer two goroutines may write: an interrupt's handler
// writes beside the run.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// A compact then a swap: the record's bytes are unchanged by the compact,
// the swap keeps them as the backup, and the new record opens as a store.
func TestRecordCompactAndSwap(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	rec := filepath.Join(home, "events.db")
	recordWith(t, rec, "t1", "t2")
	before := sumOf(t, rec)
	code, out, errs := record(home, "compact")
	if code != 0 || !strings.Contains(out, "ready:") {
		t.Fatalf("compact: %d\n%s\n%s", code, out, errs)
	}
	for _, want := range []string{"ok   integrity_check", "ok   events", "ok   calls", "ok   pieces", "ok   call_context", "sizes: before"} {
		if !strings.Contains(out, want) {
			t.Fatalf("compact's report lacks %q:\n%s", want, out)
		}
	}
	if sumOf(t, rec) != before {
		t.Fatal("compact changed the record's bytes")
	}
	newSum := sumOf(t, filepath.Join(home, compactNew))
	code, out, errs = record(home, "swap")
	if code != 0 || !strings.Contains(out, "swapped:") {
		t.Fatalf("swap: %d\n%s\n%s", code, out, errs)
	}
	if sumOf(t, filepath.Join(home, compactBackup)) != before || sumOf(t, rec) != newSum {
		t.Fatal("the swap did not put the checked files where they belong")
	}
	if _, err := os.Stat(filepath.Join(home, compactBackup+".verified.json")); err != nil {
		t.Fatalf("the check's record did not go beside the backup: %v", err)
	}
	st, err := store.Open(rec)
	if err != nil {
		t.Fatal(err)
	}
	c, ok, err := st.CallContext("x-t2", true)
	st.Close()
	if err != nil || !ok || c.Reply == nil || len(c.Pieces) != 1 {
		t.Fatalf("a call read from the new record: %+v %v %v", c, ok, err)
	}
	// A second swap finds no check, and the backup stays.
	if code, _, errs = record(home, "swap"); code == 0 || !strings.Contains(errs, "no passing check") {
		t.Fatalf("a second swap: %d %s", code, errs)
	}
	if code, _, errs = record(home, "compact"); code == 0 || !strings.Contains(errs, compactBackup) {
		t.Fatalf("a compact beside a backup: %d %s", code, errs)
	}
}

// A swap with no passing check refuses, and so does one whose files are not
// those the check passed: the new file changed, or the record did.
func TestRecordSwapRefusesWithoutAPassingCheck(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	rec := filepath.Join(home, "events.db")
	recordWith(t, rec, "t1")
	copyTo(t, rec, filepath.Join(home, compactNew))
	if code, _, errs := record(home, "swap"); code == 0 || !strings.Contains(errs, "no passing check") {
		t.Fatalf("a swap with no check: %d %s", code, errs)
	}
	if err := os.Remove(filepath.Join(home, compactNew)); err != nil {
		t.Fatal(err)
	}
	if code, out, errs := record(home, "compact"); code != 0 {
		t.Fatalf("compact: %d %s %s", code, out, errs)
	}
	// The new file changed after the check.
	db, err := sql.Open("sqlite", "file:"+filepath.Join(home, compactNew))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO meta(key, value) VALUES('late', '1')`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if code, _, errs := record(home, "swap"); code == 0 || !strings.Contains(errs, "the new file is not the file the check passed") {
		t.Fatalf("a swap of a changed new file: %d %s", code, errs)
	}
	if _, err := os.Stat(filepath.Join(home, compactBackup)); err == nil {
		t.Fatal("a refused swap renamed the record")
	}
}

// The record changed after the check (a service ran in between): the swap
// refuses.
func TestRecordSwapRefusesAChangedRecord(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	rec := filepath.Join(home, "events.db")
	recordWith(t, rec, "t1")
	if code, out, errs := record(home, "compact"); code != 0 {
		t.Fatalf("compact: %d %s %s", code, out, errs)
	}
	recordWith(t, rec, "t9")
	code, _, errs := record(home, "swap")
	if code == 0 || !(strings.Contains(errs, "the record is not the file the check passed") || strings.Contains(errs, "write-ahead log")) {
		t.Fatalf("a swap after the record changed: %d %s", code, errs)
	}
}

// While a service holds the record (its store open), compact and swap
// refuse and write nothing.
func TestRecordRefusesWhileTheLockIsHeld(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	rec := filepath.Join(home, "events.db")
	recordWith(t, rec, "t1")
	if code, out, errs := record(home, "compact"); code != 0 {
		t.Fatalf("compact: %d %s %s", code, out, errs)
	}
	st, err := store.Open(rec)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, cmd := range []string{"swap", "compact"} {
		if code, _, errs := record(home, cmd); code == 0 || !strings.Contains(errs, "holds this record's lock") {
			t.Fatalf("%s while the lock is held: %d %s", cmd, code, errs)
		}
	}
	if _, err := os.Stat(filepath.Join(home, compactBackup)); err == nil {
		t.Fatal("a refused swap renamed the record")
	}
}

// A disk under the floor from the start: compact refuses, says the
// numbers, and writes no file.
func TestRecordCompactRefusesUnderTheFloor(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	recordWith(t, filepath.Join(home, "events.db"), "t1")
	code, _, errs := recordIn(home, recordEnv{free: func(string) (int64, error) { return 1 << 30, nil }}, "compact")
	if code == 0 || !strings.Contains(errs, "under the floor of 2.15 GB") {
		t.Fatalf("compact under the floor: %d %s", code, errs)
	}
	for _, f := range []string{compactNew, compactReceipt} {
		if _, err := os.Stat(filepath.Join(home, f)); err == nil {
			t.Fatalf("a refused compact wrote %s", f)
		}
	}
}

// A disk that runs out partway, a free-space func that counts what the new
// file takes: compact stops at the floor, removes only what it wrote (a
// file beside them of another's stays), and the record is as it was.
func TestRecordCompactStopsAtTheFloor(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	rec := filepath.Join(home, "events.db")
	recordWith(t, rec, "t1", "t2", "t3", "t4")
	before := sumOf(t, rec)
	theirs := filepath.Join(home, "events.new.db.notes")
	if err := os.WriteFile(theirs, []byte("theirs"), 0o600); err != nil {
		t.Fatal(err)
	}
	const floor = 1 << 30
	fresh := filepath.Join(home, compactNew)
	free := func(string) (int64, error) {
		fi, err := os.Stat(fresh)
		if err != nil {
			return floor + 8192, nil // two pages above the floor
		}
		return floor + 8192 - fi.Size(), nil
	}
	code, _, errs := recordIn(home, recordEnv{free: free}, "compact", "-floor", "1GB")
	if code == 0 || !strings.Contains(errs, "stopped before the disk went under its floor of 1.07 GB") ||
		!strings.Contains(errs, "removed what this run wrote: "+fresh) {
		t.Fatalf("compact on a disk that runs out: %d %s", code, errs)
	}
	for _, f := range []string{compactNew, compactNew + "-wal", compactNew + "-shm", compactNew + "-journal", compactReceipt} {
		if _, err := os.Stat(filepath.Join(home, f)); err == nil {
			t.Fatalf("%s is left after the floor stopped compact", f)
		}
	}
	if b, err := os.ReadFile(theirs); err != nil || string(b) != "theirs" {
		t.Fatal("compact removed a file it did not write")
	}
	if sumOf(t, rec) != before {
		t.Fatal("a stopped compact changed the record")
	}
}

// A file of the run's list that is there before it starts (here the -shm,
// with no new file) is another's: compact refuses, names it, and leaves it.
func TestRecordLeavesAnyFileOfItsListItDidNotWrite(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	recordWith(t, filepath.Join(home, "events.db"), "t1")
	shm := filepath.Join(home, compactNew+"-shm")
	if err := os.WriteFile(shm, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errs := record(home, "compact")
	if code == 0 || !strings.Contains(errs, shm+" is there from an earlier run") {
		t.Fatalf("compact beside a -shm it did not write: %d %s", code, errs)
	}
	if _, err := os.Stat(shm); err != nil {
		t.Fatal("compact removed a -shm it did not write")
	}
}

// The -floor flag reads sizes; one that is not a size is refused.
func TestRecordFloorFlag(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]int64{"2GB": 2 << 30, "500MB": 500 << 20, "4096": 4096, "1 kb": 1024} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Fatalf("parseSize(%q) = %d %v, want %d", in, got, err, want)
		}
	}
	home := t.TempDir()
	recordWith(t, filepath.Join(home, "events.db"), "t1")
	if code, _, errs := record(home, "compact", "-floor", "lots"); code != 2 || !strings.Contains(errs, "is not a size") {
		t.Fatalf("a floor that is not a size: %d %s", code, errs)
	}
}

func copyTo(t *testing.T, from, to string) {
	t.Helper()
	b, err := os.ReadFile(from)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// ranTurn records in control's queue at path a turn job of (session, turn)
// with one attempt on runner, in state.
func ranTurn(t *testing.T, path, runner, session, turn, state string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	job := "j-" + turn
	if _, err := db.Exec(`INSERT INTO jobs(id, team, kind, state, request_hash, spec, links, turn, session, created, updated)
		VALUES(?, 'default', 'turn', ?, '', '{}', '{}', ?, ?, 1, 1)`, job, state, turn, session); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO attempts(id, job, number, runner, state, lease_until, taken) VALUES(?, ?, 1, ?, ?, 0, 1)`,
		"a-"+turn, job, runner, state); err != nil {
		t.Fatal(err)
	}
}

// The runner's record loses the turns control holds whole, by the held
// check read from control's files: a turn control lacks, one still running
// on the runner, one an outbox entry names, and one of another runner stay.
func TestRecordCompactRunner(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	recordWith(t, filepath.Join(home, "events.db"), "t-held", "t-running", "t-outbox", "t-other")
	recordWith(t, filepath.Join(runnerStateIn(home), "events.db"), "t-held", "t-lacks", "t-running", "t-outbox", "t-other")
	jobs := filepath.Join(home, "jobs.db")
	q, err := queuetest.Open(jobs, nil, ids.OwnerID("own_test"))
	if err != nil {
		t.Fatal(err)
	}
	q.Close()
	ranTurn(t, jobs, "r-mine", "s", "t-held", "succeeded")
	ranTurn(t, jobs, "r-mine", "s", "t-lacks", "succeeded")
	ranTurn(t, jobs, "r-mine", "s", "t-running", queue.Running)
	ranTurn(t, jobs, "r-mine", "s", "t-outbox", "succeeded")
	ranTurn(t, jobs, "r-other", "s", "t-other", "succeeded")
	if err := os.WriteFile(filepath.Join(runnerStateIn(home), runnerState), []byte(`{"runner":"r-mine"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(runnerStateIn(home), outboxDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runnerStateIn(home), outboxDir, "a-t-outbox.json"),
		[]byte(`{"job":"j-t-outbox","turn":"t-outbox","session":"s","attempt":"a-t-outbox"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errs := record(home, "compact", "-runner")
	if code != 0 {
		t.Fatalf("compact -runner: %d\n%s\n%s", code, out, errs)
	}
	for _, want := range []string{
		"turns: 5, confirmed and left out: 1; removed events 3, calls 1, replies 1",
		"kept 1 turns: an outbox entry or a kept end names it",
		"kept 1 turns: control lacks part of it",
		"kept 2 turns: control has no ended job of this turn on this runner",
		"removed, as the check found it: 3 events of 1 confirmed turns (of 5)",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("the report lacks %q:\n%s", want, out)
		}
	}
	code, out, errs = record(home, "swap", "-runner")
	if code != 0 {
		t.Fatalf("swap -runner: %d %s %s", code, out, errs)
	}
	rs, err := store.OpenReadOnly(filepath.Join(runnerStateIn(home), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer rs.Close()
	turns, err := rs.RecordedTurns()
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(turns); strings.Contains(got, "t-held") || len(turns) != 4 {
		t.Fatalf("the runner's turns after the swap: %s", got)
	}
}

// An outbox entry that cannot be read names no turn the check can keep: the
// runner's compact refuses, and writes no file.
func TestRecordCompactRunnerRefusesAnUnreadableOutboxEntry(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	recordWith(t, filepath.Join(home, "events.db"), "t1")
	recordWith(t, filepath.Join(runnerStateIn(home), "events.db"), "t1")
	q, err := queuetest.Open(filepath.Join(home, "jobs.db"), nil, ids.OwnerID("own_test"))
	if err != nil {
		t.Fatal(err)
	}
	q.Close()
	if err := os.WriteFile(filepath.Join(runnerStateIn(home), runnerState), []byte(`{"runner":"r-mine"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(runnerStateIn(home), outboxDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runnerStateIn(home), outboxDir, "a-x.json"), []byte(`{not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errs := record(home, "compact", "-runner")
	if code == 0 || !strings.Contains(errs, "cannot be read") {
		t.Fatalf("compact -runner with an unreadable entry: %d %s", code, errs)
	}
	if _, err := os.Stat(filepath.Join(runnerStateIn(home), compactNew)); err == nil {
		t.Fatal("a refused compact wrote the new file")
	}
}

// A swap that stopped after its first step (the backup linked, the new file
// not renamed in): compact says so and refuses; swap checks both files again
// and finishes it.
func TestRecordFinishesAStoppedSwap(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	rec := filepath.Join(home, "events.db")
	recordWith(t, rec, "t1")
	before := sumOf(t, rec)
	if code, out, errs := record(home, "compact"); code != 0 {
		t.Fatalf("compact: %d %s %s", code, out, errs)
	}
	newSum := sumOf(t, filepath.Join(home, compactNew))
	if err := os.Link(rec, filepath.Join(home, compactBackup)); err != nil {
		t.Fatal(err)
	}
	code, _, errs := record(home, "compact")
	if code == 0 || !strings.Contains(errs, "a swap stopped after its first step") || !strings.Contains(errs, "is a second name for") ||
		!strings.Contains(errs, "run agentbus record swap to finish it") {
		t.Fatalf("compact in a stopped swap: %d %s", code, errs)
	}
	code, out, errs := record(home, "swap")
	if code != 0 || !strings.Contains(out, "finishing it") {
		t.Fatalf("swap in a stopped swap: %d %s %s", code, out, errs)
	}
	if sumOf(t, rec) != newSum || sumOf(t, filepath.Join(home, compactBackup)) != before {
		t.Fatal("the finished swap did not put the checked files where they belong")
	}
}

// A stopped swap whose record changed since the check (a service ran in
// between, writing through both names) is not finished: swap says what the
// folder holds and what to do, and changes nothing.
func TestRecordStoppedSwapAfterTheRecordChanged(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	rec := filepath.Join(home, "events.db")
	recordWith(t, rec, "t1")
	if code, out, errs := record(home, "compact"); code != 0 {
		t.Fatalf("compact: %d %s %s", code, out, errs)
	}
	backup := filepath.Join(home, compactBackup)
	if err := os.Link(rec, backup); err != nil {
		t.Fatal(err)
	}
	recordWith(t, rec, "t9")
	code, _, errs := record(home, "swap")
	if code == 0 || !strings.Contains(errs, "a swap stopped after its first step") || !strings.Contains(errs, "remove the second name") {
		t.Fatalf("swap of a stopped swap whose record changed: %d %s", code, errs)
	}
	a, _ := os.Stat(rec)
	b, _ := os.Stat(backup)
	if !os.SameFile(a, b) {
		t.Fatal("a refused swap moved a file")
	}
	if _, err := os.Stat(filepath.Join(home, compactNew)); err != nil {
		t.Fatal("a refused swap moved the new file")
	}
}

// The runner's record in use: the refusal says to stop agentbus up, which
// starts its runner again.
func TestRecordRunnerInUseSaysToStopUp(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	rp := filepath.Join(runnerStateIn(home), "events.db")
	recordWith(t, rp, "t1")
	st, err := store.Open(rp)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if code, _, errs := record(home, "compact", "-runner"); code == 0 || !strings.Contains(errs, "stop agentbus up first") {
		t.Fatalf("compact -runner in use: %d %s", code, errs)
	}
}

// The lock held for a moment, as up holds its runner's to look at it: the
// command tries again and goes on. The wait releases the lock itself, so
// the test waits on that event, not on the clock.
func TestRecordWaitsOutAMomentaryLock(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	rec := filepath.Join(home, "events.db")
	recordWith(t, rec, "t1")
	st, err := store.Open(rec)
	if err != nil {
		t.Fatal(err)
	}
	tries := 0
	wait := func() bool {
		tries++
		if tries == 1 {
			st.Close()
		}
		return tries < 3
	}
	if code, out, errs := recordWaiting(home, wait, "compact"); code != 0 || tries != 1 {
		t.Fatalf("compact after a momentary lock: %d (tries %d) %s %s", code, tries, out, errs)
	}
}

// lockFor stops once its spell is waited out, and waits through the sleep
// it is handed: here a count, not the clock.
func TestLockForWaitsItsSpell(t *testing.T) {
	t.Parallel()
	var slept time.Duration
	wait := lockFor(100*time.Millisecond, func(d time.Duration) { slept += d })
	n := 0
	for wait() {
		n++
	}
	if n != 4 || slept != 100*time.Millisecond {
		t.Fatalf("tries %d, slept %s; want 4 and 100ms", n, slept)
	}
}

// A compact whose check fails removes the new file it wrote, says so, and
// leaves the record as it was.
func TestRecordFailedCheckRemovesWhatItWrote(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	rec := filepath.Join(home, "events.db")
	recordWith(t, rec, "t1", "t2")
	before := sumOf(t, rec)
	breakIt := func(fresh string) {
		db, err := sql.Open("sqlite", "file:"+fresh)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(`DELETE FROM events WHERE seq = (SELECT MAX(seq) FROM events)`); err != nil {
			t.Fatal(err)
		}
	}
	code, out, errs := recordIn(home, recordEnv{built: breakIt}, "compact")
	if code == 0 || !strings.Contains(out, "FAIL events") || !strings.Contains(errs, "the check failed") ||
		!strings.Contains(errs, "removed what this run wrote: "+filepath.Join(home, compactNew)) {
		t.Fatalf("a failed check: %d %s %s", code, out, errs)
	}
	for _, f := range []string{compactNew, compactNew + "-wal", compactNew + "-shm", compactNew + "-journal", compactReceipt} {
		if _, err := os.Stat(filepath.Join(home, f)); err == nil {
			t.Fatalf("%s is left after a failed check", f)
		}
	}
	if sumOf(t, rec) != before {
		t.Fatal("a failed compact changed the record")
	}
}

// An interrupt while compact copies: the copy stops at its next chunk,
// and only then are the run's files removed; the command answers 130 and
// the record is as it was. The interrupt comes from the first reading of
// the free space the copy makes, and the test waits for the handler to say
// it marked the run: events, not timing.
func TestRecordInterruptWhileCopying(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	rec := filepath.Join(home, "events.db")
	recordWith(t, rec, "t1", "t2")
	before := sumOf(t, rec)
	sigs := make(chan os.Signal, 1)
	var out *syncBuffer
	reads := 0
	free := func(string) (int64, error) {
		if reads++; reads == 3 { // two before the copy, then the copy's first
			sigs <- os.Interrupt
			testwait.Until(t, "the interrupt marks the run", func() bool {
				return out != nil && strings.Contains(out.String(), "the copy stops at its next chunk")
			})
		}
		return 1 << 50, nil
	}
	exited, checked := false, false
	env := recordEnv{interrupts: sigs, exit: func(int) { exited = true }, free: free, wait: func() bool { return false }, syncDir: syncDir,
		built: func(string) { checked = true }}
	var errb syncBuffer
	out = &syncBuffer{}
	code := runRecordWith([]string{"compact"}, home, runnerStateIn(home), out, &errb, env)
	// The check after the interrupt asks Stop before it reads the free
	// space: one more reading means the copy went on.
	if checked || reads != 3 {
		t.Fatalf("the copy went on after the interrupt (%d readings of the free space, checked %v); it stops at its next chunk", reads, checked)
	}
	if code != 130 || exited || !strings.Contains(errb.String(), "interrupted; removed what this run wrote") {
		t.Fatalf("compact interrupted while copying: %d (exit called %v) %s %s", code, exited, out.String(), errb.String())
	}
	for _, f := range []string{compactNew, compactReceipt} {
		if _, err := os.Stat(filepath.Join(home, f)); err == nil {
			t.Fatalf("%s is left after an interrupt", f)
		}
	}
	if sumOf(t, rec) != before {
		t.Fatal("an interrupted compact changed the record")
	}
}

// An interrupt while compact checks: nothing writes then, so the handler
// removes the run's files and ends the process with 130. At that exit the
// files are gone already, and no receipt comes after.
func TestRecordInterruptWhileChecking(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	rec := filepath.Join(home, "events.db")
	recordWith(t, rec, "t1", "t2")
	before := sumOf(t, rec)
	sigs := make(chan os.Signal, 1)
	type atExit struct {
		code int
		left []string
	}
	exits := make(chan atExit, 1)
	exit := func(c int) {
		var left []string
		for _, f := range []string{compactNew, compactNew + "-wal", compactNew + "-shm", compactNew + "-journal", compactReceipt} {
			if _, err := os.Stat(filepath.Join(home, f)); err == nil {
				left = append(left, f)
			}
		}
		exits <- atExit{c, left}
	}
	built := func(string) {
		sigs <- os.Interrupt
		got := testwait.Recv(t, "the interrupt's exit", exits)
		exits <- got
	}
	code, _, errs := recordIn(home, recordEnv{interrupts: sigs, exit: exit, built: built}, "compact")
	got := testwait.Recv(t, "the exit", exits)
	if got.code != 130 || len(got.left) != 0 {
		t.Fatalf("at the interrupt's exit: code %d, files left %v", got.code, got.left)
	}
	if code != 130 || !strings.Contains(errs, "interrupted") {
		t.Fatalf("compact interrupted while checking: %d %s", code, errs)
	}
	for _, f := range []string{compactNew, compactReceipt} {
		if _, err := os.Stat(filepath.Join(home, f)); err == nil {
			t.Fatalf("%s is left after an interrupt", f)
		}
	}
	if sumOf(t, rec) != before {
		t.Fatal("an interrupted compact changed the record")
	}
}

// A new file this run did not write is never removed: compact refuses and
// names it, and it stays as it was.
func TestRecordLeavesANewFileItDidNotWrite(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	recordWith(t, filepath.Join(home, "events.db"), "t1")
	other := filepath.Join(home, compactNew)
	if err := os.WriteFile(other, []byte("someone's"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errs := record(home, "compact")
	if code == 0 || !strings.Contains(errs, other+" is there from an earlier run") {
		t.Fatalf("compact over a file it did not write: %d %s", code, errs)
	}
	if b, err := os.ReadFile(other); err != nil || string(b) != "someone's" {
		t.Fatal("compact touched a file it did not write")
	}
}

// A swap whose folder cannot be synced says so, with the state. The sync
// after the link fails: the swap stops before its rename, the record is the
// old one, and a second swap finishes it. The last sync fails: the names are
// swapped, and a power loss may bring the old names back.
func TestRecordSwapReportsAFailedFolderSync(t *testing.T) {
	t.Parallel()
	failOn := func(n int) func(string) error {
		calls := 0
		return func(string) error {
			if calls++; calls == n {
				return errors.New("no")
			}
			return nil
		}
	}
	home := t.TempDir()
	rec := filepath.Join(home, "events.db")
	recordWith(t, rec, "t1")
	before := sumOf(t, rec)
	if code, out, errs := record(home, "compact"); code != 0 {
		t.Fatalf("compact: %d %s %s", code, out, errs)
	}
	newSum := sumOf(t, filepath.Join(home, compactNew))
	code, _, errs := recordIn(home, recordEnv{syncDir: failOn(1)}, "swap")
	if code == 0 || !strings.Contains(errs, "the swap stopped before its rename") || sumOf(t, rec) != before {
		t.Fatalf("swap with a failed sync after the link: %d %s", code, errs)
	}
	if code, out, errs := record(home, "swap"); code != 0 || !strings.Contains(out, "finishing it") || sumOf(t, rec) != newSum {
		t.Fatalf("the swap after it: %d %s %s", code, out, errs)
	}

	home = t.TempDir()
	rec = filepath.Join(home, "events.db")
	recordWith(t, rec, "t1")
	if code, out, errs := record(home, "compact"); code != 0 {
		t.Fatalf("compact: %d %s %s", code, out, errs)
	}
	newSum = sumOf(t, filepath.Join(home, compactNew))
	code, out, errs := recordIn(home, recordEnv{syncDir: failOn(2)}, "swap")
	if code == 0 || strings.Contains(out, "swapped:") || !strings.Contains(errs, "the swap is made but not known to be on the disk") ||
		!strings.Contains(errs, rec+" is the new record") || !strings.Contains(errs, "naming the same file as "+rec+", run agentbus record swap again to finish") {
		t.Fatalf("swap with a failed last sync: %d %s %s", code, out, errs)
	}
	if sumOf(t, rec) != newSum {
		t.Fatal("the swap was not made")
	}
}

// A write-ahead log that moving into the record could take the disk under
// the floor: compact refuses before it touches the record.
func TestRecordCompactCountsTheWALAgainstTheFloor(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	rec := filepath.Join(home, "events.db")
	recordWith(t, rec, "t1")
	if err := os.WriteFile(rec+"-wal", make([]byte, 64<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	before := sumOf(t, rec)
	free := func(string) (int64, error) { return 1<<30 + 32<<10, nil } // 32 KB above the floor, under the log
	code, _, errs := recordIn(home, recordEnv{free: free}, "compact", "-floor", "1GB")
	if code == 0 || !strings.Contains(errs, "moving the record's write-ahead log") {
		t.Fatalf("compact with a log over the room: %d %s", code, errs)
	}
	if sumOf(t, rec) != before {
		t.Fatal("compact moved the log into the record")
	}
}

// A symlink at the backup's name is no backup: swap and compact do not
// take it for a stopped swap, and swap refuses, so the old record keeps a
// name.
func TestRecordSymlinkIsNoBackup(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	rec := filepath.Join(home, "events.db")
	recordWith(t, rec, "t1")
	if code, out, errs := record(home, "compact"); code != 0 {
		t.Fatalf("compact: %d %s %s", code, out, errs)
	}
	before := sumOf(t, rec)
	if err := os.Symlink("events.db", filepath.Join(home, compactBackup)); err != nil {
		t.Fatal(err)
	}
	code, out, errs := record(home, "swap")
	if code == 0 || strings.Contains(out, "finishing it") || !strings.Contains(errs, "is there already") {
		t.Fatalf("swap beside a symlink at the backup's name: %d %s %s", code, out, errs)
	}
	if sumOf(t, rec) != before {
		t.Fatal("swap moved the record beside a symlink backup")
	}
}

// After a swap, a backup or its receipt from it is there: compact names
// each one to move, whichever is left.
func TestRecordCompactNamesEachEarlierSwapFile(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	recordWith(t, filepath.Join(home, "events.db"), "t1")
	rec := filepath.Join(home, compactBackup+".verified.json")
	if p := pathsOf(home, runnerStateIn(home), false); p.backupRec != rec {
		t.Fatalf("the backup's receipt: %s", p.backupRec)
	}
	if err := os.WriteFile(rec, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errs := record(home, "compact")
	if code == 0 || !strings.Contains(errs, rec+" is there from an earlier swap") {
		t.Fatalf("compact beside the backup's receipt: %d %s", code, errs)
	}
	if err := os.WriteFile(filepath.Join(home, compactBackup), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errs = record(home, "compact")
	if code == 0 || !strings.Contains(errs, filepath.Join(home, compactBackup)+" and "+rec+" are there from an earlier swap") {
		t.Fatalf("compact beside both: %d %s", code, errs)
	}
}

// The runner's record names swap -runner when it says how to go on.
func TestRecordRunnerMessagesSayRunner(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	rp := filepath.Join(runnerStateIn(home), "events.db")
	recordWith(t, rp, "t1")
	if err := os.WriteFile(filepath.Join(runnerStateIn(home), compactNew), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errs := record(home, "compact", "-runner"); code == 0 || !strings.Contains(errs, "agentbus record swap -runner") {
		t.Fatalf("compact -runner beside a new file: %d %s", code, errs)
	}
}

// A symlink at the new file's name is never swapped in, even when it points
// at the checked file: the swap refuses and renames nothing.
func TestRecordSwapRefusesASymlinkedNewFile(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	rec := filepath.Join(home, "events.db")
	recordWith(t, rec, "t1", "t2")
	if code, out, errs := record(home, "compact"); code != 0 {
		t.Fatalf("compact: %d %s %s", code, out, errs)
	}
	fresh := filepath.Join(home, compactNew)
	moved := filepath.Join(t.TempDir(), "elsewhere.db")
	if err := os.Rename(fresh, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(moved, fresh); err != nil {
		t.Fatal(err)
	}
	before := sumOf(t, rec)
	code, _, errs := record(home, "swap")
	if code == 0 || !strings.Contains(errs, fresh+" is not a plain file") {
		t.Fatalf("swap of a symlink: %d %s", code, errs)
	}
	if sumOf(t, rec) != before || exists(filepath.Join(home, compactBackup)) {
		t.Fatal("a refused swap changed the record or made a backup")
	}
	if fi, err := os.Lstat(rec); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("the record is no longer a plain file: %v", err)
	}
}
