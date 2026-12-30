package queue

import (
	"database/sql"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/policy"
)

// byRef is caller ref, a key's or a turn's id, nothing else having caused what it asks
// for; nil for "".
func byRef(ref string) *By {
	switch {
	case ref == "":
		return nil
	case isKey(ref):
		return PersonBy(Cause{}, ref, "", "")
	}
	return AgentBy(Cause{}, "", ref, "")
}

// makesWork is SQL that writes a job, an on or what they carry.
var makesWork = regexp.MustCompile(`(?i)\b(INSERT|REPLACE)\b[^;]*\bINTO\s+(jobs|ons|carries)\b`)

// causeMakers are the functions that make a Cause outside the queue, all of
// api/authority.go: a caller's, a run's and a timer's.
var causeMakers = map[string]bool{"cause": true, "runCause": true, "timerCause": true}

// unruled are the places in f that make work and do not go through the one
// function that says what it carries:
//
//   - SQL that writes a job or an on, handed to anything but makeWork;
//   - outside the queue, a Cause made anywhere but in causeMakers, and a Maker, a
//     By or a RunResult not made by its constructor or lacking its Maker. The
//     compiler refuses to set what they carry, or to take it off;
//   - an answer of RunsFor that is dropped: one kept in a variable is used, or the
//     compiler refuses it;
//   - the start of a run made anywhere but in startsRun, and there without the
//     answer of RunsFor as its Runs, which nothing else sets (an append takes none off),
//     asked with the run's own keys added to its Cause;
//   - runs without the keys they belong to, in a Cause.
func unruled(f *ast.File, inQueue bool) (bad []ast.Node) {
	callee := func(e ast.Expr) string {
		c, is := e.(*ast.CallExpr)
		if !is {
			return ""
		}
		switch f := c.Fun.(type) {
		case *ast.Ident:
			return f.Name
		case *ast.SelectorExpr:
			return f.Sel.Name
		}
		return ""
	}
	field := func(e ast.Expr) string {
		if s, is := e.(*ast.SelectorExpr); is {
			return s.Sel.Name
		}
		return ""
	}
	// ofQueue is the queue's type e names, outside the queue.
	ofQueue := func(e ast.Expr) string {
		s, is := e.(*ast.SelectorExpr)
		if !is || inQueue {
			return ""
		}
		if p, is := s.X.(*ast.Ident); !is || p.Name != "queue" {
			return ""
		}
		return s.Sel.Name
	}
	carries := func(name string) bool { return name == "Maker" || name == "By" || name == "Cause" }
	for _, d := range f.Decls {
		in := ""
		if fn, is := d.(*ast.FuncDecl); is {
			in = fn.Name.Name
		}
		ok, asked, keyed := map[ast.Node]bool{}, false, false
		ast.Inspect(d, func(n ast.Node) bool {
			flag := func(when bool) {
				if when {
					bad = append(bad, n)
				}
			}
			switch n := n.(type) {
			case *ast.CallExpr:
				switch callee(n) {
				case "makeWork":
					for _, a := range n.Args {
						ok[a] = true
					}
				case "RunsFor":
					flag(!ok[n])
				case "new":
					flag(len(n.Args) == 1 && carries(ofQueue(n.Args[0])))
				}
			case *ast.BasicLit:
				own := inQueue && in == "makeWork"
				flag(n.Kind == token.STRING && makesWork.MatchString(n.Value) && !ok[n] && !own)
			case *ast.AssignStmt:
				for i, l := range n.Lhs {
					set := field(l)
					if len(n.Rhs) == 1 && i == 0 && callee(n.Rhs[0]) == "RunsFor" {
						id, _ := l.(*ast.Ident)
						ok[n.Rhs[0]] = id == nil || id.Name != "_"
						if set == "Runs" {
							asked = keyed
							// Its via is the answer's too.
							flag(len(n.Lhs) < 2 || field(n.Lhs[1]) != "Via")
							continue
						}
					}
					if set == "Via" && len(n.Rhs) == 1 && callee(n.Rhs[0]) == "RunsFor" {
						continue
					}
					added := len(n.Rhs) == len(n.Lhs) && callee(n.Rhs[i]) == "append"
					flag((set == "Runs" || set == "Via" || set == "Owners") && !inQueue && !added)
					keyed = keyed || set == "Owners" && added
					if set == "Kind" && i < len(n.Rhs) && field(n.Rhs[i]) == "AutomationRunStarted" {
						flag(in != "startsRun" || !asked)
					}
				}
			case *ast.ValueSpec:
				flag(carries(ofQueue(n.Type)))
			case *ast.CompositeLit:
				has := map[string]bool{}
				for _, e := range n.Elts {
					if kv, is := e.(*ast.KeyValueExpr); is {
						k, _ := kv.Key.(*ast.Ident)
						if k != nil {
							has[k.Name] = true
							flag(k.Name == "Kind" && field(kv.Value) == "AutomationRunStarted")
						}
					}
				}
				flag(field(n.Type) == "Automation" && (has["Runs"] || has["Via"]))
				switch t := ofQueue(n.Type); t {
				case "Maker", "By":
					flag(true)
				case "Cause":
					flag(!causeMakers[in] || len(has) == 0 || has["Runs"] != has["Owners"])
				case "RunResult", "WatchOnRequest", "Delivery":
					flag(!has["Maker"])
				}
			}
			return true
		})
	}
	return bad
}

