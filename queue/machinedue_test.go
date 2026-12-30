package queue

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// machineTold is a record of the machines' facts as control tells them
// (jobs/due.go), one line each: settle writes what is due into it, and
// checks that each machine's gone and back take turns, a gone first.
type machineTold struct {
	t     *testing.T
	lines []string
	last  map[string]string
}

func (m *machineTold) settle(q *Queue) {
	m.t.Helper()
	if m.last == nil {
		m.last = map[string]string{}
	}
	if _, err := q.SettleDue(100, func(d Due) error {
		line := ""
		switch d.What {
		case DueRunnerAsked:
			line = "asked " + d.Login.Name
		case DueJoinEnded:
			switch {
			case d.Login.State != LoginApproved:
				line = "declined " + d.Login.Name + " " + d.Login.State
			case d.Machine != "":
				line = "enrolled " + d.Machine
			}
		case DueRunnerNamed:
			line = "enrolled " + d.Machine
		case DueRunnerGone, DueRunnerBack:
			kind := strings.TrimPrefix(d.What, "runner.")
			if was := m.last[d.Machine]; was == kind || (was == "" && kind == "back") {
				m.t.Errorf("%s of %s after %q", kind, d.Machine, was)
			}
			m.last[d.Machine] = kind
			line = kind + " " + d.Machine
		default:
			return nil
		}
		if line != "" {
			m.lines = append(m.lines, line)
		}
		return nil
	}, nil); err != nil {
		m.t.Fatal(err)
	}
}

// of is the lines that name s, in order.
func (m *machineTold) of(s string) []string {
	out := []string{}
	for _, l := range m.lines {
		if strings.HasSuffix(l, " "+s) || strings.Contains(l, " "+s+" ") {
			out = append(out, l)
		}
	}
	return out
}

