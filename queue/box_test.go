package queue

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
)

// unboxed is a turn of saved agent id in the folder as it is, that asks for no
// box.
func unboxed(id, folder string) Spec {
	return Spec{Harness: "claude", AgentID: "a_1", AgentMode: policy.Direct, AgentBox: policy.BoxNone, Folder: folder, Prompt: id}
}

// takeStart takes r's next job and starts it, and answers both.
func takeStart(t *testing.T, q *Queue, r Runner) (Job, error) {
	t.Helper()
	j, a, ok, err := q.Take(r.ID, lease, LaneInteractive)
	if err != nil || !ok {
		t.Fatalf("take: %v %v", ok, err)
	}
	_, _, err = q.Start(r.ID, a.ID, a.Number, lease)
	return j, err
}

// A turn that asks for no box starts while its agent's key allows it, as every
// key not narrowed does. Under a key that lost the line, itself or one above
// it, it never starts: the job ends failed with the line named, its attempt
// has no start, and the runner hears that it is no longer current.
func TestTheKeyDecidesATurnWithNoBox(t *testing.T) {
	for _, c := range []struct {
		name string
		spec policy.Spec
		line string // "" runs
	}{
		{"not narrowed", policy.Spec{}, ""},
		{"forbid delete", policy.Spec{Forbid: lines("delete")}, ""},
		{"forbid box", policy.Spec{Forbid: lines("box")}, "forbid box"},
		{"forbid box on none", policy.Spec{Forbid: []policy.Rule{{Action: "box", On: "Box::none"}}}, "forbid box on Box::none"},
		{"forbid permissions", policy.Spec{Forbid: lines("permissions")}, "forbid permissions"},
		{"forbid permissions but box", policy.Spec{Forbid: []policy.Rule{{Action: "permissions", Except: []string{"box"}}}}, ""},
		{"allow read", policy.Spec{Allow: lines("read")}, "no allow matches"},
		{"allow read and box", policy.Spec{Allow: append(lines("read"), policy.Rule{Action: "box", On: "Box::none"})}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			q, _ := open(t)
			r := runner(t, q, 5)
			key := agentKey(t, q, "a_1")
			// The line is read as the turn starts: narrowed after the ask holds.
			j := makeJob(t, q, unboxed("p", "/x"))
			setLines(t, q, key, 1, c.spec)
			taken, err := takeStart(t, q, r)
			if taken.ID != j.ID || taken.Spec.Wall != "" {
				t.Fatalf("took %s with wall %q, want %s with none", taken.ID, taken.Spec.Wall, j.ID)
			}
			got := get(t, q, j.ID)
			if c.line == "" {
				if err != nil || got.State != Running {
					t.Fatalf("start: %v, %s; want it running", err, got.State)
				}
				// A running turn keeps what it started with.
				setLines(t, q, key, 2, policy.Spec{Forbid: lines("box")})
				if got = get(t, q, j.ID); got.State != Running || got.CancelRequested {
					t.Errorf("narrowed while it runs: %s, cancel %v", got.State, got.CancelRequested)
				}
				return
			}
			if !errors.Is(err, ErrStale) {
				t.Errorf("start: %v, want ErrStale", err)
			}
			res, _ := ReadResult(got.Result)
			if strings.Contains(res.Refused, "key_") {
				t.Errorf("what is kept names the key: %s", res.Refused)
			}
			if got.State != Failed || got.Reason != ReasonNoBox || got.Ended == nil || !strings.Contains(res.Refused, "does not allow it: "+c.line+".") {
				t.Errorf("ended %s %q %q, want failed, with the line %s", got.State, got.Reason, res.Refused, c.line)
			}
			if len(got.Attempts) != 1 || got.Attempts[0].State != Failed || got.Attempts[0].Started != nil {
				t.Errorf("attempts %+v, want one that never started", got.Attempts)
			}
			// Its lane is free: the next turn in the folder is taken.
			setLines(t, q, key, 2, policy.Spec{})
			makeJob(t, q, unboxed("next", "/x"))
			if _, err := takeStart(t, q, r); err != nil {
				t.Errorf("the next turn: %v", err)
			}
		})
	}
}

