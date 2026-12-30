package run

import (
	"errors"
	"maps"
	"net/http"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/netjail"
)

// runs tracks the children the engine started.
type runs struct {
	mu       sync.Mutex
	stopping bool
	busy     map[string]bool // sessions with a turn starting or running
	live     map[*exec.Cmd]*liveTurn
	byTurn   map[string]*liveTurn // the same runs, by turn id, for Stop
	wg       sync.WaitGroup
	// Each run's end (ending): its grace period and where it logs.
	grace time.Duration
	logf  func(string, ...any)
}

// take marks session busy, or says why not: a session runs one turn at a
// time. How many sessions run at once is control's to count (queue/lanes.go).
func (rs *runs) take(session string) (int, string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.stopping {
		return http.StatusServiceUnavailable, "the service is stopping"
	}
	if rs.busy[session] {
		return http.StatusConflict, TurnRunning
	}
	if rs.busy == nil {
		rs.busy = map[string]bool{}
	}
	rs.busy[session] = true
	return 0, ""
}

// start starts cmd, the child of turn in session, with startCmd, in a slot
// already taken, unless the engine began stopping, and starts tracking its
// process tree. joined hears of each process in a session of its own the tree
// takes in, and file says where the tree is saved; either may be nil.
func (rs *runs) start(cmd *exec.Cmd, startCmd func() error, session, turn string, joined func(pid int), file func(root int, start int64) *treeFile) (int, string, *liveTurn) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.stopping {
		return http.StatusServiceUnavailable, "the service is stopping", nil
	}
	if err := startCmd(); err != nil {
		var ne *netjail.Error
		if errors.As(err, &ne) {
			return http.StatusInternalServerError, ne.Error(), nil
		}
		return http.StatusInternalServerError, "the agent could not be started", nil
	}
	if rs.live == nil {
		rs.live = map[*exec.Cmd]*liveTurn{}
		rs.byTurn = map[string]*liveTurn{}
	}
	lt := &liveTurn{session: session, turn: turn, done: make(chan struct{}), why: map[string]bool{}}
	lt.end = newEnding(newProcTree(cmd.Process.Pid, joined, file), turn, "session="+session+" turn="+turn, rs.grace, rs.logf, lt.done)
	rs.live[cmd] = lt
	rs.byTurn[turn] = lt
	rs.wg.Add(1)
	return 0, "", lt
}

func (rs *runs) isStopping() bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.stopping
}

// release frees session; cmd is the child that held it, or nil if
// none started.
func (rs *runs) release(cmd *exec.Cmd, session string) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	delete(rs.busy, session)
	if cmd != nil {
		if lt := rs.live[cmd]; lt != nil {
			delete(rs.byTurn, lt.turn)
		}
		delete(rs.live, cmd)
		rs.wg.Done()
	}
}

// all is every run with a child.
func (rs *runs) all() []*liveTurn {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return slices.Collect(maps.Values(rs.live))
}

func (rs *runs) find(turn string) *liveTurn {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.byTurn[turn]
}

// liveTurn is a running turn's child, and how it ends.
type liveTurn struct {
	session, turn string
	end           *ending
	done          chan struct{} // closed once the child's own process exited

	mu     sync.Mutex
	exited bool            // the child's process exited: a stop comes too late
	why    map[string]bool // what began its end while it ran (endStop and the rest)
}

// begin begins the turn's end for why (ending.begin), once for each why. It
// says whether the child still ran; when it had exited it does nothing, as
// the turn is ending by itself. A turn a person stopped does not linger.
func (lt *liveTurn) begin(why string) (running bool) {
	lt.mu.Lock()
	if lt.exited {
		lt.mu.Unlock()
		return false
	}
	again := lt.why[why] || (why == endLingered && lt.why[endStop])
	if !again {
		lt.why[why] = true
	}
	lt.mu.Unlock()
	if !again {
		lt.end.begin(why)
	}
	return true
}

// exit marks the child's process exited, and says whether a stop came first,
// and whether the done grace ended it.
func (lt *liveTurn) exit() (stopped, lingered bool) {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	if !lt.exited {
		lt.exited = true
		close(lt.done)
	}
	return lt.why[endStop], lt.why[endLingered]
}

// turnEnv is the child's environment: env, or the parent's when env is nil,
// with none of AgentBus's own variables from the runner's environment
// (AGENTBUS_*) and no GIT_* one (gitVar). The run sets the turn's own key
// (harness.ToolsKeyEnv) and control's address as its runner reaches it
// (harness.URLEnv, run.TurnURL) after; an earlier value of either in the
// runner's environment, such as a person's exported API key, never passes.
// A turn gets no PATH entry and no word of who asked in its environment: an
// agent reaches AgentBus through tools (0.6.12), and joins a path the API
// hands it, such as an integration's remote, to its address (2026-12-21). The run
// also sets the turn's tag (proctag) after: its own turn and workspace,
// never its runner's. A command line AgentBus runs gets no AGENTBUS_*
// variable but its tag (commandEnv).
func turnEnv(env, parent []string) []string {
	if env == nil {
		env = parent
	}
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "AGENTBUS_") || gitVar(k) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

type turnKey struct{ session, turn string }

// replacements are the running turns' replaced tools
// (harness.Info.Replacements), for the gateway's guard.
type replacements struct {
	mu sync.Mutex
	m  map[turnKey][]harness.Replacement
}

// set records the replacements of a running turn with the tool server.
func (t *replacements) set(session, turn string, rs []harness.Replacement) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[turnKey][]harness.Replacement{}
	}
	t.m[turnKey{session, turn}] = slices.Clone(rs)
}

func (t *replacements) clear(session, turn string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.m, turnKey{session, turn})
}

// Replaced are a running turn's replaced tools, for the gateway's guard
// (gateway.Guard). A turn without the tool server, or not running, gets nil.
func (e *Engine) Replaced(session, turn string) []harness.Replacement {
	e.replaced.mu.Lock()
	defer e.replaced.mu.Unlock()
	return e.replaced.m[turnKey{session, turn}]
}
