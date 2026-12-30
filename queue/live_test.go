package queue

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/testwait"
)

// tenLinks is a chain of ten keys below top, each made by the one before. It
// answers top and the last key, whose hash is h-link-9.
func tenLinks(tb testing.TB, q *Queue) (top, last Key) {
	tb.Helper()
	now := time.Unix(1_800_000_000, 0)
	top, err := q.CreateKey(DefaultTeam, "top", policy.Spec{}, nil, "h-top", now)
	if err != nil {
		tb.Fatal(err)
	}
	last = top
	for i := 0; i < 10; i++ {
		if last, err = q.CreateKey(DefaultTeam, fmt.Sprintf("link %d", i), policy.Spec{}, byRef(last.ID), fmt.Sprintf("h-link-%d", i), now); err != nil {
			tb.Fatal(err)
		}
	}
	return top, last
}

// A key ten links deep is refused once the top of its chain is revoked: only
// the top is marked, and the walk finds it and names it. New work with the
// deep key is refused too. A key outside the chain still works.
func TestTenLinksDeepIsRefusedWhenItsTopIs(t *testing.T) {
	q := keysQueue(t)
	top, last := tenLinks(t, q)
	beside, err := q.CreateKey(DefaultTeam, "beside", policy.Spec{}, nil, "h-beside", time.Unix(1_800_000_000, 0))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.KeyByHash("h-link-9"); err != nil {
		t.Fatalf("the deep key before the revoke: %v", err)
	}
	if _, err := q.RevokeKey(DefaultTeam, top.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := q.KeyByHash("h-link-9"); !errors.Is(err, ErrNotFound) {
		t.Errorf("the key ten links below a revoked key: %v, want refused", err)
	}
	_, _, err = q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "more"}, Links{KeyID: last.ID})
	var ended *KeyEnded
	if !errors.Is(err, ErrTreeRevoked) || !errors.As(err, &ended) || ended.ID != top.ID || ended.Name != "top" {
		t.Errorf("work with the deep key: %v, want it refused naming %s", err, top.ID)
	}
	if err := q.Live(DefaultTeam, beside.ID); err != nil {
		t.Errorf("a key outside the chain: %v", err)
	}
}

// BenchmarkLiveTenLinks is the walk of a live key ten links deep: the
// longest it takes, since a live chain is read to its top.
func BenchmarkLiveTenLinks(b *testing.B) {
	q, err := openRooted(b.TempDir()+"/jobs.db", nil, "own_0123456789abcdef")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { q.Close() })
	tenLinks(b, q)
	k, err := q.KeyByHash("h-link-9")
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := q.Live(DefaultTeam, k.ID); err != nil {
			b.Fatal(err)
		}
	}
}

// A turn that finished ends nothing (his call, 2026-12-10): a key it made,
// or the sign-in code it made traded after it finished, is made and works.
func TestFinishedTurnsMakingStaysLive(t *testing.T) {
	q, _ := open(t)
	a, at, r := running(t, q)
	if _, err := q.End(r.ID, at.ID, at.Number, firstEnd(a, Finish{Status: Finished})); err != nil {
		t.Fatal(err)
	}
	if j := get(t, q, a.ID); j.Ended == nil {
		t.Fatal("the turn did not end")
	}
	if _, _, err := q.CreateSignIn(DefaultTeam, "cockpit", byRef(a.Turn), "h-after-finish", nil, time.Now()); err != nil {
		t.Fatalf("a sign-in from a finished turn's code, traded after it ended: %v", err)
	}
	if _, _, err := q.SignInByHash("h-after-finish"); err != nil {
		t.Errorf("the sign-in from a finished turn's code: %v, want live", err)
	}
}