// A turn in the box needs no line: under a key with none it runs, boxed, in the
// folder and in a copy, one whose agent asks for none in a copy too.
func TestTheBoxNeedsNoLine(t *testing.T) {
	q, _ := open(t)
	r := runner(t, q, 5)
	setLines(t, q, agentKey(t, q, "a_1"), 1, policy.Spec{Forbid: lines("box")})
	inFolder, inCopy := unboxed("a", "/a"), unboxed("b", "/b")
	inFolder.AgentBox, inCopy.Isolate = "", true
	for _, sp := range []Spec{inFolder, inCopy} {
		makeJob(t, q, sp)
		if j, err := takeStart(t, q, r); err != nil || j.Spec.Wall != WallCopy {
			t.Errorf("%s: wall %q, %v; want it started in the Copy wall", sp.Folder, j.Spec.Wall, err)
		}
	}
}

// A command runs in its caller's box and acts with its caller's key, whatever way
// it was asked for and whatever the caller of this package put in its spec; so
// does what it asks for in turn. An agent of box: asker runs in the same box, on
// its own key.
func TestACommandTakesItsCallersBoxAndKey(t *testing.T) {
	q, _ := open(t)
	saveAgents(t, q, "a_open", "a_boxed", "a_copied")
	of := func(by string) Links { return Links{Chain: &Chain{Root: "s_r", Depth: 1, By: by}} }
	turn := func(agent string, change func(*Spec)) string {
		sp := unboxed(agent, "/"+agent)
		sp.AgentID = ids.AgentID(agent)
		change(&sp)
		return makeJob(t, q, sp).Turn
	}
	open := turn("a_open", func(*Spec) {})
	boxed := turn("a_boxed", func(sp *Spec) { sp.AgentBox = "" })
	copied := turn("a_copied", func(sp *Spec) { sp.Isolate = true })
	person, err := q.CreateKey(DefaultTeam, "mine", policy.Spec{}, nil, "h-mine", q.now())
	if err != nil {
		t.Fatal(err)
	}
	root, err := rootOf(q.db, DefaultTeam)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		links Links
		wall  string
		key   string
	}{
		{"the person's, with no key", Links{}, "", root},
		{"the person's, with an API key", Links{KeyID: person.ID}, "", person.ID},
		{"asked by one with no box", of(open), "", agentKey(t, q, "a_open")},
		{"asked by one in the box", of(boxed), WallCopy, agentKey(t, q, "a_boxed")},
		{"asked by one in a copy", of(copied), WallCopy, agentKey(t, q, "a_copied")},
		{"asked by one in the box, whose tree a person's key began", Links{KeyID: person.ID, Chain: of(boxed).Chain}, WallCopy, agentKey(t, q, "a_boxed")},
		{"by an on of one in the box", Links{MadeBy: boxed}, WallCopy, agentKey(t, q, "a_boxed")},
		{"by an on of one with no box", Links{MadeBy: open}, "", agentKey(t, q, "a_open")},
		{"by an on of an API key", Links{MadeBy: person.ID}, "", person.ID},
	} {
		// In a new session and as a follow-up in one that has turns.
		for _, session := range []string{"", "s_follow"} {
			j, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "shell", Folder: "/x", Prompt: "ls", AgentBox: "none", AgentKey: root, Session: ids.SessionID(session)}, c.links)
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if j.Spec.Wall != c.wall || j.Spec.AgentKey != c.key {
				t.Errorf("%s: wall %q with key %s, want %q with %s", c.name, j.Spec.Wall, j.Spec.AgentKey, c.wall, c.key)
			}
			next, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "shell", Folder: "/x", Prompt: "ls"}, of(j.Turn))
			if err != nil || next.Spec.Wall != c.wall || next.Spec.AgentKey != c.key {
				t.Errorf("%s: the command it asks for has wall %q and key %s, %v; want %q and %s", c.name, next.Spec.Wall, next.Spec.AgentKey, err, c.wall, c.key)
			}
			asked, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: policy.BoxAsker, Folder: "/x", Prompt: "hi", Session: ids.SessionID(session)}, c.links)
			if err != nil || asked.Spec.Wall != c.wall || asked.Spec.AgentKey != agentKey(t, q, "claude") {
				t.Errorf("%s: an agent of box asker has wall %q, %v; want %q, on its own key", c.name, asked.Spec.Wall, err, c.wall)
			}
		}
	}
	// A caller nobody knows has no key to lend, so there is no command.
	if _, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "shell", Folder: "/x", Prompt: "ls"}, of("t_gone")); !errors.Is(err, ErrNoAgentKey) {
		t.Errorf("a command of a turn nobody knows: %v, want ErrNoAgentKey", err)
	}
}

