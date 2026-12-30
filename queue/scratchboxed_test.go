package queue

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
)

// boxedCaps are a runner's that makes scratch and has the wall.
func boxedCaps(machine string) *Capabilities {
	return &Capabilities{Machine: machine, Scratch: true,
		Wall: &WallReport{Engine: "srt", Levels: []string{WallCopy}, InPlace: true}}
}

// ownTurn is a turn of session in owner's scratch, which was asked for with
// scratch own, by an agent that asks for box.
func ownTurn(session, owner, box string) Spec {
	sp := scratchTurn(session, owner)
	sp.ScratchOwn, sp.AgentBox = true, box
	return sp
}

// markOf is the mark owner's scratch's row holds, and whether it has one.
func markOf(t *testing.T, q *Queue, owner string) (boxed, made bool) {
	t.Helper()
	err := q.db.QueryRow(`SELECT boxed FROM copies WHERE id = ? AND kind = ?`, owner, WorkspaceScratch).Scan(&boxed)
	if err == nil {
		return boxed, true
	}
	if !strings.Contains(err.Error(), "no rows") {
		t.Fatal(err)
	}
	return false, false
}

// startNext takes r's next job and starts it, and answers the job as taken
// and the start's error.
func startInScratch(t *testing.T, q *Queue, r Runner) (Job, Attempt, error) {
	t.Helper()
	j, a := take(t, q, r)
	_, _, err := q.Start(r.ID, a.ID, a.Number, lease)
	return j, a, err
}

// refusedFor says job id ended failed for the box, and its words name scratch
// own as the way on.
func refusedFor(t *testing.T, q *Queue, id string) {
	t.Helper()
	got := get(t, q, id)
	res, _ := ReadResult(got.Result)
	if got.State != Failed || got.Reason != ReasonNoBox || !strings.Contains(res.Refused, "scratch: own") {
		t.Errorf("job %s ended %s %q %q, want failed for the box, naming scratch: own", id, got.State, got.Reason, res.Refused)
	}
}

