package run

import (
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/staysup/agentbus/proctag"
)

// Why a turn or a command ends before its child ends by itself. Each is the
// name of its log line: run.stop, run.interrupt and so on.
const (
	endStop      = "stop"      // a person stopped it, or its job was cancelled or out of time (Engine.Stop)
	endInterrupt = "interrupt" // its runner is stopping (Engine.Interrupt)
	endShutdown  = "shutdown"  // the engine is stopping (Engine.StopAll)
	endLingered  = "lingered"  // it ran on after its harness ended the turn (Engine.endLingering)
	endTimeout   = "timeout"   // a command passed its time limit
)

// ending is how a turn or a command ends, whatever ends it. It has one
// deadline, set once, when the end begins: by begin, or by finish when the
// child exits by itself. Everything that belongs to it gets SIGTERM when the
// end begins, or soon after it joins if that is later, and SIGKILL at that
// instant, whether the process tree finds it or only its tag does
// (tagsweep.go). Before, a stop, an interrupt, a
// shutdown and a lingering turn each signalled the tree themselves, and all
// but the stop gave what outlived the child a second grace period.
//
// Nothing else signals a running turn's or command's processes
// (TestOnlyEndingEndsATree), so a new way to end one is one more begin.
//
// Its log lines hold the deadline: kill_at where the end begins (run.<why>,
// run.term) and due where it has come (run.kill, run.sweep, run.unswept). One
// turn's are all the same instant.
type ending struct {
	tree   *procTree
	turn   string // the tag its processes carry (proctag.Turn); "" for none
	who    string // names it on its log lines
	grace  time.Duration
	logf   func(string, ...any)
	exited <-chan struct{} // closed once the child's own process has exited

	mu     sync.Mutex
	killAt time.Time // zero until the end begins

	tagMu  sync.Mutex
	warned map[int]int64 // the processes only the tag found that got SIGTERM, with their start times
	seen   proctag.Seen  // the processes the tag found that have not ended
	over   bool          // the end is over: a listing that comes later signals nothing

	listed   func() ([]proctag.Proc, error)       // proctag.List, or a stand-in in tests
	unlisted chan struct{}                        // closed when the end's listings have had their time (listWait)
	after    func(time.Duration) <-chan time.Time // time.After, or a stand-in in tests, for listWait
}

func newEnding(tree *procTree, turn, who string, grace time.Duration, logf func(string, ...any), exited <-chan struct{}) *ending {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &ending{tree: tree, turn: turn, who: who, grace: grace, logf: logf, exited: exited, warned: map[int]int64{}, seen: proctag.Seen{},
		listed: proctag.List, unlisted: make(chan struct{}), after: time.After}
}

// deadline is the end's one deadline. The first call sets it, and is told so.
func (d *ending) deadline() (killAt time.Time, first bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if first = d.killAt.IsZero(); first {
		d.killAt = graceEnds(d.grace)
	}
	return d.killAt, first
}

// begin begins the end while the child runs: SIGTERM to all of it, and
// SIGKILL at the deadline to what the tree still has if the child has not
// exited by then. It returns at once. A later begin, for another reason, is
// logged with the same deadline and changes nothing.
//
// The wait for the deadline is on its own: a listing of the tagged processes
// can be slow, or come only when its time limit has passed, as when a runner
// in a namespace reads them through its parent (proctag.Through).
func (d *ending) begin(why string) {
	killAt, first := d.deadline()
	d.logf("run.%s %s kill_at=%s", why, d.who, logInstant(killAt))
	if !first {
		return
	}
	d.tree.signal(syscall.SIGTERM)
	go d.warnWhileRunning(killAt)
	go func() {
		select {
		case <-d.exited:
		case <-time.After(time.Until(killAt)):
			d.tree.kill(killAt, d.logKill)
		}
	}()
}

// finish ends what is left once the child has exited, whatever ended it, and
// returns once none of it runs, or what does is stuck in the kernel: the
// tree first, then every process that still carries the tag. An end that had
// not begun begins here. The tree's deadline waits on no listing, as in begin,
// and all the listings of the end, begin's too, give up together, listWait
// after the deadline: finish returns by then, whatever answers.
func (d *ending) finish() {
	d.tree.exited()
	killAt, _ := d.deadline()
	finished := make(chan struct{})
	defer close(finished)
	limit := d.after(max(0, time.Until(killAt)) + listWait)
	go func() {
		select {
		case <-limit:
			close(d.unlisted)
		case <-finished:
		}
	}()
	// The tree first: the tag can find a member's new child that the tree has
	// not read yet, and its parent is to hear before it (parentsFirst). So what
	// only the tag finds hears a moment later, once the tree has been read.
	d.tree.signal(syscall.SIGTERM) // also to the group of a member that has ended
	go d.warnTagged(killAt)
	d.tree.gone(killAt, d.logKill)
	d.stopTagged(killAt)
	d.tree.forget()
}

// logKill names what gets SIGKILL: what the tree tells (procTree.kill), and
// what only the tag finds (stopTagged).
func (d *ending) logKill(due time.Time, pids []int) {
	d.logf("run.kill %s due=%s pids=%s", d.who, logInstant(due), pidList(pids))
}

func pidList(pids []int) string {
	s := make([]string, len(pids))
	for i, pid := range pids {
		s[i] = strconv.Itoa(pid)
	}
	return strings.Join(s, ",")
}

// logInstant is t as a log line holds it, to the nanosecond, so two lines
// that name one instant read the same.
func logInstant(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