// A command can do nothing its caller's key could not. Where that key does not
// allow running with no box, the command is in it, a person's too; the lines it
// runs with are that key's; and once that key ends, one that waits never starts.
func TestACommandDoesNoMoreThanItsCallersKey(t *testing.T) {
	for _, asks := range []string{"a turn", "an API key"} {
		t.Run(asks, func(t *testing.T) {
			q, _ := open(t)
			r := runner(t, q, 5)
			key := agentKey(t, q, "a_1")
			links, lane := Links{Chain: &Chain{Root: "s_r", Depth: 1}}, LaneDelegated
			if asks == "a turn" {
				asker := makeJob(t, q, unboxed("asker", "/a"))
				if _, err := takeStart(t, q, r); err != nil {
					t.Fatal(err)
				}
				links.Chain.By = asker.Turn
			} else {
				k, err := q.CreateKey(DefaultTeam, "mine", policy.Spec{}, nil, "h-mine", q.now())
				if err != nil {
					t.Fatal(err)
				}
				key, links, lane = k.ID, Links{KeyID: k.ID}, LaneInteractive
			}
			start := func() (Job, error) {
				j, a, ok, err := q.Take(r.ID, lease, lane)
				if err != nil || !ok {
					t.Fatalf("take: %v %v", ok, err)
				}
				_, _, err = q.Start(r.ID, a.ID, a.Number, lease)
				return j, err
			}
			command := func(folder string) Job {
				j, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "shell", Folder: folder, Prompt: "ls"}, links)
				if err != nil {
					t.Fatal(err)
				}
				return j
			}
			waits := command("/w")
			if waits.Spec.Wall != "" {
				t.Fatalf("under a key that allows it: wall %q, want none", waits.Spec.Wall)
			}
			setLines(t, q, key, 1, policy.Spec{Forbid: lines("box")})
			// The one asked for before is refused as it starts, and says whose key.
			if _, err := start(); !errors.Is(err, ErrStale) {
				t.Errorf("start: %v, want ErrStale", err)
			}
			got := get(t, q, waits.ID)
			if res, _ := ReadResult(got.Result); got.State != Failed || got.Reason != ReasonNoBox || strings.Contains(res.Refused, key) || !strings.Contains(res.Refused, "caller's") {
				t.Errorf("ended %s %q %q, want failed, saying whose key, by no name", got.State, got.Reason, res.Refused)
			}
			// The next one is in the box, and runs.
			command("/b")
			j, err := start()
			if err != nil || j.Spec.Wall != WallCopy {
				t.Fatalf("under a key that forbids it: wall %q, %v; want it run in the box", j.Spec.Wall, err)
			}
			var pinned string
			if err := q.db.QueryRow(`SELECT lines FROM attempts WHERE job = ?`, j.ID).Scan(&pinned); err != nil || !strings.Contains(pinned, key) || !strings.Contains(pinned, `"box"`) {
				t.Errorf("the command runs with the lines %s (%v), want those of %s", pinned, err, key)
			}
			last := command("/l")
			if _, err := q.RevokeKey(DefaultTeam, key); err != nil {
				t.Fatal(err)
			}
			if j, _, ok, err := q.Take(r.ID, lease, lane); err != nil || ok {
				t.Errorf("took %s %v after its caller's key ended", j.ID, err)
			}
			if got := get(t, q, last.ID); got.State != Cancelled {
				t.Errorf("the command that waited is %s, want canceled", got.State)
			}
		})
	}
}

