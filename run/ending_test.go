package run

import (
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/staysup/agentbus/proctag"
)

// Only ending signals the processes of a running turn or command, so each
// way one ends has the one deadline. The rest of the package calls its begin
// and finish. A saved tree (treefile.go) belongs to a turn that ended.
func TestOnlyEndingEndsATree(t *testing.T) {
	calls := regexp.MustCompile(`\btree\.(signal|termNew|kill|end|endBy|gone)\(|\bproctag\.Stop\(`)
	may := []string{"ending.go", "tagsweep.go", "treefile.go"}
	// A pid alone may name another process by now. The tree signals its own,
	// read again right before; any other goes through proctag.Proc.Signal.
	bare := regexp.MustCompile(`\b(syscall|unix)\.(Kill|Tgkill|PidfdSendSignal)\(|\.Process\.(Kill|Signal)\(`)
	ents, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, ent := range ents {
		name := ent.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			if bare.MatchString(line) && name != "proctree.go" {
				t.Errorf("%s:%d signals a bare pid: use proctag.Proc.Signal: %s", name, i+1, strings.TrimSpace(line))
			}
			if !calls.MatchString(line) {
				continue
			}
			seen++
			if !slices.Contains(may, name) {
				t.Errorf("%s:%d ends processes itself, so with a deadline of its own: go through ending (begin, finish): %s", name, i+1, strings.TrimSpace(line))
			}
		}
	}
	if seen == 0 {
		t.Error("the check found no call at all: it no longer reads what it should")
	}
}

// A process that took a member's pid is not the member: a tagged one is then
// the tag's to signal. The child's pid is its own until it is reaped.
func TestProcTreeHasByStart(t *testing.T) {
	tr := &procTree{root: 100, rootStart: 50, members: map[int]int64{101: 51}}
	for _, c := range []struct {
		pid   int
		start int64
		want  bool
	}{{101, 51, true}, {101, 60, false}, {102, 51, false}, {100, 50, true}} {
		if got := tr.has(c.pid, c.start); got != c.want {
			t.Errorf("has(%d, %d) = %t, want %t", c.pid, c.start, got, c.want)
		}
	}
	tr.rootGone = true
	if tr.has(100, 50) {
		t.Error("the tree has its child after it was reaped")
	}
}

// A SIGKILL is told of the members that still run, not of one that has
// ended and is not reaped, and the tree is not locked while it is told: its
// poll does not wait on the log. The pids are past any a system gives.
func TestProcTreeKillTellsWhatRuns(t *testing.T) {
	const base = 1 << 30
	tr := &procTree{root: base, rootStart: 50, rootGone: true, members: map[int]int64{base + 1: 51, base + 2: 52},
		read: func(int64) ([]proc, error) {
			return []proc{{pid: base + 1, ppid: 1, sid: base + 1, start: 51, ended: true}, {pid: base + 2, ppid: 1, sid: base + 2, start: 52}}, nil
		}}
	var told []int
	tr.kill(graceEnds(0), func(_ time.Time, pids []int) {
		told = pids
		if !tr.mu.TryLock() {
			t.Error("the tree is locked while its SIGKILL is told")
			return
		}
		tr.mu.Unlock()
	})
	if !same(told, []int{base + 2}) {
		t.Fatalf("told %v, want only %d, which runs", told, base+2)
	}
}

// An end signals a script before the command it runs, and reads what only the
// tag finds after that: the tag can find a command the tree has not read yet.
// So it is when a turn is stopped, and when its child exits by itself. The
// pids are past any a system gives.
func TestAnEndTellsAParentFirstAndTheTagAfter(t *testing.T) {
	// Eight processes, each run by the one before it, with falling pids.
	const base, chain = 1 << 30, 8
	var want []string
	for i := range chain {
		want = append(want, strconv.Itoa(chain-i)+" terminated")
	}
	want = append(want, "tag")
	for name, end := range map[string]func(*ending){
		"stopped": func(d *ending) { d.begin(endStop) },
		"exited":  func(d *ending) { d.finish() },
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var did []string
			note := func(s string) { mu.Lock(); defer mu.Unlock(); did = append(did, s) }
			ended := false // set and read by the tree's own calls, under its lock
			tr := &procTree{root: base, rootStart: 50, rootGone: true, members: map[int]int64{}, stop: make(chan struct{})}
			for i := range chain {
				tr.members[base+chain-i] = int64(51 + i)
			}
			tr.read = func(int64) ([]proc, error) {
				for range 2000 {
					runtime.Gosched() // a listing begun too early would come now
				}
				var ps []proc
				for i := range chain {
					ps = append(ps, proc{pid: base + chain - i, ppid: base + chain - i + 1, sid: base + chain, start: int64(51 + i), ended: ended})
				}
				return ps, nil
			}
			tr.sent = func(pid int, sig syscall.Signal) {
				if pid > 0 {
					note(strconv.Itoa(pid-base) + " " + sig.String())
				}
				ended = true // by the next reading
			}
			exited := make(chan struct{})
			close(exited)
			d := newEnding(tr, "t_order", "turn=t_order", time.Hour, nil, exited)
			listed := make(chan struct{})
			var once sync.Once
			d.listed = func() ([]proctag.Proc, error) {
				note("tag")
				once.Do(func() { close(listed) })
				return nil, nil
			}
			end(d)
			<-listed
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(did[:min(len(want), len(did))], want) {
				t.Fatalf("the end went %q, want first %q", did, want)
			}
		})
	}
}

// A process that carries the tag and that the tree can find, though its last
// reading was before it started, is the tree's: it gets one SIGTERM, from the
// tree, and no line says only the tag found it.
func TestATaggedProcessTheTreeCanFindIsTheTrees(t *testing.T) {
	const base = 1 << 30
	var got []int
	tr := &procTree{root: base, rootStart: 50, members: map[int]int64{}, termed: map[int]int64{},
		read: func(int64) ([]proc, error) {
			return []proc{{pid: base, ppid: 1, sid: base, start: 50}, {pid: base + 1, ppid: base, sid: base, start: 60}}, nil
		},
		sent: func(pid int, _ syscall.Signal) {
			if pid > 0 {
				got = append(got, pid-base)
			}
		}}
	d := newEnding(tr, "t_1", "turn=t_1", time.Hour, func(f string, _ ...any) { t.Errorf("logged %q", f) }, nil)
	d.listed = func() ([]proctag.Proc, error) {
		return []proctag.Proc{{PID: base + 1, Start: 60, Turn: "t_1"}}, nil
	}
	if _, err := d.warnTagged(time.Now()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []int{1}) {
		t.Fatalf("the tree sent SIGTERM to %v, want 1 once", got)
	}
}