// A scratch asked for with scratch own whose first agent runs in the box is
// boxed from that first start, and stays so: its next turn, a continuation, a
// person's command that asks for no box, and a turn after the session was
// archived all run in the box, each read with the mark. An agent changed to
// box: none since is refused, never put in the box in its place, and so is
// the run_command of an older build, which runs with no box.
func TestAScratchBoxedFirstStaysBoxed(t *testing.T) {
	q, _ := open(t)
	r := capsRunner(t, q, nil, boxedCaps(conA))
	first := makeJob(t, q, ownTurn("s1", "s1", ""))
	j, a, err := startInScratch(t, q, r)
	if err != nil || j.ID != first.ID || !j.Spec.ScratchBoxed || j.Spec.Wall != WallCopy {
		t.Fatalf("the first turn: %s boxed %v wall %q %v, want %s boxed in the Copy wall", j.ID, j.Spec.ScratchBoxed, j.Spec.Wall, err, first.ID)
	}
	if boxed, made := markOf(t, q, "s1"); !made || !boxed {
		t.Fatalf("the scratch's row: boxed %v made %v, want boxed", boxed, made)
	}
	endTurn(t, q, r, a, Finish{Status: Finished, Session: "s1"})

	// The next turn, and one that continues the first, need no scratch own of
	// their own: the row says it.
	next := scratchTurn("s1", "s1")
	next.Prompt = "next"
	cont := scratchTurn("s1", "s1")
	cont.Prompt = "go on"
	for _, c := range []struct {
		name  string
		spec  Spec
		links Links
	}{{"the next turn", next, Links{}}, {"a continuation", cont, Links{ContinuesTurn: first.Turn}}} {
		made, _, err := q.Create(DefaultTeam, KindTurn, "", c.spec, c.links)
		if err != nil {
			t.Fatal(err)
		}
		j, a, err := startInScratch(t, q, r)
		if err != nil || j.ID != made.ID || !j.Spec.ScratchBoxed || j.Spec.Wall != WallCopy {
			t.Fatalf("%s: %s boxed %v wall %q %v, want it in the box", c.name, j.ID, j.Spec.ScratchBoxed, j.Spec.Wall, err)
		}
		endTurn(t, q, r, a, Finish{Status: Finished, Session: "s1"})
	}

	// A person's command asks for no box as the person runs: here it runs in
	// the box.
	root := testRoot(t, q).ID
	cmd, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "shell", Prompt: "git status", AgentBox: policy.BoxNone, AgentKey: root,
		Session: "s1", Workspace: "s1", Scratch: "s1"}, Links{})
	if err != nil {
		t.Fatal(err)
	}
	j, a, err = startInScratch(t, q, r)
	if err != nil || j.ID != cmd.ID || NoBox(j.Kind, j.Spec) || j.Spec.Wall != WallCopy {
		t.Fatalf("the person's command: %s no box %v wall %q %v, want it in the box", j.ID, NoBox(j.Kind, j.Spec), j.Spec.Wall, err)
	}
	endTurn(t, q, r, a, Finish{Status: Finished, Session: "s1"})

	// The agent was changed to box: none: its turn is refused at its start.
	none := makeJob(t, q, func() Spec { sp := scratchTurn("s1", "s1"); sp.AgentBox = policy.BoxNone; return sp }())
	if _, _, err := startInScratch(t, q, r); !errors.Is(err, ErrStale) {
		t.Fatalf("an agent of box: none started in a boxed scratch: %v", err)
	}
	refusedFor(t, q, none.ID)

	// An exec job (run_command before 0.7) runs with no box: refused there.
	ex := commandIn(t, q, "s1", "s1", first.Turn, "make")
	if _, _, err := startInScratch(t, q, r); !errors.Is(err, ErrStale) {
		t.Fatalf("an exec job started in a boxed scratch: %v", err)
	}
	refusedFor(t, q, ex.ID)

	// Archived: the scratch goes, its mark stays with its row.
	if _, _, err := q.QueueRemoval(DefaultTeam, Removal{Event: "ev_1", Seq: 1, Why: "archived", Session: "s1", Workspace: "s1", Scratch: "s1"}, ""); err != nil {
		t.Fatal(err)
	}
	rj, ra, err := startInScratch(t, q, r)
	if err != nil || rj.Kind != KindRemove {
		t.Fatalf("the removal: %s %s %v", rj.ID, rj.Kind, err)
	}
	endTurn(t, q, r, ra, Finish{Status: Finished})
	if boxed, made := markOf(t, q, "s1"); !made || !boxed {
		t.Fatalf("after the archive the scratch's row: boxed %v made %v, want boxed", boxed, made)
	}
	again := scratchTurn("s1", "s1")
	again.Prompt = "after"
	if j := makeJob(t, q, again); !get(t, q, j.ID).Spec.ScratchBoxed {
		t.Errorf("a turn after the archive is not in the boxed scratch")
	}
}