// The take reads the wall in SQL, by the same rule as WallOf. A scratch's
// mark is the job's own until its row is made (scratchBoxed): a turn in a
// scratch asked for with scratch own, whose agent does not ask for no box.
func TestWallOfInSQL(t *testing.T) {
	q, _ := open(t)
	for _, kind := range []string{KindTurn, KindRemove} {
		for _, place := range []Spec{{Folder: "/x"}, {Folder: "/x", Isolate: true}, {RepoRef: "fld_0123456789abcdef"},
			{Scratch: "s_1", Workspace: "s_1"}, {Scratch: "s_1", Workspace: "s_1", ScratchOwn: true}} {
			for _, box := range []string{"", "none", "None", "other"} {
				sp := place
				sp.AgentBox = box
				b, _ := json.Marshal(sp)
				var wall string
				var inPlace, boxed bool
				if err := q.db.QueryRow(`SELECT `+wallOf+`, `+boxInPlace+`, `+scratchBoxed("j")+` FROM (SELECT ? AS kind, ? AS spec, '' AS session, ? AS team) j`,
					kind, string(b), DefaultTeam).Scan(&wall, &inPlace, &boxed); err != nil {
					t.Fatal(err)
				}
				if want := kind == KindTurn && sp.ScratchOwn && box != "none"; boxed != want {
					t.Errorf("%s %s: SQL says boxed %v, want %v", kind, b, boxed, want)
				}
				sp.ScratchBoxed = boxed
				want := WallOf(kind, sp)
				// In place is in the box and in no copy: a scratch is no copy.
				inCopy := sp.Isolate || sp.Repo != "" || sp.RepoRef != ""
				if wall != want || inPlace != (want != "" && !inCopy) {
					t.Errorf("%s %s: SQL says wall %q, in place %v; WallOf says %q", kind, b, wall, inPlace, want)
				}
			}
		}
	}
}

// A runner of an older build runs every turn in the folder as it is with no
// wall, so it is never handed one that has the box, not even to refuse it. It
// takes the turns it runs rightly: one with no box, and one in a copy. A runner
// of this build that can build no wall takes the boxed one, and refuses it.
func TestAnOlderRunnerGetsNoBoxedTurnInTheFolder(t *testing.T) {
	q, _ := open(t)
	old := capsRunner(t, q, nil, &Capabilities{Machine: conA, Wall: &WallReport{Engine: "srt", Levels: []string{WallCopy, "sandbox"}}})
	boxed := unboxed("boxed", "/boxed")
	boxed.AgentBox = ""
	waits := makeJob(t, q, boxed)
	copied := unboxed("copy", "/copy")
	copied.Isolate = true
	for _, sp := range []Spec{unboxed("none", "/none"), copied} {
		want := makeJob(t, q, sp)
		if j, _, ok, err := q.Take(old.ID, lease, LaneInteractive); err != nil || !ok || j.ID != want.ID {
			t.Fatalf("the older runner took %q %v %v, want the %s turn", j.ID, ok, err, sp.Prompt)
		}
	}
	if j, _, ok, _ := q.Take(old.ID, lease, LaneInteractive); ok {
		t.Fatalf("the older runner took %s, a boxed turn in the folder", j.Spec.Prompt)
	}
	// The older one lists the level, and still does not stand in the way.
	broken := capsRunner(t, q, nil, &Capabilities{Machine: conB, Wall: &WallReport{Engine: "srt", Problem: "x", InPlace: true}})
	if j, _, ok, err := q.Take(broken.ID, lease, LaneInteractive); err != nil || !ok || j.ID != waits.ID || j.Spec.Wall != WallCopy {
		t.Fatalf("this build's runner with no wall took %q %v %v, want the boxed turn, to refuse it", j.ID, ok, err)
	}
}
