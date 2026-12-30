package queue

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/harness"
)

// row is one installed CLI row with its login.
func row(name string, login harness.LoginState) harness.Report {
	return harness.Report{Name: name, Installed: true, Version: "1.0.0", Login: login}
}

// report beats a whole report of generation gen with rows, at an interval
// of every.
func report(t *testing.T, q *Queue, id string, gen int64, every time.Duration, rows ...harness.Report) BeatAnswer {
	t.Helper()
	a, err := q.RunnerBeat(id, Beat{Generation: gen, ProbeEvery: every, Probed: true,
		Report: &Capabilities{OS: "linux", Arch: "amd64", CLIs: rows, Wall: testWall()}})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// A row is named from the harness registry or CUSTOM_, once; an installed
// row says one of three logins, and one not installed says none.
func TestReportRowNames(t *testing.T) {
	for _, c := range []struct {
		rows []harness.Report
		ok   bool
	}{
		{[]harness.Report{row("claude", harness.LoginYes), {Name: "codex"}}, true},
		{[]harness.Report{row("CUSTOM_REVIEWER", harness.LoginUnknown)}, true},
		{[]harness.Report{row("gemini", harness.LoginYes)}, false},          // not in the registry
		{[]harness.Report{row("CUSTOM_reviewer", harness.LoginYes)}, false}, // not upper case
		{[]harness.Report{row("CUSTOM_", harness.LoginYes)}, false},
		{[]harness.Report{row("Claude", harness.LoginYes)}, false},
		{[]harness.Report{row("claude", harness.LoginYes), row("claude", harness.LoginNo)}, false},
		{[]harness.Report{row("claude", "maybe")}, false},
		{[]harness.Report{{Name: "claude", Installed: true}}, false},
		{[]harness.Report{{Name: "codex", Login: harness.LoginNo}}, false},
		{[]harness.Report{{Name: "codex", Version: "1.0.0"}}, false},
		// No status command in the entry: only unknown can be true.
		{[]harness.Report{row("opencode", harness.LoginUnknown)}, true},
		{[]harness.Report{row("opencode", harness.LoginYes)}, false},
		{[]harness.Report{row("opencode", harness.LoginNo)}, false},
		// Ineligible only from a status command its entry reads (agy usage).
		{[]harness.Report{row("agy", harness.LoginIneligible)}, true},
		{[]harness.Report{row("agy", harness.LoginNo)}, true},
		{[]harness.Report{row("claude", harness.LoginIneligible)}, false},
		{[]harness.Report{row("opencode", harness.LoginIneligible)}, false},
		// Plan readings: on a logged-in row of a harness whose status
		// command prints them, each window once, read_at set.
		{[]harness.Report{planRow("agy", harness.LoginYes, planAt("gemini-weekly", 5))}, true},
		{[]harness.Report{planRow("agy", harness.LoginNo, planAt("gemini-weekly", 5))}, false},
		{[]harness.Report{planRow("claude", harness.LoginYes, planAt("5h", 5))}, false},
		{[]harness.Report{planRow("agy", harness.LoginYes, planAt("gemini-weekly", 5), planAt("gemini-weekly", 6))}, false},
		{[]harness.Report{planRow("agy", harness.LoginYes, planAt("a b", 5))}, false},
		{[]harness.Report{planRow("agy", harness.LoginYes, planAt("w", -1))}, false},
		{[]harness.Report{planRow("agy", harness.LoginYes, harness.PlanReading{Window: "w"})}, false},
		// The account key: 64 hex digits, on a logged-in row only.
		{[]harness.Report{{Name: "claude", Installed: true, Login: harness.LoginYes, Account: strings.Repeat("ab", 32)}}, true},
		{[]harness.Report{{Name: "claude", Installed: true, Login: harness.LoginNo, Account: strings.Repeat("ab", 32)}}, false},
		{[]harness.Report{{Name: "claude", Installed: true, Login: harness.LoginYes, Account: "someone@example.com"}}, false},
	} {
		msg := (Capabilities{CLIs: c.rows}).Check()
		if (msg == "") != c.ok {
			t.Errorf("%+v: %q, want ok %v", c.rows, msg, c.ok)
		}
	}
	if msg := (Capabilities{Inventory: &Inventory{FolderJobs: Class{Total: 0}}}).Check(); msg == "" {
		t.Error("an inventory class of 0 was taken")
	}
	// Turns is control's since 0.6.11: a report may leave it out, and say
	// its CPUs.
	if msg := (Capabilities{Inventory: &Inventory{FolderJobs: Class{Total: 4}, CPUs: 10}}).Check(); msg != "" {
		t.Errorf("an inventory with no turns: %q", msg)
	}
	if msg := (Capabilities{Inventory: &Inventory{FolderJobs: Class{Total: 4}, CPUs: -1}}).Check(); msg == "" {
		t.Error("a negative CPU count was taken")
	}
}

// Placement's guard: control keeps the highest generation it has seen. An
// older report is refused and nothing of it kept; a beat naming a newer
// generation than control holds asks for the report; a beat naming the one
// held stamps it reported.
func TestReportGeneration(t *testing.T) {
	q, c := open(t)
	r := capsRunner(t, q, nil, &Capabilities{OS: "linux"})
	if a := report(t, q, r.ID, 2, time.Minute, row("claude", harness.LoginYes)); a.Stale || a.Ask || a.Runner.Generation != 2 {
		t.Fatalf("first report: %+v", a)
	}
	c.add(time.Second)
	if a := report(t, q, r.ID, 1, time.Minute, row("claude", harness.LoginNo)); !a.Stale || a.Runner.Generation != 2 ||
		a.Runner.Caps.CLIs[0].Login != harness.LoginYes {
		t.Fatalf("an older report was kept: %+v", a)
	}
	// A second body under the generation held (a delayed report of the
	// process before a restart) is refused too: one number, one body.
	if a := report(t, q, r.ID, 2, time.Minute, row("claude", harness.LoginNo)); !a.Stale || a.Runner.Caps.CLIs[0].Login != harness.LoginYes {
		t.Fatalf("a report of the generation held was kept: %+v", a)
	}
	a, err := q.RunnerBeat(r.ID, Beat{Generation: 3, ProbeEvery: time.Minute})
	if err != nil || !a.Ask || a.Runner.Generation != 2 {
		t.Fatalf("a beat of a generation control does not hold: %+v %v", a, err)
	}
	reported := a.Runner.Reported
	c.add(time.Second)
	a, err = q.RunnerBeat(r.ID, Beat{Generation: 2, ProbeEvery: time.Minute, Probed: true})
	if err != nil || a.Ask || a.Stale || !a.Runner.Reported.After(reported) {
		t.Fatalf("a beat of the generation held: %+v %v", a, err)
	}
	// A restarted runner's identity check names none, and changes nothing.
	a, err = q.RunnerBeat(r.ID, Beat{ProbeEvery: time.Minute})
	if err != nil || a.Ask || a.Stale || a.Runner.Generation != 2 || a.Runner.Caps.CLIs[0].Name != "claude" {
		t.Fatalf("an identity check: %+v %v", a, err)
	}
}

// The age rule: a report holds for StaleAfter intervals, by control's clock,
// then every row reads unknown, stale, since the grace period ended; the
// runner then has no traits. A beat naming the generation makes it fresh.
func TestReportGoesStale(t *testing.T) {
	q, c := open(t)
	r := capsRunner(t, q, nil, nil)
	every := 10 * time.Second
	report(t, q, r.ID, 1, every, row("claude", harness.LoginYes))
	reported := c.now()
	read := func() (Reading, []string) {
		got, err := q.GetRunner(DefaultTeam, r.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.ReadCLI("claude", c.now()), got.Traits(c.now())
	}
	c.add(StaleAfter * every)
	if rd, traits := read(); rd.Login != harness.LoginYes || rd.Reason != "" || !slices.Contains(traits, "CLI_CLAUDE_LOGGED_IN") {
		t.Fatalf("at the grace period's end: %+v %v", rd, traits)
	}
	c.add(time.Millisecond)
	rd, traits := read()
	if rd.Login != harness.LoginUnknown || rd.Reason != ReasonStale || !rd.Since.Equal(reported.Add(StaleAfter*every)) || len(traits) != 0 {
		t.Fatalf("past the grace period: %+v %v", rd, traits)
	}
	// A report the wall loop sends (not probed), changed or not, leaves the
	// rows' age: only a probe says they are true now.
	for gen, rep := range map[int64]*Capabilities{1: nil, 2: {OS: "linux", CLIs: []harness.Report{row("claude", harness.LoginYes)}}} {
		if _, err := q.RunnerBeat(r.ID, Beat{Generation: gen, ProbeEvery: every, Report: rep}); err != nil {
			t.Fatal(err)
		}
		if rd, _ := read(); rd.Reason != ReasonStale {
			t.Fatalf("an unprobed beat of generation %d made the rows fresh: %+v", gen, rd)
		}
	}
	if _, err := q.RunnerBeat(r.ID, Beat{Generation: 2, ProbeEvery: every, Probed: true}); err != nil {
		t.Fatal(err)
	}
	if rd, _ := read(); rd.Login != harness.LoginYes {
		t.Fatalf("after a probed beat: %+v", rd)
	}
}

// A row's since moves only when its login value changes, and is control's
// clock, not the runner's.
func TestReportSinceMovesOnChange(t *testing.T) {
	q, c := open(t)
	r := capsRunner(t, q, nil, nil)
	report(t, q, r.ID, 1, time.Minute, row("claude", harness.LoginYes), row("codex", harness.LoginNo))
	first := c.now()
	c.add(time.Second)
	// codex's version changed (a new generation), its login did not.
	cx := row("codex", harness.LoginNo)
	cx.Version = "2.0.0"
	a := report(t, q, r.ID, 2, time.Minute, row("claude", harness.LoginYes), cx)
	if !a.Runner.Since["claude"].Equal(first) || !a.Runner.Since["codex"].Equal(first) {
		t.Fatalf("since moved with no login change: %v", a.Runner.Since)
	}
	c.add(time.Second)
	a = report(t, q, r.ID, 3, time.Minute, row("claude", harness.LoginNo), cx)
	if !a.Runner.Since["claude"].Equal(c.now()) || !a.Runner.Since["codex"].Equal(first) {
		t.Fatalf("since after claude logged out: %v", a.Runner.Since)
	}
	if rd := a.Runner.ReadCLI("claude", c.now()); rd.Login != harness.LoginNo || !rd.Since.Equal(c.now()) {
		t.Fatalf("claude reads %+v", rd)
	}
	c.add(time.Second)
	a = report(t, q, r.ID, 4, time.Minute, row("claude", harness.LoginNo), harness.Report{Name: "codex"})
	if !a.Runner.Since["codex"].Equal(c.now()) {
		t.Fatalf("since did not move when codex went: %v", a.Runner.Since)
	}
}

// Each reason a login reads unknown.
func TestReadCLIReasons(t *testing.T) {
	q, c := open(t)
	r := capsRunner(t, q, nil, nil)
	got, _ := q.GetRunner(DefaultTeam, r.ID)
	if rd := got.ReadCLI("claude", c.now()); rd.Login != harness.LoginUnknown || rd.Reason != ReasonNotReported {
		t.Fatalf("before a report: %+v", rd)
	}
	a := report(t, q, r.ID, 1, time.Minute, row("claude", harness.LoginUnknown), row("opencode", harness.LoginUnknown),
		row("shell", harness.LoginUnknown), harness.Report{Name: "codex"})
	// OpenCode and the shell have no access on a login of their own
	// (harness.UsesLogin): nothing to sign in to, not an unknown sign-in
	// (#303: OpenCode read "no report", though it runs on a key).
	for name, want := range map[string]string{"claude": ReasonNoAnswer, "opencode": ReasonNoLogin, "shell": ReasonNoLogin, "codex": ReasonNotInstalled, "agy": ReasonNotReported} {
		if rd := a.Runner.ReadCLI(name, c.now()); rd.Login != harness.LoginUnknown || rd.Reason != want {
			t.Errorf("%s: %+v, want %s", name, rd, want)
		}
	}
}

// A runner refused for an older protocol reads unknown, older_agentbus,
// since its first refusal, and is seen; a call in control's protocol ends it.
func TestRunnerRefusedOlder(t *testing.T) {
	q, c := open(t)
	r := capsRunner(t, q, nil, nil)
	report(t, q, r.ID, 1, time.Minute, row("claude", harness.LoginYes))
	c.add(time.Second)
	first := c.now()
	if err := q.RunnerRefused(r.ID, 8); err != nil {
		t.Fatal(err)
	}
	c.add(time.Second)
	if err := q.RunnerRefused(r.ID, 8); err != nil {
		t.Fatal(err)
	}
	got, _ := q.GetRunner(DefaultTeam, r.ID)
	rd := got.ReadCLI("claude", c.now())
	if got.Protocol != 8 || !got.Seen.Equal(c.now()) || rd.Login != harness.LoginUnknown || rd.Reason != ReasonOlderAgentBus ||
		!rd.Since.Equal(first) || len(got.Traits(c.now())) != 0 {
		t.Fatalf("refused runner: %+v %+v", got, rd)
	}
	a, err := q.RunnerBeat(r.ID, Beat{Generation: 1, ProbeEvery: time.Minute, Probed: true})
	if err != nil || a.Runner.Protocol != 0 || a.Runner.ReadCLI("claude", c.now()).Login != harness.LoginYes {
		t.Fatalf("after a beat in control's protocol: %+v %v", a.Runner, err)
	}
}

// A refusal recorded at protocol 0 still reads as a refusal. protocol_at
// owns whether one is outstanding; the protocol a call named cannot stand
// for its own absence, and a take that names none is refused at 0
// (jobs.decodeRunner). Without this the row keeps a refusal that every
// reading of the report then misses, and the report the runner sent before
// goes on being read as if it held.
func TestRunnerRefusedAtProtocolZeroStillReadsRefused(t *testing.T) {
	q, c := open(t)
	r := capsRunner(t, q, nil, nil)
	report(t, q, r.ID, 1, time.Minute, row("claude", harness.LoginYes))
	c.add(time.Second)
	at := c.now()
	if err := q.RunnerRefused(r.ID, 0); err != nil {
		t.Fatal(err)
	}
	got, err := q.GetRunner(DefaultTeam, r.ID)
	if err != nil {
		t.Fatal(err)
	}
	reason, since := got.ReportState(c.now())
	if reason != ReasonOlderAgentBus || !since.Equal(at) {
		t.Fatalf("refused at protocol 0: report state %q %v, want %q %v", reason, since, ReasonOlderAgentBus, at)
	}
	rd, traits := got.ReadCLI("claude", c.now()), got.Traits(c.now())
	if rd.Login != harness.LoginUnknown || rd.Reason != ReasonOlderAgentBus || len(traits) != 0 {
		t.Fatalf("refused at protocol 0: read %+v and traits %v, want login %v, reason %q and no traits",
			rd, traits, harness.LoginUnknown, ReasonOlderAgentBus)
	}
	a, err := q.RunnerBeat(r.ID, Beat{Generation: 1, ProbeEvery: time.Minute, Probed: true})
	if err != nil || !a.Runner.ProtocolAt.IsZero() || a.Runner.ReadCLI("claude", c.now()).Login != harness.LoginYes {
		t.Fatalf("after a beat in control's protocol: %+v %v", a.Runner, err)
	}
}

// Traits come from the rows by one rule: CLI_<NAME> when installed,
// _LOGGED_IN on a yes (never on ineligible), a custom row by its own name,
// the OS, arch and walls.
func TestTraits(t *testing.T) {
	q, c := open(t)
	r := capsRunner(t, q, nil, nil)
	a, err := q.RunnerBeat(r.ID, Beat{Generation: 1, ProbeEvery: time.Minute, Probed: true, Report: &Capabilities{OS: "darwin", Arch: "arm64",
		Wall: &WallReport{Engine: "srt", Levels: []string{WallCopy, "vm"}},
		CLIs: []harness.Report{row("claude", harness.LoginYes), row("codex", harness.LoginNo), row("agy", harness.LoginIneligible),
			row("CUSTOM_REVIEWER", harness.LoginYes)}}})
	if err != nil {
		t.Fatal(err)
	}
	if rd := a.Runner.ReadCLI("agy", c.now()); rd.Login != harness.LoginIneligible || rd.Reason != "" {
		t.Fatalf("agy: %+v", rd)
	}
	want := []string{"ARCH_ARM64", "CLI_AGY", "CLI_CLAUDE", "CLI_CLAUDE_LOGGED_IN", "CLI_CODEX", "CUSTOM_REVIEWER", "CUSTOM_REVIEWER_LOGGED_IN",
		"OS_DARWIN", "WALL_COPY", "WALL_VM"}
	if got := a.Runner.Traits(c.now()); !slices.Equal(got, want) {
		t.Fatalf("traits %v, want %v", got, want)
	}
	for _, tr := range a.Runner.Traits(c.now()) {
		if strings.ToUpper(tr) != tr {
			t.Fatalf("trait %q is not upper case", tr)
		}
	}
}

// planRow is an installed row of name with login l and plan readings ps.
func planRow(name string, l harness.LoginState, ps ...harness.PlanReading) harness.Report {
	r := row(name, l)
	r.Plan = ps
	return r
}

// planAt is a reading of window, used percent used, read at a fixed time.
func planAt(window string, used float64) harness.PlanReading {
	return harness.PlanReading{Window: window, WindowMinutes: 10080, UsedPercent: used, ReadAt: time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)}
}

// A runner that restarted reads not reported until it probes again: its
// first report, which has no CLI rows, clears the last process's stamp, so
// a client tells "still checking" from a login reported unknown (#222,
// #303). Its probed report stamps it again.
func TestRestartReadsNotReportedUntilProbed(t *testing.T) {
	q, c := open(t)
	r := capsRunner(t, q, nil, nil)
	report(t, q, r.ID, 1, time.Minute, row("claude", harness.LoginYes))
	c.add(time.Second)
	// The restarted process's first report: what it knows before a probe.
	a, err := q.RunnerBeat(r.ID, Beat{Generation: 2, ProbeEvery: time.Minute,
		Report: &Capabilities{OS: "linux", Arch: "amd64"}})
	if err != nil {
		t.Fatal(err)
	}
	if !a.Runner.Reported.IsZero() {
		t.Fatalf("an unprobed report kept the last process's stamp: %v", a.Runner.Reported)
	}
	if reason, _ := a.Runner.ReportState(c.now()); reason != ReasonNotReported {
		t.Fatalf("reads %q before its probe", reason)
	}
	// A wall report while rows are held leaves the stamp: only a report
	// with no rows says the runner has not probed.
	a = report(t, q, r.ID, 3, time.Minute, row("claude", harness.LoginYes))
	if a.Runner.Reported.IsZero() {
		t.Fatal("the probed report did not stamp it")
	}
	b, err := q.RunnerBeat(r.ID, Beat{Generation: 4, ProbeEvery: time.Minute,
		Report: &Capabilities{OS: "linux", Arch: "amd64", CLIs: []harness.Report{row("claude", harness.LoginYes)}}})
	if err != nil || !b.Runner.Reported.Equal(a.Runner.Reported) {
		t.Fatalf("a report with rows from an unprobed beat moved the stamp: %v %v", b.Runner.Reported, err)
	}
}

// Changed is set when a beat changes what a client reads of the CLIs, or
// stamps them for the first time since the runner started, and on no other
// beat: control records runner.reported on it.
func TestBeatChanged(t *testing.T) {
	q, c := open(t)
	r := capsRunner(t, q, nil, nil)
	if a := report(t, q, r.ID, 1, time.Minute, row("claude", harness.LoginYes)); !a.Changed {
		t.Fatal("the first probed report is a change")
	}
	c.add(time.Second)
	// The same rows, probed again: a cheap beat, and a full one.
	if a, err := q.RunnerBeat(r.ID, Beat{Generation: 1, ProbeEvery: time.Minute, Probed: true}); err != nil || a.Changed {
		t.Fatalf("a cheap beat: %+v %v", a, err)
	}
	same := row("claude", harness.LoginYes)
	same.Plan = []harness.PlanReading{{Window: "five_hour", UsedPercent: 3, ReadAt: c.now()}}
	if a := report(t, q, r.ID, 2, time.Minute, same); a.Changed {
		t.Fatal("a new plan reading alone is no change a client reads")
	}
	if a := report(t, q, r.ID, 3, time.Minute, row("claude", harness.LoginNo)); !a.Changed {
		t.Fatal("a login that changed is a change")
	}
	m := row("claude", harness.LoginNo)
	m.Models = []string{"opus"}
	if a, err := q.RunnerBeat(r.ID, Beat{Generation: 4, ProbeEvery: time.Minute,
		Report: &Capabilities{OS: "linux", Arch: "amd64", CLIs: []harness.Report{m}}}); err != nil || !a.Changed {
		t.Fatalf("models found after a turn, unprobed: %+v %v", a, err)
	}
}
