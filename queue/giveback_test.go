package queue

import (
	"errors"
	"testing"
	"time"
)

// A claim given back (GiveBack: control could not hand it over) is queued
// again at once, with no clock moved, and the next take runs the job under a
// new attempt; the one given back can never start, so the job runs once. A
// started attempt is never given back. (2026-12-23: the claim was kept, and
// the job waited out its lease.)
func TestGiveBackQueuesAnUnstartedClaimAtOnce(t *testing.T) {
	q, _ := open(t)
	r := runner(t, q, 1)
	j := job(t, q, "")
	const lease = 30 * time.Second
	_, a, ok, err := q.Take(r.ID, lease, LaneInteractive)
	if err != nil || !ok {
		t.Fatalf("take: %v %v", ok, err)
	}
	if err := q.GiveBack(r.ID, a.ID, a.Number); err != nil {
		t.Fatal(err)
	}
	if got, err := q.Get(DefaultTeam, j.ID); err != nil || got.State != Queued || got.Attempt != "" {
		t.Fatalf("after the give-back: %+v %v; want queued, no attempt", got, err)
	}
	if _, _, err := q.Start(r.ID, a.ID, a.Number, lease); err == nil {
		t.Fatal("the claim given back started")
	}
	_, b, ok, err := q.Take(r.ID, lease, LaneInteractive)
	if err != nil || !ok || b.Number != a.Number+1 {
		t.Fatalf("take again: %+v %v %v; want attempt %d", b, ok, err, a.Number+1)
	}
	// Started: never given back.
	if _, _, err := q.Start(r.ID, b.ID, b.Number, lease); err != nil {
		t.Fatal(err)
	}
	if err := q.GiveBack(r.ID, b.ID, b.Number); err != nil {
		t.Fatal(err)
	}
	if got, err := q.Get(DefaultTeam, j.ID); err != nil || got.State != Running || got.Attempt != b.ID {
		t.Fatalf("a started attempt after a give-back: %+v %v; want it running", got, err)
	}
	// Another runner's, or one not current, is left as it is.
	if err := q.GiveBack("run_other", b.ID, b.Number); err == nil || !errors.Is(err, ErrNotFound) {
		t.Fatalf("another runner's give-back: %v, want ErrNotFound", err)
	}
}