// A scratch whose first agent runs with no box is not boxed, though it was
// asked for with scratch own, and never becomes so: its next agent's turn in
// the box, and a person's command with no box, run as they do today. So does a
// scratch asked for without scratch own, whatever its first agent.
func TestAScratchUnboxedFirstStaysAsToday(t *testing.T) {
	for _, c := range []struct {
		name  string
		first Spec
	}{
		{"scratch own, box: none first", ownTurn("s1", "s1", policy.BoxNone)},
		{"no scratch own, boxed first", scratchTurn("s1", "s1")},
	} {
		t.Run(c.name, func(t *testing.T) {
			q, _ := open(t)
			r := capsRunner(t, q, nil, boxedCaps(conA))
			makeJob(t, q, c.first)
			j, a, err := startInScratch(t, q, r)
			if err != nil || j.Spec.ScratchBoxed {
				t.Fatalf("the first turn: boxed %v %v, want unboxed", j.Spec.ScratchBoxed, err)
			}
			if boxed, made := markOf(t, q, "s1"); !made || boxed {
				t.Fatalf("the scratch's row: boxed %v made %v, want unboxed", boxed, made)
			}
			endTurn(t, q, r, a, Finish{Status: Finished, Session: "s1"})
			for _, sp := range []Spec{ownTurn("s1", "s1", ""), {Harness: "shell", Prompt: "ls", AgentBox: policy.BoxNone, AgentKey: testRoot(t, q).ID, Session: "s1", Workspace: "s1", Scratch: "s1"}} {
				made, _, err := q.Create(DefaultTeam, KindTurn, "", sp, Links{})
				if err != nil {
					t.Fatal(err)
				}
				j, a, err := startInScratch(t, q, r)
				if err != nil || j.ID != made.ID || j.Spec.ScratchBoxed || j.Spec.Wall != WallOf(KindTurn, sp) {
					t.Fatalf("%s: boxed %v wall %q %v, want as today (%q)", sp.Harness, j.Spec.ScratchBoxed, j.Spec.Wall, err, WallOf(KindTurn, sp))
				}
				endTurn(t, q, r, a, Finish{Status: Finished, Session: "s1"})
			}
		})
	}
}

// One function decides what each kind of job does in a boxed scratch
// (scratchRefusal): a turn runs in the box, a removal starts no process, and
// every other kind is refused, naming scratch own. A kind added later is
// refused until it is decided here.
func TestEveryKindInABoxedScratch(t *testing.T) {
	kinds := []string{KindTurn, KindFolder, KindHome, KindProcesses, KindExec, KindRemove}
	runs := map[string]bool{KindTurn: true, KindRemove: true}
	for _, kind := range kinds {
		sp := Spec{Scratch: "s1", Workspace: "s1", ScratchBoxed: true, Harness: "claude"}
		why := scratchRefusal(kind, sp)
		if runs[kind] != (why == "") {
			t.Errorf("%s in a boxed scratch: refused %q", kind, why)
		}
		if why != "" && !strings.Contains(why, "scratch: own") {
			t.Errorf("%s: the refusal does not name scratch: own: %q", kind, why)
		}
		if kind == KindTurn && WallOf(kind, sp) != WallCopy {
			t.Errorf("a turn in a boxed scratch runs in wall %q", WallOf(kind, sp))
		}
		sp.ScratchBoxed = false
		if why := scratchRefusal(kind, sp); why != "" {
			t.Errorf("%s in an unmarked scratch: refused %q", kind, why)
		}
	}
	// A turn: an agent of box: none is refused, a command is put in the box.
	agent := Spec{Scratch: "s1", ScratchBoxed: true, Harness: "claude", AgentBox: policy.BoxNone}
	if scratchRefusal(KindTurn, agent) == "" || NoBox(KindTurn, agent) {
		t.Errorf("an agent of box: none in a boxed scratch is not refused")
	}
	command := Spec{Scratch: "s1", ScratchBoxed: true, Harness: "shell", AgentBox: policy.BoxNone}
	if scratchRefusal(KindTurn, command) != "" || NoBox(KindTurn, command) || WallOf(KindTurn, command) != WallCopy {
		t.Errorf("a command in a boxed scratch does not run in the box")
	}
}

// The mark is control's: a caller's spec that says scratch_boxed or
// scratch_own is not part of what it asked.
func TestTheMarkIsNoPartOfTheAsk(t *testing.T) {
	sp := Spec{Harness: "claude", Session: ids.SessionID("s1"), Prompt: "p"}
	marked := sp
	marked.ScratchOwn, marked.ScratchBoxed = true, true
	a, _ := json.Marshal(sp.asked())
	b, _ := json.Marshal(marked.asked())
	if string(a) != string(b) {
		t.Errorf("the ask's hash changes with the mark:\n%s\n%s", a, b)
	}
}