// A stopped coordinator does not cut off what it asked for (his call,
// 2026-12-10): its builder keeps working, and the builder's result is
// delivered back to the coordinator's session as a new turn.
func TestStoppedCoordinatorsBuilderStillDelivers(t *testing.T) {
	q := keysQueue(t)
	now := time.Unix(1_800_000_000, 0)
	k, err := q.CreateKey(DefaultTeam, "person", policy.Spec{}, nil, "h-person", now)
	if err != nil {
		t.Fatal(err)
	}
	coord := treeJob(t, q, Links{KeyID: k.ID, KeyName: k.Name})
	builder := treeJob(t, q, Links{Chain: &Chain{Root: "s_root", Depth: 1, By: coord.Turn, BySession: "s_root"}})
	if _, err := q.Cancel(DefaultTeam, coord.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "the result"},
		Links{ResultOf: &ResultOf{Job: builder.ID, Turn: builder.Turn}, Chain: &Chain{Root: "s_root", Depth: 1, By: coord.Turn}, MadeBy: coord.Turn}); err != nil {
		t.Fatalf("the builder's result, delivered to the stopped coordinator: %v, want made", err)
	}
}

// A queued job a revoked key asked for never runs, in the folders lane too: the
// take ends it, cancelled with reason revoked.
func TestQueuedFolderJobOfARevokedKeyNeverRuns(t *testing.T) {
	q, _ := open(t)
	k, err := q.CreateKey(DefaultTeam, "leaked", policy.Spec{}, nil, "h-leaked", time.Unix(1_800_000_000, 0))
	if err != nil {
		t.Fatal(err)
	}
	r := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	check, _, err := q.RegisterFolder(DefaultTeam, FolderRequest{Machine: conA, Paths: []string{"/x"}, By: &By{Kind: "person", KeyID: k.ID, KeyName: k.Name}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.RevokeKey(DefaultTeam, k.ID); err != nil {
		t.Fatal(err)
	}
	if j, _, ok, err := q.Take(r.ID, lease, LaneFolders); err != nil || ok {
		t.Fatalf("a take after the key was revoked: %s %v %v, want nothing", j.ID, ok, err)
	}
	if j := get(t, q, check.ID); j.State != Cancelled || j.Reason != ReasonRevoked {
		t.Errorf("the folder job: %s %q, want cancelled, revoked", j.State, j.Reason)
	}
}

// A queued removal stopped before a runner takes it ends with no finish: its
// outcome is marked due in the same transaction, so control writes it. A queued
// turn has no outcome to write.
func TestStoppedQueuedRemovalOutcomeDue(t *testing.T) {
	q, _ := open(t)
	capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	rm := barrier(t, q, "ws_1", nil)
	if _, err := q.Cancel(DefaultTeam, rm.ID); err != nil {
		t.Fatal(err)
	}
	if j := get(t, q, rm.ID); j.State != Cancelled || !outcomeDue(t, q, rm.ID) {
		t.Errorf("the stopped removal: %s, its outcome due %v; want cancelled, due", j.State, outcomeDue(t, q, rm.ID))
	}
	turn := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA})
	if _, err := q.Cancel(DefaultTeam, turn.ID); err != nil {
		t.Fatal(err)
	}
	if outcomeDue(t, q, turn.ID) {
		t.Error("a stopped turn's outcome is due")
	}
}