func openAt(t *testing.T, path string, c *clock) *Queue {
	t.Helper()
	q, err := openRooted(path, c.now, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	return q
}

// A data folder as an older release leaves it: requests to join, several
// lapsed and two still waiting, and a runner that is quiet. Once upgraded,
// none of those requests is told late: the lapsed ones expire, and one that
// is refused, with no runner.declined, since no runner.asked was told of
// them; the one approved gives its runner.enrolled. A request made since is
// told whole. The quiet runner is told gone once.
func TestOldRequestsAreNotToldLate(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)}
	path := filepath.Join(t.TempDir(), "jobs.db")
	q := openAt(t, path, c)
	if _, err := q.RegisterRunner(DefaultTeam, "quiet", nil, "hash-quiet", &Capabilities{Machine: "con_000000000000000c"}); err != nil {
		t.Fatal(err)
	}
	// What the older release had: none of the marks' triggers, indexes or
	// columns.
	rows, err := q.db.Query(`SELECT type, name FROM sqlite_master WHERE (type = 'trigger' AND sql LIKE '%_due%')
		OR (type = 'index' AND (name LIKE 'logins_%_due' OR name LIKE 'runners_%_due'))`)
	if err != nil {
		t.Fatal(err)
	}
	var drops []string
	for rows.Next() {
		var typ, name string
		if err := rows.Scan(&typ, &name); err != nil {
			t.Fatal(err)
		}
		drops = append(drops, `DROP `+strings.ToUpper(typ)+` `+name)
	}
	rows.Close()
	for _, col := range []string{"logins.asked_due", "logins.over_due", "logins.asked", "runners.gone", "runners.went", "runners.back",
		"runners.gone_due", "runners.back_due", "runners.named", "runners.named_due"} {
		table, column, _ := strings.Cut(col, ".")
		drops = append(drops, `ALTER TABLE `+table+` DROP COLUMN `+column)
	}
	for _, s := range drops {
		if _, err := q.db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	ask := func(name string, caps *Capabilities) Login {
		t.Helper()
		l, err := q.StartLogin(DefaultTeam, name, nil, HashToken(NewID("tok_")), "BCDFGHJK", caps)
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	for _, n := range []string{"lapsed-1", "lapsed-2", "lapsed-3"} {
		ask(n, nil)
	}
	c.add(20 * time.Minute)
	refused := ask("refused", nil)
	approved := ask("approved", &Capabilities{Machine: "con_000000000000000a"})
	q.Close()

	q = openAt(t, path, c)
	t.Cleanup(func() { q.Close() })
	m := &machineTold{t: t}
	m.settle(q)
	if n, err := q.ExpireLogins(); err != nil || n != 3 {
		t.Fatalf("expire: %d %v", n, err)
	}
	if err := q.RefuseLogin(DefaultTeam, refused.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := q.ApproveLogin(DefaultTeam, approved.ID, "BCDFGHJK"); err != nil {
		t.Fatal(err)
	}
	m.settle(q)
	if want := []string{"enrolled con_000000000000000a"}; !slices.Equal(m.lines, want) {
		t.Fatalf("after the upgrade: %q, want %q", m.lines, want)
	}
	since := ask("since", nil)
	if err := q.RefuseLogin(DefaultTeam, since.ID); err != nil {
		t.Fatal(err)
	}
	c.add(2 * time.Minute)
	for range 2 {
		if _, err := q.MarkGone(); err != nil {
			t.Fatal(err)
		}
	}
	m.settle(q)
	got := slices.Clone(m.lines)
	if len(got) == 5 {
		slices.Sort(got[3:]) // found gone in one statement
	}
	if want := []string{"enrolled con_000000000000000a", "asked since", "declined since refused",
		"gone con_000000000000000a", "gone con_000000000000000c"}; !slices.Equal(got, want) {
		t.Fatalf("the record: %q, want %q", m.lines, want)
	}
}

// A machine told gone, or gone and not told yet, that signs in again is
// back once its new row asks for work, never gone twice in a row: by an
// approved request and by an enroll, the two paths that take a machine over.
// A first report never takes one over: it is refused while another row holds
// the machine, which stays gone.
func TestTakeOverKeepsTheMachinesAbsence(t *testing.T) {
	const machine = "con_00000000000000ab"
	for _, path := range []string{"approved", "enrolled", "reported"} {
		for _, told := range []bool{true, false} {
			name := path + "/gone told"
			if !told {
				name = path + "/gone not told"
			}
			t.Run(name, func(t *testing.T) {
				q, c := open(t)
				m := &machineTold{t: t}
				old, err := q.RegisterRunner(DefaultTeam, "box", nil, "hash-old", &Capabilities{Machine: machine})
				if err != nil {
					t.Fatal(err)
				}
				c.add(2 * time.Minute)
				if gone, err := q.MarkGone(); err != nil || len(gone) != 1 || gone[0].ID != old.ID {
					t.Fatalf("gone: %v %v", gone, err)
				}
				if told {
					m.settle(q)
				}
				var again Runner
				switch path {
				case "approved":
					l, err := q.StartLogin(DefaultTeam, "box", nil, "hash-new", "BCDFGHJK", &Capabilities{Machine: machine})
					if err != nil {
						t.Fatal(err)
					}
					if again, err = q.ApproveLogin(DefaultTeam, l.ID, "BCDFGHJK"); err != nil {
						t.Fatal(err)
					}
				case "enrolled":
					if again, err = q.RegisterRunner(DefaultTeam, "box", nil, "hash-new", &Capabilities{Machine: machine}); err != nil {
						t.Fatal(err)
					}
				case "reported":
					if again, err = q.RegisterRunner(DefaultTeam, "box", nil, "hash-new", nil); err != nil {
						t.Fatal(err)
					}
					if _, err := q.NameMachine(again.ID, machine); !errors.Is(err, ErrMachineHeld) {
						t.Fatalf("a first report names a machine another row holds: %v", err)
					}
				}
				for range 3 {
					if err := q.RunnerSeen(again.ID); err != nil {
						t.Fatal(err)
					}
				}
				m.settle(q)
				want := []string{"gone " + machine, "back " + machine}
				switch path {
				case "approved":
					want = []string{"gone " + machine, "enrolled " + machine, "back " + machine}
				case "reported":
					want = want[:1]
				}
				if got := m.of(machine); !slices.Equal(got, want) {
					t.Fatalf("the machine's record: %q, want %q", got, want)
				}
				if path == "reported" {
					return
				}
				// It stops again: gone once more, after its back.
				c.add(2 * time.Minute)
				if _, err := q.MarkGone(); err != nil {
					t.Fatal(err)
				}
				m.settle(q)
				if got := m.of(machine); !slices.Equal(got, append(want, "gone "+machine)) {
					t.Fatalf("after another stop: %q", got)
				}
			})
		}
	}
}

// A connector's row from before 0.5 names the same machine as its runner's
// row and never asks again. The machine is told gone only when its runner is.
func TestOldConnectorIsNoAbsence(t *testing.T) {
	const machine = "con_00000000000000ab"
	q, c := open(t)
	m := &machineTold{t: t}
	twinRunner(t, q, &Capabilities{Role: RoleConnector, Machine: machine})
	rn := capsRunner(t, q, nil, &Capabilities{Machine: machine})
	for _, want := range [][]string{
		{},
		{"gone " + machine},
		{"gone " + machine, "back " + machine},
	} {
		c.add(2 * time.Minute)
		if len(want) != 1 {
			if err := q.RunnerSeen(rn.ID); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := q.MarkGone(); err != nil {
			t.Fatal(err)
		}
		m.settle(q)
		if got := m.of(machine); !slices.Equal(got, want) {
			t.Fatalf("the machine's record: %q, want %q", got, want)
		}
	}
}

// A request that named no machine is told enrolled when its runner first
// names one, after its runner.asked, from the queue: never before.
func TestFirstReportToldAfterItsRequest(t *testing.T) {
	q, _ := open(t)
	m := &machineTold{t: t}
	l, err := q.StartLogin(DefaultTeam, "nameless", nil, "hash-n", "BCDFGHJK", nil)
	if err != nil {
		t.Fatal(err)
	}
	rn, err := q.ApproveLogin(DefaultTeam, l.ID, "BCDFGHJK")
	if err != nil {
		t.Fatal(err)
	}
	if named, err := q.NameMachine(rn.ID, "con_00000000000000cd"); err != nil || !named {
		t.Fatalf("name the machine: %v %v", named, err)
	}
	if _, err := q.NameMachine(rn.ID, "con_00000000000000cd"); err != nil {
		t.Fatal(err)
	}
	m.settle(q)
	if want := []string{"asked nameless", "enrolled con_00000000000000cd"}; !slices.Equal(m.lines, want) {
		t.Fatalf("the record: %q, want %q", m.lines, want)
	}
}