// Every place that makes work asks the one function what it carries, so a new
// way to start work cannot forget the runs it is below, nor the keys they belong to.
func TestAllWorkCarriesItsRuns(t *testing.T) {
	t.Parallel()
	fset, wrote := token.NewFileSet(), 0
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n != ".." && (strings.HasPrefix(n, "_") || strings.HasPrefix(n, ".") || n == "testdata" || n == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if l, is := n.(*ast.BasicLit); is && makesWork.MatchString(l.Value) {
				wrote++
			}
			return true
		})
		for _, n := range unruled(f, filepath.Dir(path) == filepath.Join("..", "queue")) {
			t.Errorf("%s makes work that does not say which runs it is below, or which keys they belong to; see queue/carries.go", fset.Position(n.Pos()))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if wrote < 8 {
		t.Errorf("found %d writes of work, so the test no longer sees them", wrote)
	}
}

// The test above sees each way to forget.
func TestAllWorkCarriesItsRunsSeesEach(t *testing.T) {
	t.Parallel()
	const start = "func startsRun() { c.Owners = append(c.Owners, k...); of.Runs, of.Via, err = q.RunsFor(t, c); e.Kind = event.AutomationRunStarted }"
	for src, want := range map[string]int{
		"func f() { tx.Exec(`INSERT INTO jobs(id) VALUES(?)`) }":                 1,
		"func f() { tx.Exec(`INSERT OR IGNORE INTO ons(id) VALUES(?)`) }":        1,
		"const q = `INSERT INTO ons (id) VALUES(?)`":                             1,
		"func f() { makeWork(tx, id, below, `INSERT INTO jobs(id) VALUES(?)`) }": 0,
		"func f() { tx.Exec(`INSERT INTO on_fires(id) VALUES(?)`) }":             0,
		// The three the last review found: a Maker made empty and filled later, one
		// whose Runs are nil, and an answer of RunsFor that is dropped.
		"func f() { m := queue.Maker{}; m.Turn = x }":                                                      1,
		"func f() { var m queue.Maker; m.Turn = x }":                                                       1,
		"func f() { m := new(queue.Maker) }":                                                               1,
		"func f() { g(queue.Maker{Turn: x}) }":                                                             1,
		"func f() { g(&queue.By{Kind: x}) }":                                                               1,
		"func startsRun() { of.Runs, of.Via, err = q.RunsFor(t, c); e.Kind = event.AutomationRunStarted }": 1,
		"func startsRun() { of.Runs, of.Via, err = q.RunsFor(t, c); c.Owners = append(c.Owners, k...); e.Kind = event.AutomationRunStarted }": 1,
		"func startsRun() { c.Owners = nil; of.Runs, of.Via, err = q.RunsFor(t, c); e.Kind = event.AutomationRunStarted }":                    2,
		"func f() { of.Runs = nil }":                                1,
		"func f() { of.Via = nil }":                                 1,
		"func f() { of := event.Automation{Via: n} }":               1,
		"func f() { tx.Exec(`INSERT INTO carries(id) VALUES(?)`) }": 1,
		"func startsRun() { c.Owners = append(c.Owners, k...); of.Runs, _, err = q.RunsFor(t, c); e.Kind = event.AutomationRunStarted }": 1,
		"func f() { g(queue.MakerOf(queue.Cause{Via: v}, s, t, k)) }":                                                                    1,
		"func f() { of := event.Automation{Runs: n} }":                                                                                   1,
		"func f() { _, _, err = q.RunsFor(t, c) }":                                                                                       1,
		"func f() { q.RunsFor(t, c) }":                                                                                                   1,
		"func f() { runs, via, err := q.RunsFor(t, c) }":                                                                                 0,
		start: 0,
		"func f() { of.Runs, of.Via, err = q.RunsFor(t, c); e.Kind = event.AutomationRunStarted }":    1,
		"func startsRun() { e.Kind = event.AutomationRunStarted }":                                    1,
		"func startsRun() { runs, via, err := q.RunsFor(t, c); e.Kind = event.AutomationRunStarted }": 1,
		"func f() { put(event.Event{Kind: event.AutomationRunStarted}) }":                             1,
		"func f() { g(queue.MakerOf(c.cause(), s, t, k)) }":                                           0,
		"func f() { g(queue.MakerOf(queue.Cause{}, s, t, k)) }":                                       1,
		"func f() { g(queue.MakerOf(queue.Cause{Runs: r}, s, t, k)) }":                                1,
		"func f() { var c queue.Cause; g(queue.MakerOf(c, s, t, k)) }":                                1,
		"func cause() queue.Cause { return queue.Cause{Runs: r, Owners: k} }":                         0,
		"func cause() queue.Cause { return queue.Cause{Runs: r} }":                                    1,
		"func cause() queue.Cause { return queue.Cause{} }":                                           1,
		"func f() { g(queue.RunResult{Run: r}) }":                                                     1,
		"func f() { g(queue.RunResult{Run: r, Maker: queue.MakerOf(runCause(of), s, t, k)}) }":        0,
	} {
		f, err := parser.ParseFile(token.NewFileSet(), "x.go", "package x\n"+src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := len(unruled(f, false)); got != want {
			t.Errorf("%s: %d found, want %d", src, got, want)
		}
	}
	if _, err := makeWork(nil, "job_x", carried{}, ""); !errors.Is(err, errNoCause) {
		t.Errorf("work with no cause read: %v", err)
	}
}

// Work of a run and other work never mix in one turn, whichever came first: a
// message is a note only for a turn of the same runs.
func TestAMessageOfAnotherRunIsATurnOfItsOwn(t *testing.T) {
	for _, c := range []struct {
		name          string
		turn, message []string
		note          bool
	}{
		{"both the person's", nil, nil, true},
		{"both one run's", []string{"ar_1"}, []string{"ar_1"}, true},
		{"a run's to the person's turn", nil, []string{"ar_1"}, false},
		{"the person's to a run's turn", []string{"ar_1"}, nil, false},
		{"another run's", []string{"ar_1"}, []string{"ar_2"}, false},
		{"a run's below it", []string{"ar_1"}, []string{"ar_1", "ar_2"}, false},
	} {
		x := newRunRig(t)
		r := runner(t, x.q, 1)
		busy := message(t, x.q, "", steerSpec("", "build it"), Links{From: Cause{Runs: c.turn}})
		at := x.begin(r, busy)
		m := message(t, x.q, busy.Session, steerSpec("", "and the docs"), Links{From: Cause{Runs: c.message}})
		if (m.Links.Steer == SteerOffered) != c.note {
			t.Errorf("%s: steer %q", c.name, m.Links.Steer)
		}
		// A turn of the message's runs waits too, so its note is written, and
		// still never the working turn's.
		message(t, x.q, busy.Session, steerSpec("", "more"), Links{From: Cause{Runs: c.message}})
		notes, err := x.q.AttemptNotes(r.ID, at.ID, at.Number)
		if err != nil || (len(notes) > 0) != c.note {
			t.Errorf("%s: the turn is given %d notes %v", c.name, len(notes), err)
		}
		pending, err := x.q.PendingNotes(DefaultTeam, busy.Session)
		if err != nil || len(pending) == 0 {
			t.Fatalf("%s: no note is written: %v", c.name, err)
		}
		if got := claim(t, x.q, r, at, pending[0].ID); (len(got) > 0) != c.note {
			t.Errorf("%s: the turn may claim %v", c.name, got)
		}
	}
}

// A turn of a run whose vendor is away goes on in a turn of the run, whatever
// else its session is asked: another's turn neither ends that continue nor
// stands in for it, and the stop finds it.
func TestAContinueKeepsItsRun(t *testing.T) {
	x := newRunRig(t)
	r := runner(t, x.q, 1)
	step := x.step("ar_1", "one")
	child := x.must(askedBy(step))
	if _, err := x.q.Cancel(DefaultTeam, step.ID); err != nil {
		t.Fatal(err)
	}
	at := x.begin(r, child)
	other := message(t, x.q, child.Session, steerSpec("", "the person's"), Links{})
	if _, err := x.q.End(r.ID, at.ID, at.Number, firstEnd(child, Finish{Status: Failed, Unreached: true, Result: json.RawMessage(`{"error":"away"}`)})); err != nil {
		t.Fatal(err)
	}
	again := func() (out *Job) {
		all, err := x.q.List(DefaultTeam, Filter{}, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, j := range all {
			if j.Links.Retry != nil {
				out = &j
			}
		}
		return out
	}
	c := again()
	if c == nil {
		t.Fatal("no turn goes on with it")
	}
	message(t, x.q, child.Session, steerSpec("", "the person's again"), Links{})
	if _, err := x.q.Sweep(); err != nil {
		t.Fatal(err)
	}
	x.want("the continue", *c, Queued)
	if err := x.stop("ar_1"); err != nil {
		t.Fatal(err)
	}
	x.want("the continue, after the stop", *c, Cancelled)
	x.want("the person's", other, Queued)

	// One that fails as its run is stopped is not gone on with.
	step = x.step("ar_2", "one")
	x.stopped["ar_2"] = true
	if why := func() (why string) {
		if err := x.q.tx(func(tx *sql.Tx) (err error) {
			why, err = x.q.continueTurn(tx, get2(t, tx, step.ID), x.c.now())
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return why
	}(); why != ReasonUnreachable {
		t.Errorf("a failed turn of a stopped run ends %q", why)
	}
}

func get2(t *testing.T, tx *sql.Tx, id string) Job {
	t.Helper()
	j, err := jobOf(tx, DefaultTeam, id)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// The ons of a run go off with it, by whoever's hand they were made: a timer
// made two levels down, and an on over a session made by a step with a key. They
// stay in the record, off, with why. An on beside the run, over the same two
// sessions, is its own and stays.
func TestAStopEndsItsOns(t *testing.T) {
	x := newRunRig(t)
	x.q.ReadReplyWith(func(_, _ string) (string, error) { return "the answer", nil })
	step := x.step("ar_1", "one")
	child := x.must(askedBy(step))
	grandchild := x.must(askedBy(child))
	from, to := x.must(Links{}), x.must(Links{})
	timer := func(m Maker) On {
		o, err := x.q.RegisterTimer(DefaultTeam, Timer{Every: "1h", Key: x.key, Turn: json.RawMessage(`{}`)}, "", "", m)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	watch := func(m Maker) On {
		o, err := x.q.RegisterWatchOn(DefaultTeam, OnTurnCompleted, OnFilter{Session: from.Session}, to.Session, OnReportEvery, "", m, 0)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	keyed := Maker{Key: x.key, from: Cause{Runs: []string{"ar_1"}}}
	ends := map[string]On{"two levels down": timer(Maker{Session: grandchild.Session, Turn: grandchild.Turn}), "a step's timer": timer(keyed), "a step's on": watch(keyed)}
	stays := map[string]On{"the person's timer": timer(Maker{Key: x.key}), "the person's on": watch(Maker{Key: x.key})}
	if ends["a step's on"].ID == stays["the person's on"].ID {
		t.Fatal("the person was handed the run's on")
	}
	if again := watch(keyed); again.ID != ends["a step's on"].ID {
		t.Error("the run has two ons over the same sessions")
	}
	if err := x.stop("ar_1"); err != nil {
		t.Fatal(err)
	}
	state := func(o On) (off bool, why string) {
		if err := x.q.db.QueryRow(`SELECT off IS NOT NULL, COALESCE(off_why, '') FROM ons WHERE id = ?`, o.ID).Scan(&off, &why); err != nil {
			t.Fatal(err)
		}
		return off, why
	}
	for what, o := range ends {
		if off, why := state(o); !off || why != OnRunStopped {
			t.Errorf("%s: off %v %q", what, off, why)
		}
	}
	for what, o := range stays {
		if off, _ := state(o); off {
			t.Errorf("%s went off with the run", what)
		}
	}
	x.c.add(time.Hour)
	if _, err := x.q.FireTimers(DefaultTeam, x.ask); err != nil {
		t.Fatal(err)
	}
	if len(x.started) != 1 || x.started[0].Links.Fired.On != stays["the person's timer"].ID {
		t.Errorf("%d turns were started by timers, want the person's alone", len(x.started))
	}
	for _, m := range []Maker{keyed, {Turn: grandchild.Turn, Session: grandchild.Session}} {
		if _, err := x.q.RegisterTimer(DefaultTeam, Timer{Every: "1h", Key: x.key, Turn: json.RawMessage(`{}`)}, "", "", m); !errors.Is(err, ErrRunEnded) {
			t.Errorf("a timer made after the stop: %v", err)
		}
	}
	// A delivery under way as the on went off is refused, and makes no turn.
	if _, why, err := x.q.deliverResult(DefaultTeam, ends["a step's on"].ID, to.Session, Maker{Key: x.key}, from, nil, nil, nil, nil); err != nil || !strings.Contains(why, "was stopped") {
		t.Errorf("a delivery of the run's on: %q %v", why, err)
	}
}

// What a step or a turn below it asks of a folder is the run's too. One that
// waits ends. One a runner has taken and not started is told to stop as it
// starts, before any work, and when its lease runs out it ends and is never
// queued again. One that has started finishes.
func TestAStopEndsFolderWorkNotStarted(t *testing.T) {
	x := newRunRig(t)
	step := x.step("ar_1", "one")
	r := capsRunner(t, x.q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	folder := func(by *By) Job {
		j, _, err := x.q.create(DefaultTeam, KindFolder, "", Spec{Machine: conA}, Links{ApplyBy: by}, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	taken := func(by *By) (Job, Attempt) {
		j := folder(by)
		got, a := takeFolder(t, x.q, r)
		if got.ID != j.ID {
			t.Fatalf("took %s, want %s", got.ID, j.ID)
		}
		return j, a
	}
	start := func(a Attempt) bool {
		_, cancel, err := x.q.Start(r.ID, a.ID, a.Number, lease)
		if err != nil {
			t.Fatal(err)
		}
		return cancel
	}
	started, at := taken(&By{from: Cause{Runs: []string{"ar_1"}}})
	if start(at) {
		t.Fatal("told to stop before the stop")
	}
	late, lateAt := taken(&By{Turn: step.Turn})
	gone, _ := taken(&By{Turn: step.Turn})
	waits := folder(&By{Turn: step.Turn})
	if err := x.stop("ar_1"); err != nil {
		t.Fatal(err)
	}
	x.want("the one that waits", waits, Cancelled)
	if !start(lateAt) {
		t.Error("the one taken starts its work after the stop")
	}
	if j := get(t, x.q, started.ID); j.State != Running || j.CancelRequested {
		t.Errorf("the one started is %s, told to stop %v", j.State, j.CancelRequested)
	}
	x.c.add(lease + time.Second)
	if _, err := x.q.Sweep(); err != nil {
		t.Fatal(err)
	}
	x.want("the one whose lease ran out", gone, Cancelled)
	x.want("the one told to stop as it started", late, Cancelled)
}

// All the work below a run belongs to the run's keys. Once one, or a key above it, has
// ended, none of it starts, sends or is made, though the key each acts with lives, and
// its ons are over. What a runner has started is not told to stop: a turn below a run,
// one below none whose own key ended, and a folder job.
func TestTheEndOfAKeyStopsNoRunningWork(t *testing.T) {
	x := newRunRig(t)
	x.q.ReadReplyWith(func(_, _ string) (string, error) { return "the answer", nil })
	key := func(name, by string) Key {
		k, err := x.q.CreateKey(DefaultTeam, name, policy.Spec{}, byRef(by), "h-"+name, x.c.now())
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	above := key("above", "")
	x.keys["ar_1"], x.keys["ar_2"] = []string{x.key, key("owner", above.ID).ID}, []string{x.key}
	own := x.must(Links{})
	x.c.add(time.Second) // a runner takes the oldest first
	step := x.step("ar_1", "one")
	x.c.add(time.Second)
	other := x.step("ar_2", "one")
	r := capsRunner(t, x.q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	setAtOnce(t, x.q, r, 8)
	ownAt := x.begin(r, own)
	folder := func(by Job) (Job, error) {
		j, _, err := x.q.create(DefaultTeam, KindFolder, "", Spec{Machine: conA}, Links{ApplyBy: &By{Turn: by.Turn}}, "", nil)
		return j, err
	}
	command := func(key string) (Job, error) {
		j, _, err := x.q.CreateCommand(DefaultTeam, key, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Workspace: "ws_1", Folder: "/x", Command: "true"}, askedBy(step), nil)
		return j, err
	}
	timer := func(by Job) (On, error) {
		return x.q.RegisterTimer(DefaultTeam, Timer{Every: "1h", Key: x.key, Turn: json.RawMessage(`{}`)}, "", "", Maker{Session: by.Session, Turn: by.Turn})
	}
	made := func(j Job, err error) Job {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	held := func(j Job) Attempt {
		t.Helper()
		got, a := takeFolder(t, x.q, r)
		if got.ID != j.ID {
			t.Fatalf("took %s, want %s", got.ID, j.ID)
		}
		return a
	}
	starts := func(a Attempt) (cancel bool) {
		t.Helper()
		_, cancel, err := x.q.Start(r.ID, a.ID, a.Number, lease)
		if err != nil {
			t.Fatal(err)
		}
		return cancel
	}
	atWork := x.begin(r, step)
	begun := made(folder(step))
	begunAt := held(begun)
	if starts(begunAt) {
		t.Fatal("told to stop before the end")
	}
	takenAt := held(made(folder(step)))
	waits := map[string]Job{"a folder job": made(folder(step)), "a command": made(command("k1")), "a turn": x.must(askedBy(step))}
	ends, err := timer(step)
	if err != nil {
		t.Fatal(err)
	}
	stays, err := timer(other)
	if err != nil {
		t.Fatal(err)
	}
	x.c.add(time.Second)
	beside := made(folder(other))
	if _, err := x.q.RevokeKey(DefaultTeam, above.ID); err != nil {
		t.Fatal(err)
	}
	for what, j := range waits {
		// What a runner's take asks first.
		if err := x.q.tx(func(tx *sql.Tx) error { _, err := revokedJob(tx, DefaultTeam, j.ID, x.c.now()); return err }); err != nil {
			t.Fatal(err)
		}
		x.want(what+" that waits", j, Cancelled)
	}
	if !starts(takenAt) {
		t.Error("a folder job taken before the end starts after it")
	}
	// The runner asks again, as one does whose answer was lost.
	if starts(atWork) {
		t.Error("the turn at work is told to stop as it starts again")
	}
	if _, cancel, err := x.q.Heartbeat(r.ID, atWork.ID, atWork.Number, lease); err != nil || cancel {
		t.Errorf("the turn at work is told to stop: %v %v", cancel, err)
	}
	var over *KeyEnded
	if err := x.q.Live(DefaultTeam, step.Turn); !errors.As(err, &over) || over.ID != above.ID {
		t.Errorf("it may still send: %v", err)
	}
	if err := x.q.Live(DefaultTeam, other.Turn); err != nil {
		t.Errorf("the other run's turn sends nothing: %v", err)
	}
	if starts(begunAt) {
		t.Error("the folder job that had begun is cut off")
	}
	for id, want := range map[string]string{ends.ID: OnKeyEnded, stays.ID: ""} {
		var why string
		if err := x.q.db.QueryRow(`SELECT COALESCE(off_why, '') FROM ons WHERE id = ?`, id).Scan(&why); err != nil || why != want {
			t.Errorf("a timer is off for %q, want %q: %v", why, want, err)
		}
	}
	if err := x.q.tx(func(tx *sql.Tx) error {
		why, err := x.q.continueTurn(tx, get2(t, tx, step.ID), x.c.now())
		if err != nil || why != ReasonUnreachable {
			t.Errorf("a turn that failed is gone on with: %q %v", why, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_, turnErr := x.below(askedBy(step))
	_, folderErr := folder(step)
	_, commandErr := command("k2")
	_, timerErr := timer(step)
	_, _, runErr := x.q.RunsFor(DefaultTeam, Cause{Turns: []string{step.Turn}})
	for what, err := range map[string]error{"a turn": turnErr, "a folder job": folderErr, "a command": commandErr, "a timer": timerErr, "a run": runErr} {
		var ended *KeyEnded
		if !errors.As(err, &ended) || ended.ID != above.ID {
			t.Errorf("%s is made below it: %v", what, err)
		}
	}
	if why, err := x.q.DeliverRun(DefaultTeam, RunResult{Automation: "b", Run: "ar_3", Maker: Maker{Session: step.Session, Turn: step.Turn}, Prompt: "p"}, nil, nil); err != nil || why != keyEnded+", so the result was not delivered" {
		t.Errorf("a result is delivered below it, or why not names the key: %q %v", why, err)
	}
	if why, err := x.q.onMayStart(DefaultTeam, Maker{Key: above.ID}, Spec{AgentID: "claude"}); err != nil || why != keyEnded+", so the result was not delivered" {
		t.Errorf("an on of the ended key: %q %v", why, err)
	}
	held(beside)
	if _, err := x.below(askedBy(other)); err != nil {
		t.Errorf("below the other run: %v", err)
	}

	// A turn below no run finishes when its agent's key ends.
	if _, err := x.q.RevokeKey(DefaultTeam, own.Spec.AgentKey); err != nil {
		t.Fatal(err)
	}
	if _, cancel, err := x.q.Heartbeat(r.ID, ownAt.ID, ownAt.Number, lease); err != nil || cancel {
		t.Errorf("a turn below no run is told to stop: %v %v", cancel, err)
	}
	if err := x.q.Live(DefaultTeam, own.Turn); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("it may still send: %v", err)
	}
}

// Work has the via of what caused it, however that did, and of the turn whose
// result it hears, whose runs it has not: so a stop of a run leaves what only
// follows it, and an automation on the way to work is still seen there.
func TestWorkCarriesItsVia(t *testing.T) {
	x := newRunRig(t)
	ask := &StepAsk{Step: Step{Automation: "a", Run: "ar_1", Step: "one"}, Open: func() error { return nil }, From: Cause{Runs: []string{"ar_1"}, Via: []string{"a", "z"}}}
	step, _, err := x.q.CreateAskedTurn(DefaultTeam, Asked{Key: "ar_1.one", Scope: StepScope("ar_1"), Sent: "one", Step: ask}, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}, Links{KeyID: x.key})
	if err != nil {
		t.Fatal(err)
	}
	child := x.must(askedBy(step))
	timer, err := x.q.RegisterTimer(DefaultTeam, Timer{Every: "1h", Key: x.key, Turn: json.RawMessage(`{}`)}, "", "", Maker{Session: child.Session, Turn: child.Turn})
	if err != nil {
		t.Fatal(err)
	}
	x.c.add(time.Hour)
	if x.tick() != 1 {
		t.Fatal("the timer did not fire")
	}
	hears := x.must(Links{ResultOf: &ResultOf{Turn: child.Turn, Kind: KindTurn}, MadeBy: x.key})
	beyond := x.must(askedBy(hears))
	for what, c := range map[string]struct {
		cause Cause
		runs  string
	}{
		"the step":                  {Cause{Turns: []string{step.Turn}}, "ar_1"},
		"what it asks for":          {Cause{Turns: []string{child.Turn}}, "ar_1"},
		"a timer below it":          {Cause{Ons: []string{timer.ID}}, "ar_1"},
		"that timer's turn":         {Cause{Turns: []string{x.started[0].Turn}}, "ar_1"},
		"who hears its result":      {Cause{Turns: []string{hears.Turn}}, ""},
		"what that one asks for":    {Cause{Turns: []string{beyond.Turn}}, ""},
		"what its end alone starts": {Cause{After: []string{child.Turn}}, ""},
	} {
		runs, via, err := x.q.RunsFor(DefaultTeam, c.cause)
		if err != nil || strings.Join(runs, " ") != c.runs || strings.Join(via, " ") != "a z" {
			t.Errorf("%s: runs %v, via %v, %v", what, runs, via, err)
		}
	}
	if err := x.stop("ar_1"); err != nil {
		t.Fatal(err)
	}
	x.want("the step", step, Cancelled)
	x.want("who hears its result", hears, Queued)
}