// outcomeDue says job id is among the ended jobs whose outcome is due.
func outcomeDue(t *testing.T, q *Queue, id string) bool {
	t.Helper()
	due, err := q.OutcomesDue(nil, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range due {
		if j.ID == id {
			return true
		}
	}
	return false
}

// Only live keys hold a place under the limit (found in review,
// 2026-12-12): 200 keys made below a root, the root revoked, and new keys
// can be made up to the limit again, then no more.
func TestKeysBelowARevokedKeyHoldNoPlace(t *testing.T) {
	q := keysQueue(t)
	now := time.Unix(1_800_000_000, 0)
	root, err := q.CreateKey(DefaultTeam, "root", policy.Spec{}, nil, "h-root", now)
	if err != nil {
		t.Fatal(err)
	}
	made := 2 // the queue's root, and this one
	for ; made < MaxKeys; made++ {
		if _, err := q.CreateKey(DefaultTeam, fmt.Sprintf("below %d", made), policy.Spec{}, byRef(root.ID), fmt.Sprintf("h-below-%d", made), now); err != nil {
			t.Fatalf("key %d below the root: %v", made, err)
		}
	}
	if _, err := q.CreateKey(DefaultTeam, "one too many", policy.Spec{}, nil, "h-over", now); !errors.Is(err, ErrTooManyKeys) {
		t.Fatalf("a key past the limit: %v, want ErrTooManyKeys", err)
	}
	if _, err := q.RevokeKey(DefaultTeam, root.ID); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < MaxKeys; i++ {
		if _, err := q.CreateKey(DefaultTeam, fmt.Sprintf("new %d", i), policy.Spec{}, nil, fmt.Sprintf("h-new-%d", i), now); err != nil {
			t.Fatalf("new key %d after the root was revoked: %v, want made", i, err)
		}
	}
	if _, err := q.CreateKey(DefaultTeam, "past the limit", policy.Spec{}, nil, "h-past", now); !errors.Is(err, ErrTooManyKeys) {
		t.Errorf("a key past the limit of live keys: %v, want ErrTooManyKeys", err)
	}
}

// WithLive holds the queue's immediate SQLite write lock across its callback,
// so a concurrent revocation (even from another DB handle) cannot commit
// between the liveness check and the callback returning; once revoked, a later
// WithLive returns ErrTreeRevoked without running the callback.
func TestWithLiveSerializesAgainstRevoke(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	now := time.Unix(1_800_000_000, 0)
	q1, err := openRooted(path, func() time.Time { return now }, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q1.Close() })
	q2, err := Open(path, func() time.Time { return now }, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q2.Close() })
	// Fail immediately on lock contention from the second handle, with no wait.
	if _, err := q2.db.Exec(`PRAGMA busy_timeout = 0`); err != nil {
		t.Fatal(err)
	}

	root, err := q1.CreateKey(DefaultTeam, "root", policy.Spec{}, nil, "h-root", now)
	if err != nil {
		t.Fatal(err)
	}
	child, err := q1.CreateKey(DefaultTeam, "child", policy.Spec{}, byRef(root.ID), "h-child", now)
	if err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- q1.WithLive(DefaultTeam, byRef(child.ID), func() error {
			close(entered)
			<-release
			return nil
		})
	}()

	testwait.Recv(t, "WithLive holds the write lock", entered)
	_, busyErr := q2.RevokeKey(DefaultTeam, root.ID)
	if busyErr == nil {
		close(release)
		t.Fatal("RevokeKey on second handle committed while WithLive held the write lock")
	}
	var sqliteErr interface{ Code() int }
	const sqliteBusy = 5 // SQLITE_BUSY primary result code
	if !errors.As(busyErr, &sqliteErr) || sqliteErr.Code()&0xff != sqliteBusy {
		close(release)
		t.Fatalf("RevokeKey while WithLive held lock: %v, want SQLITE_BUSY (code %d)", busyErr, sqliteBusy)
	}
	close(release)
	if err := testwait.Recv(t, "WithLive finishes", done); err != nil {
		t.Fatalf("WithLive: %v", err)
	}

	if _, err := q2.RevokeKey(DefaultTeam, root.ID); err != nil {
		t.Fatalf("RevokeKey after WithLive: %v", err)
	}
	ran := false
	if err := q1.WithLive(DefaultTeam, byRef(child.ID), func() error { ran = true; return nil }); !errors.Is(err, ErrTreeRevoked) {
		t.Fatalf("WithLive after revoke: %v, want ErrTreeRevoked", err)
	}
	if ran {
		t.Fatal("WithLive callback ran after ancestor key was revoked")
	}
	// Empty ref always runs without checking a key.
	if err := q1.WithLive(DefaultTeam, nil, func() error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("WithLive empty ref: err=%v ran=%v", err, ran)
	}
}

// Every queue write checks the caller's maker chain inside its own SQLite
// transaction: revoking an ancestor key stops every mutation below it without
// changing any row.
func TestQueueWritesRefuseRevokedChain(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	q, err := openRooted(filepath.Join(t.TempDir(), "jobs.db"), func() time.Time { return now }, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	root, err := q.CreateKey(DefaultTeam, "root", policy.Spec{}, nil, "h-root", now)
	if err != nil {
		t.Fatal(err)
	}
	child, err := q.CreateKey(DefaultTeam, "child", policy.Spec{}, byRef(root.ID), "h-child", now)
	if err != nil {
		t.Fatal(err)
	}
	beside, err := q.CreateKey(DefaultTeam, "beside", policy.Spec{}, nil, "h-beside", now)
	if err != nil {
		t.Fatal(err)
	}

	const machine = "con_0123456789abcdef"
	const ref = "fld_0123456789abcdef"
	r, err := q.RegisterRunner(DefaultTeam, "box-main", nil, "h-main", &Capabilities{
		Wall:      &WallReport{Engine: "srt", Levels: []string{WallCopy}},
		Machine:   machine,
		Inventory: &Inventory{Turns: Class{Total: 4}, FolderJobs: Class{Total: 4}, CPUs: 4},
		Folders:   []FolderInfo{{Ref: ref, Name: "repo"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	two := 2
	if _, err := q.SetTurnsAtOnce(DefaultTeam, r.MachineID(), &two); err != nil {
		t.Fatal(err)
	}
	// Start a running turn under child.
	turnJob, err := oldJob(q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: ref, Machine: machine, Prompt: "run", Isolate: true}, Links{KeyID: child.ID, KeyName: child.Name})
	if err != nil {
		t.Fatal(err)
	}
	_, at := take(t, q, r)
	if _, _, err := q.Start(r.ID, at.ID, at.Number, lease); err != nil {
		t.Fatal(err)
	}

	otherJob, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "other"}, Links{KeyID: beside.ID, KeyName: beside.Name})
	if err != nil {
		t.Fatal(err)
	}
	liveOn, err := q.RegisterWatchOn(DefaultTeam, OnTurnCompleted, OnFilter{Session: "s_watched"}, "s_to", OnReportDone, "", Maker{Key: beside.ID}, 0)
	if err != nil {
		t.Fatal(err)
	}
	login, err := q.StartLogin(DefaultTeam, "box", nil, "h-runner-login", "BCDFGHJK", nil)
	if err != nil {
		t.Fatal(err)
	}
	offline, err := q.RegisterRunner(DefaultTeam, "old", nil, "h-offline", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Make offline runner older than RunnerFresh so RemoveRunnerBy would succeed if live.
	if _, err := q.db.Exec(`UPDATE runners SET seen = ? WHERE id = ?`, nanos(now.Add(-2*RunnerFresh)), offline.ID); err != nil {
		t.Fatal(err)
	}

	// Seed ended+cancelled home and processes jobs BEFORE revoking
	// root so we verify a refused call does not delete eligible old jobs.
	seedCancelled := func(kind string, makeJob func() (Job, error)) string {
		t.Helper()
		j, err := makeJob()
		if err != nil {
			t.Fatalf("seed %s: %v", kind, err)
		}
		if _, err := q.Cancel(DefaultTeam, j.ID); err != nil {
			t.Fatalf("cancel %s: %v", kind, err)
		}
		return j.ID
	}
	oldHomeID := seedCancelled(KindHome, func() (Job, error) {
		return q.AskHomeBy(DefaultTeam, machine, nil)
	})
	oldProcsID := seedCancelled(KindProcesses, func() (Job, error) {
		return q.AskProcessesBy(DefaultTeam, machine, turnJob.Turn, nil)
	})

	// Revoke only root (not child directly): every check below must walk the chain.
	if _, err := q.RevokeKey(DefaultTeam, root.ID); err != nil {
		t.Fatal(err)
	}

	if _, err := q.RegisterWatchOn(DefaultTeam, OnTurnCompleted, OnFilter{Session: "s_new"}, "s_to", OnReportDone, "", Maker{Key: child.ID}, 0); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("RegisterWatchOn (new, revoked key): %v, want ErrTreeRevoked", err)
	}
	if _, err := q.RegisterWatchOn(DefaultTeam, OnTurnCompleted, OnFilter{Session: "s_watched"}, "s_to", OnReportDone, "idem-revoked", Maker{Key: child.ID}, 0); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("RegisterWatchOn (existing + idem key, revoked key): %v, want ErrTreeRevoked", err)
	}
	if err := q.RemoveOnBy(DefaultTeam, liveOn.ID, byRef(child.ID)); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("RemoveOnBy: %v, want ErrTreeRevoked", err)
	}
	if ons, err := q.ListOns(DefaultTeam); err != nil || len(ons) != 1 || ons[0].ID != liveOn.ID {
		t.Errorf("ons after refused mutations: %+v %v, want only %s", ons, err, liveOn.ID)
	}
	if _, err := q.CancelBy(DefaultTeam, otherJob.ID, byRef(child.ID)); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("CancelBy: %v, want ErrTreeRevoked", err)
	}
	if got := get(t, q, otherJob.ID); got.State != Queued {
		t.Errorf("otherJob state = %s, want queued", got.State)
	}
	if _, err := q.RevokeKeyBy(DefaultTeam, beside.ID, byRef(child.ID), nil); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("RevokeKeyBy: %v, want ErrTreeRevoked", err)
	}
	if _, err := q.KeyByHash("h-beside"); err != nil {
		t.Errorf("beside key revoked by revoked caller: %v", err)
	}
	three := 3
	if _, err := q.SetTurnsAtOnceBy(DefaultTeam, r.ID, &three, byRef(child.ID)); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("SetTurnsAtOnceBy(&3): %v, want ErrTreeRevoked", err)
	}
	if _, err := q.SetTurnsAtOnceBy(DefaultTeam, r.ID, nil, byRef(child.ID)); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("SetTurnsAtOnceBy(nil): %v, want ErrTreeRevoked", err)
	}
	if got, err := q.GetRunner(DefaultTeam, r.ID); err != nil || !got.CapacitySet || got.Capacity != 2 {
		t.Errorf("runner capacity after refused SetTurnsAtOnceBy: cap=%d set=%v err=%v, want cap=2 set=true", got.Capacity, got.CapacitySet, err)
	}
	if _, err := q.ApproveLoginBy(DefaultTeam, login.ID, "BCDFGHJK", byRef(child.ID)); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("ApproveLoginBy: %v, want ErrTreeRevoked", err)
	}
	if err := q.RefuseLoginBy(DefaultTeam, login.ID, byRef(child.ID)); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("RefuseLoginBy: %v, want ErrTreeRevoked", err)
	}
	if pending, err := q.PendingLogins(DefaultTeam); err != nil || len(pending) != 1 || pending[0].ID != login.ID {
		t.Errorf("pending logins after refused approve/refuse: %+v %v", pending, err)
	}
	if err := q.RemoveRunnerBy(DefaultTeam, offline.ID, byRef(child.ID)); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("RemoveRunnerBy: %v, want ErrTreeRevoked", err)
	}
	if _, err := q.RunnerByToken("h-offline"); err != nil {
		t.Errorf("offline runner removed by revoked caller: %v", err)
	}
	revBy := &By{Kind: "person", KeyID: child.ID}
	if _, _, err := q.RegisterFolder(DefaultTeam, FolderRequest{Machine: machine, Paths: []string{"/tmp"}, By: revBy}); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("RegisterFolder: %v, want ErrTreeRevoked", err)
	}
	if _, err := q.AskHomeBy(DefaultTeam, machine, revBy); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("AskHomeBy: %v, want ErrTreeRevoked", err)
	}
	if _, err := q.AskProcessesBy(DefaultTeam, machine, turnJob.Turn, revBy); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("AskProcessesBy: %v, want ErrTreeRevoked", err)
	}
	if got, err := q.List(DefaultTeam, Filter{Kind: KindFolder}, 10); err != nil || len(got) != 0 {
		t.Errorf("jobs of kind %s after refused create: %d (err=%v), want 0", KindFolder, len(got), err)
	}
	for _, tc := range []struct {
		kind string
		id   string
	}{
		{KindHome, oldHomeID},
		{KindProcesses, oldProcsID},
	} {
		got, err := q.List(DefaultTeam, Filter{Kind: tc.kind}, 10)
		if err != nil || len(got) != 1 || got[0].ID != tc.id {
			t.Errorf("jobs of kind %s after refused create: %+v (err=%v), want intact old job %s", tc.kind, got, err, tc.id)
		}
	}
	// The turn that runs under the revoked key finishes, but it starts nothing
	// new.
	if _, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "ask"},
		Links{Chain: &Chain{Root: turnJob.Session, Depth: 1, By: turnJob.Turn}}); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("the running turn's ask: %v, want refused", err)
	}

	// Live caller (beside) still cleans up the old ended+cancelled jobs and creates new ones.
	liveBy := &By{Kind: "person", KeyID: beside.ID}
	if j, err := q.AskHomeBy(DefaultTeam, machine, liveBy); err != nil {
		t.Errorf("live AskHomeBy: %v", err)
	} else if got, err := q.List(DefaultTeam, Filter{Kind: KindHome}, 10); err != nil || len(got) != 1 || got[0].ID != j.ID {
		t.Errorf("home jobs after live AskHomeBy: %+v %v, want only new %s", got, err, j.ID)
	}
	if j, err := q.AskProcessesBy(DefaultTeam, machine, turnJob.Turn, liveBy); err != nil {
		t.Errorf("live AskProcessesBy: %v", err)
	} else if got, err := q.List(DefaultTeam, Filter{Kind: KindProcesses}, 10); err != nil || len(got) != 1 || got[0].ID != j.ID {
		t.Errorf("processes jobs after live AskProcessesBy: %+v %v, want only new %s", got, err, j.ID)
	}

	// A turn asks for a folder job with its agent's key: taken while that key
	// works, refused once it has ended though the turn runs on, and then nothing
	// is dropped or made (each kind's old job, ended and cancelled, stays).
	asks := treeJob(t, q, Links{KeyID: beside.ID})
	byTurn := &By{Kind: "agent", Session: asks.Session, Turn: asks.Turn}
	jobs := []struct {
		name, kind string
		ask        func() (Job, error)
	}{
		{"AskHomeBy", KindHome, func() (Job, error) { return q.AskHomeBy(DefaultTeam, machine, byTurn) }},
		{"AskProcessesBy", KindProcesses, func() (Job, error) { return q.AskProcessesBy(DefaultTeam, machine, turnJob.Turn, byTurn) }},
		{"RegisterFolder", KindFolder, func() (Job, error) {
			j, _, err := q.RegisterFolder(DefaultTeam, FolderRequest{Machine: machine, Paths: []string{"/tmp"}, By: byTurn})
			return j, err
		}},
	}
	idsOf := func(kind string) (out []string) {
		t.Helper()
		js, err := q.List(DefaultTeam, Filter{Kind: kind}, 10)
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range js {
			out = append(out, j.ID)
		}
		return out
	}
	for _, c := range jobs {
		j, err := c.ask()
		if err != nil {
			t.Fatalf("%s by a turn whose agent's key works: %v", c.name, err)
		}
		if _, err := q.Cancel(DefaultTeam, j.ID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := q.RevokeKey(DefaultTeam, turnJob.Spec.AgentKey); err != nil {
		t.Fatal(err)
	}
	for _, c := range jobs {
		before := idsOf(c.kind)
		_, err := c.ask()
		var ended *KeyEnded
		if !errors.As(err, &ended) || ended.ID != turnJob.Spec.AgentKey {
			t.Errorf("%s by a turn whose agent's key ended: %v, want it refused, naming %s", c.name, err, turnJob.Spec.AgentKey)
		}
		if after := idsOf(c.kind); !slices.Equal(before, after) {
			t.Errorf("%s refused: jobs %v, want %v as before", c.name, after, before)
		}
	}

	// Self-revoke of a live key still succeeds.
	if _, err := q.RevokeKeyBy(DefaultTeam, beside.ID, byRef(beside.ID), nil); err != nil {
		t.Errorf("live key self-revoke: %v", err)
	}
}

// A held message belongs to its agent's key and to the one that asked. Once either ended, its note is
// refused at its next use: the turn that claimed it is not offered it and claims
// it no more, and when that turn has ended without giving it to its model, the
// message is not taken: it ends revoked, its note given to nobody.
func TestAHeldNoteIsHeldToItsKeys(t *testing.T) {
	for _, agent := range []bool{false, true} {
		t.Run(fmt.Sprintf("agent %v", agent), func(t *testing.T) {
			q, _ := open(t)
			now := time.Unix(1_800_000_000, 0)
			k, err := q.CreateKey(DefaultTeam, "asks", policy.Spec{}, nil, "h-asks", now)
			if err != nil {
				t.Fatal(err)
			}
			a, at, r := running(t, q)
			belongs(t, q, a, k.ID)
			held := message(t, q, a.Session, steerSpec("", "and the docs"), Links{KeyID: k.ID, KeyName: k.Name})
			notes, err := q.AttemptNotes(r.ID, at.ID, at.Number)
			if err != nil || len(notes) != 1 {
				t.Fatalf("notes %+v %v, want the message's", notes, err)
			}
			claim(t, q, r, at, notes[0].ID)
			ends := k.ID
			if agent {
				ends = held.Spec.AgentKey
			}
			if _, err := q.RevokeKey(DefaultTeam, ends); err != nil {
				t.Fatal(err)
			}
			if got, err := q.AttemptNotes(r.ID, at.ID, at.Number); err != nil || len(got) != 0 {
				t.Errorf("notes offered after the revoke: %+v %v, want none", got, err)
			}
			if got := claim(t, q, r, at, notes[0].ID); len(got) != 0 {
				t.Errorf("notes claimed after the revoke: %v, want none", got)
			}
			if _, err := q.End(r.ID, at.ID, at.Number, firstEnd(a, Finish{Status: Finished})); err != nil {
				t.Fatal(err)
			}
			j, _, ok, err := q.Take(r.ID, lease, LaneInteractive)
			if err != nil || ok {
				t.Fatalf("a take after the turn ended: %s %v %v, want none", j.ID, ok, err)
			}
			if j := get(t, q, held.ID); j.State != Cancelled || j.Reason != ReasonRevoked {
				t.Errorf("the held message: %s %q, want cancelled, revoked", j.State, j.Reason)
			}
			var delivered, claimed sql.NullString
			if err := q.db.QueryRow(`SELECT delivered, claimed FROM notes WHERE id = ?`, notes[0].ID).Scan(&delivered, &claimed); err != nil || delivered.Valid || claimed.Valid {
				t.Errorf("the note: delivered %q claimed %q (%v), want neither", delivered.String, claimed.String, err)
			}
		})
	}
}

// A turn may send nothing more from its stop on, while its runner still runs it;
// one beside it may, and so may one that ended by itself.
func TestAStoppedTurnIsNotLive(t *testing.T) {
	q, _ := open(t)
	a, _, _ := running(t, q)
	b, _, _ := running(t, q)
	for _, j := range []Job{a, b} {
		if err := q.Live(DefaultTeam, j.Turn); err != nil {
			t.Fatalf("a running turn: %v", err)
		}
	}
	if _, err := q.Cancel(DefaultTeam, a.ID); err != nil {
		t.Fatal(err)
	}
	if j, err := q.Get(DefaultTeam, a.ID); err != nil || j.State != Running {
		t.Fatalf("the stopped turn: %+v %v", j, err)
	}
	if err := q.Live(DefaultTeam, a.Turn); !errors.Is(err, ErrTurnStopped) {
		t.Errorf("the stopped turn: %v", err)
	}
	if err := q.Live(DefaultTeam, b.Turn); err != nil {
		t.Errorf("the turn beside it: %v", err)
	}
}
