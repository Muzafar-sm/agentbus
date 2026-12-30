package queue

// A runner's report (protocol 9): what its machine has, and how old
// control's copy of it is. The runner owns the facts; control stamps the
// times, by its own clock, and works out on read whether they still hold.
//
// What this follows (plans/DESIGN_0_6_11_inventory_access.md, 1.1 to 1.3):
//   - Kubernetes node status. The kubelet renews a cheap Lease apart from
//     posting the full status, each condition carries a last transition
//     time, and the node controller reads every condition as Unknown once
//     the last signal it saw (by its own clock) is older than a grace
//     period. We take the cheap beat apart from the report, Since on each
//     row, unknown with a reason, the grace period as a multiple of the
//     interval (StaleAfter), and control's clock only. We differ: nothing
//     of ours reacts to unknown, so it is worked out when a row is read
//     (ReadCLI), with nothing stored and no loop.
//   - OpenStack Placement. The reporter replaces its whole set each time,
//     guarded by a generation, and a stale writer gets 409. Trait names are
//     a fixed set or start with CUSTOM_. We take both. We differ: Placement
//     stores trait names only; we keep one row per CLI, since a version is a
//     value and a login has three answers, and work the traits out from the
//     rows (Traits). The generation is the runner's own counter, which it
//     seeds from control's after a restart (jobs.RunnerBeatReply).
//   - buildkite-agent. The server hands the agent its intervals when it
//     registers. Control does the same with the probe interval, which this
//     record keeps (Runner.ProbeEvery), so the interval and the grace period
//     have one owner. We differ: a buildkite tag is fixed for the agent's
//     life and typed by its owner; a login can go at any time, so it rides
//     the report and is never a label.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/staysup/agentbus/harness"
)

// Inventory is what a runner can run at once, per class. The classes stay
// apart so a folder check never waits behind turns (folderKinds).
type Inventory struct {
	Turns      Class `json:"turns" doc:"Turns agents start, at once, by default: the machine's own default, which its runner works out (half its CPUs, at least 2 and at most 8) and reports. A value set on the machine's row replaces it (capacity in GET /api/v0/runners). 0 from a runner that reports none: its machine runs no delegated turn until it does."`
	FolderJobs Class `json:"folder_jobs" doc:"Folder jobs (a folder's check, a machine's folder list), at once."`
	CPUs       int   `json:"cpus,omitempty" doc:"The machine's logical CPUs, as the runner counts them: what its default turns at once is worked out from, on the machine. Absent from a runner before 0.6.11."`
}

// Class is one class of a runner's inventory. How many are used is not
// reported: control counts it from the attempts it holds.
type Class struct {
	Total int `json:"total" doc:"How many it can run at once."`
}

// check says what is wrong with an inventory, or "". Nil is fine.
func (v *Inventory) check() string {
	if v == nil {
		return ""
	}
	// turns may be 0, from a runner that reports no default (atonce.go).
	if v.Turns.Total < 0 || v.Turns.Total > 64 || v.FolderJobs.Total < 1 || v.FolderJobs.Total > 64 {
		return "each inventory class needs a total of 1 to 64 (turns may be 0)"
	}
	if v.CPUs < 0 || v.CPUs > 4096 {
		return "inventory.cpus must be 0 to 4096"
	}
	return ""
}

// customShape is a custom agent's row name: CUSTOM_ and upper-case letters,
// digits and underscores, as Placement names a custom trait.
var customShape = regexp.MustCompile(`^CUSTOM_[A-Z0-9_]{1,57}$`)

// checkCLIs says what is wrong with a report's rows, or "": each is named
// from the harness registry or CUSTOM_, once; an installed row says its
// login, one of three; a row not installed says neither login nor version;
// and a registry row whose entry has no status command says unknown, since
// nothing on the machine can know more (harness.Info.StatusArgs).
func checkCLIs(rows []harness.Report) string {
	seen := map[string]bool{}
	for _, h := range rows {
		if _, ok := harness.Get(h.Name); !ok && !customShape.MatchString(h.Name) {
			return "each clis row is named from the harness registry (" + harness.NameList() + "), or CUSTOM_ and A-Z, 0-9 or _"
		}
		if seen[h.Name] {
			return "each clis row is named once"
		}
		seen[h.Name] = true
		if len(h.Version) > 64 {
			return "a clis row's version is at most 64 bytes"
		}
		if !harness.AccountShape(h.Account) || (h.Account != "" && h.Login != harness.LoginYes) {
			return "a clis row's account is 64 hex digits, on a row whose login is yes"
		}
		if h.Installed != h.Login.Known() || (!h.Installed && h.Version != "") {
			return "an installed clis row has login yes, no, ineligible or unknown; one not installed has no login and no version"
		}
		reg, ok := harness.Get(h.Name)
		if ok && len(reg.Info().StatusArgs) == 0 && h.Installed && h.Login != harness.LoginUnknown {
			return "a clis row of a harness with no status command (" + h.Name + ") has login unknown"
		}
		// Only a status command read by its entry tells ineligible apart,
		// and prints plan usage (harness.Info.ReadStatus).
		reads := ok && reg.Info().ReadStatus != nil
		if h.Login == harness.LoginIneligible && !reads {
			return "a clis row has login ineligible only for a harness whose status command says so (" + h.Name + " does not)"
		}
		if msg := checkPlan(h, reads); msg != "" {
			return msg
		}
	}
	return ""
}

// checkPlan says what is wrong with row h's plan readings, or "": only a row
// of a harness whose status command prints them (reads), logged in, carries
// any, at most harness.MaxPlanReadings; each names a window once, is
// harness.PlanReadingOK, and says when the runner read it.
func checkPlan(h harness.Report, reads bool) string {
	if len(h.Plan) == 0 {
		return ""
	}
	if !reads || h.Login != harness.LoginYes || len(h.Plan) > harness.MaxPlanReadings {
		return "a clis row carries plan readings (at most 16) only when its login is yes and its harness's status command prints them"
	}
	seen := map[string]bool{}
	for _, p := range h.Plan {
		if !harness.PlanReadingOK(p) || seen[p.Window] || p.ReadAt.IsZero() {
			return "each plan reading names its window once (A-Z, a-z, 0-9, _, . or -, at most 64), used_percent 0 to 1000, window_minutes 0 to a year, and read_at"
		}
		seen[p.Window] = true
	}
	return ""
}

// Why a CLI's login reads unknown (Reading.Reason).
const (
	// ReasonNotReported: control holds no report of the runner, or its
	// report has no row of that name.
	ReasonNotReported = "not_reported"
	// ReasonStale: the runner's report is older than StaleAfter intervals.
	ReasonStale = "stale"
	// ReasonOlderAgentBus: the runner speaks an older runner protocol, and
	// control refuses its work (Runner.ProtocolAt).
	ReasonOlderAgentBus = "older_agentbus"
	// ReasonNotInstalled: the CLI is not installed there.
	ReasonNotInstalled = "not_installed"
	// ReasonNoStatusCommand: its registry entry has no offline status
	// command (harness.Info.StatusArgs).
	ReasonNoStatusCommand = "no_status_command"
	// ReasonNoLogin: no access of the CLI uses its own login
	// (harness.UsesLogin), as OpenCode on a key: there is nothing to sign
	// in to, so a client shows no sign-in for it.
	ReasonNoLogin = "no_login"
	// ReasonNoAnswer: its status command gave no clear answer (an exit code
	// other than 0 or 1, or no end within harness.ProbeTimeout).
	ReasonNoAnswer = "no_answer"
)

// StaleAfter is how many probe intervals a report holds. Kubernetes' rule:
// the grace period is the signal's interval times the misses allowed. Two
// missed probes are allowed, so the third interval reads unknown.
const StaleAfter = 3

// ReportEvery is how many probe intervals may pass before a runner sends its
// whole report again, though nothing changed: that heals a report control
// lost (5 minutes at the default interval, as the kubelet's status).
const ReportEvery = 5

// Reading is one CLI's login on one runner, as control reads it now.
type Reading struct {
	Login harness.LoginState
	// Since is when the value last changed, by control's clock: when the
	// runner's report first said it, or when the report went stale or the
	// runner was refused. Zero when control cannot say.
	Since time.Time
	// Reason says why Login is unknown; empty when it is yes or no.
	Reason string
}

// Interval is the probe interval control gave r, or the default for a
// runner recorded before control gave one.
func (r Runner) Interval() time.Duration {
	if r.ProbeEvery > 0 {
		return r.ProbeEvery
	}
	return harness.ProbeEvery
}

// ReportState says whether r's report holds now: "" when it does, else the
// reason every row of it reads unknown and since when. It is the one age
// rule: every reading of a report goes through it.
func (r Runner) ReportState(now time.Time) (reason string, since time.Time) {
	switch {
	case !r.ProtocolAt.IsZero():
		return ReasonOlderAgentBus, r.ProtocolAt
	case r.Reported.IsZero():
		return ReasonNotReported, time.Time{}
	}
	grace := r.Reported.Add(StaleAfter * r.Interval())
	if now.After(grace) {
		return ReasonStale, grace
	}
	return "", time.Time{}
}

// ReadCLI is the login of the CLI named name on r, now.
func (r Runner) ReadCLI(name string, now time.Time) Reading {
	if reason, since := r.ReportState(now); reason != "" {
		return Reading{Login: harness.LoginUnknown, Since: since, Reason: reason}
	}
	var row *harness.Report
	if r.Caps != nil {
		for i := range r.Caps.CLIs {
			if r.Caps.CLIs[i].Name == name {
				row = &r.Caps.CLIs[i]
			}
		}
	}
	if row == nil {
		return Reading{Login: harness.LoginUnknown, Reason: ReasonNotReported}
	}
	out := Reading{Login: row.Login, Since: r.Since[name]}
	switch {
	case !row.Installed:
		out.Login, out.Reason = harness.LoginUnknown, ReasonNotInstalled
	case row.Login == harness.LoginUnknown:
		out.Reason = ReasonNoAnswer
		if h, ok := harness.Get(name); ok && !harness.UsesLogin(h.Info()) {
			out.Reason = ReasonNoLogin
		} else if ok && len(h.Info().StatusArgs) == 0 {
			out.Reason = ReasonNoStatusCommand
		}
	}
	return out
}

// Traits are r's yes-or-no qualities now, worked out from its report:
// OS_<GOOS>, ARCH_<GOARCH>, WALL_<LEVEL> for each wall it can build, and
// for each CLI row CLI_<NAME> when installed and CLI_<NAME>_LOGGED_IN when
// it reads logged in (a custom row's own CUSTOM_ name stands for CLI_<NAME>).
// A report that does not hold now (ReportState) gives none: a trait is
// never read from a report too old to trust. Sorted, so equal sets are
// equal lists.
func (r Runner) Traits(now time.Time) []string {
	out := []string{}
	c := r.Caps
	if reason, _ := r.ReportState(now); reason != "" || c == nil {
		return out
	}
	if c.OS != "" {
		out = append(out, "OS_"+traitWord(c.OS))
	}
	if c.Arch != "" {
		out = append(out, "ARCH_"+traitWord(c.Arch))
	}
	if c.Wall != nil {
		for _, l := range c.Wall.Levels {
			out = append(out, "WALL_"+traitWord(l))
		}
	}
	for _, row := range c.CLIs {
		if !row.Installed {
			continue
		}
		name := row.Name
		if !customShape.MatchString(name) {
			name = "CLI_" + traitWord(name)
		}
		out = append(out, name)
		if r.ReadCLI(row.Name, now).Login == harness.LoginYes {
			out = append(out, name+"_LOGGED_IN")
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// traitWord is s in upper case, with any byte but A-Z, 0-9 and _ as _.
func traitWord(s string) string {
	b := []byte(strings.ToUpper(s))
	for i, c := range b {
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '_' {
			b[i] = '_'
		}
	}
	return string(b)
}

// Beat is one runner heartbeat as control records it. It carries no turns
// at once: that is the machine's row's, never a beat's (atonce.go).
type Beat struct {
	// Labels, when not nil, replace the runner's.
	Labels []string
	// Generation is the report generation the runner holds now. 0 names
	// none: a restarted runner checking the identity it saved.
	Generation int64
	// Report is the whole report of Generation, which replaces the one
	// control holds; nil for the cheap beat, which only says Generation
	// still stands.
	Report *Capabilities
	// Probed: the beat is the first to carry a CLI probe since it ended
	// (jobs.RunnerBeat.Probed). Only such a beat stamps the report
	// reported: the CLI rows' age is when they were last probed, never when
	// a wall or folder change was last sent.
	Probed bool
	// HomesProbed: the beat is the first to carry a probe of the runner's
	// agent homes since it ended (jobs.RunnerBeat.HomesProbed). Only such a
	// beat, once control holds its generation, stamps the logins rows
	// reported (Runner.HomesReported).
	HomesProbed bool
	// ProbeEvery is the probe interval control gives the runner in its
	// answer, kept on the runner so its report's age is read in it.
	ProbeEvery time.Duration
}

// BeatAnswer is what control answers a beat.
type BeatAnswer struct {
	Runner Runner
	// Ask: control does not hold the beat's generation, so the runner sends
	// the whole report.
	Ask bool
	// Stale: the beat's generation is older than the one control holds
	// (Runner.Generation), and nothing of its report was kept: Placement's
	// 409. Two reports of one runner can cross on the wire.
	Stale bool
	// Changed: the beat changed what a client reads of the runner's CLIs
	// (sameCLIs), or stamped them reported for the first time since the
	// runner started. Control records runner.reported on it, so a client
	// reads the report again now rather than at its next poll.
	Changed bool
	// Named: the beat's report named the runner's machine for the first time
	// on its row, so the row is now listed as that machine (machines.go).
	// Control records runner.enrolled on it for a row whose sign-in named
	// none.
	Named bool
}

// sameCLIs says rows a and b read the same to a client: each row's name,
// whether it is found, its version, its login and its models. Plan readings
// and when the models were read are left out, so a reading taken again
// changes nothing.
func sameCLIs(a, b []harness.Report) bool {
	return slices.EqualFunc(a, b, func(x, y harness.Report) bool {
		return x.Name == y.Name && x.Installed == y.Installed && x.Version == y.Version &&
			x.Login == y.Login && slices.Equal(x.Models, y.Models)
	})
}

// RunnerBeat records a heartbeat of a runner that speaks control's protocol:
// it marks the runner seen with its labels and probe interval, and
// clears any refusal kept on it (RunnerRefused). A report newer than the one
// held replaces it; each row's Since moves only when its login value
// changed. A probed beat (Beat.Probed) whose generation control then holds
// stamps it reported now; no other beat does, and a report with no CLI rows
// from a beat that is not probed (a runner that has not probed since it
// started) clears the stamp. A newer generation with no
// report is asked for (Ask). An older generation, or a report of the
// generation held, is refused (Stale).
func (q *Queue) RunnerBeat(runnerID string, b Beat) (BeatAnswer, error) {
	var ans BeatAnswer
	err := q.tx(func(tx *sql.Tx) error {
		var held int64
		var caps, since, folderSince sql.NullString
		var wasReported sql.NullInt64
		// A retired sign-in's beat is refused, though its token was looked up
		// before its retirement: it writes nothing (machines.go).
		var team string
		err := tx.QueryRow(`SELECT team, generation, caps, since, folder_since, reported FROM runners WHERE id = ? AND removed IS NULL`, runnerID).Scan(&team, &held, &caps, &since, &folderSince, &wasReported)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("queue: read runner: %w", err)
		}
		now := q.now()
		if _, err := tx.Exec(`UPDATE runners SET seen = ?, probe_ms = ?, protocol = 0, protocol_at = NULL WHERE id = ?`,
			nanos(now), b.ProbeEvery.Milliseconds(), runnerID); err != nil {
			return fmt.Errorf("queue: write runner: %w", err)
		}
		if b.Labels != nil {
			lb, _ := json.Marshal(b.Labels)
			if _, err := tx.Exec(`UPDATE runners SET labels = ? WHERE id = ?`, string(lb), runnerID); err != nil {
				return fmt.Errorf("queue: write runner: %w", err)
			}
		}
		switch {
		case b.Generation == 0:
		case b.Generation < held, b.Report != nil && b.Generation == held:
			// A full report must be newer than the one held: each generation
			// names one body (the runner sends every full report as a new
			// one), so an equal one is a second body under the same number,
			// such as a delayed report of the process before a restart
			// (found in review 2026-12-02).
			ans.Stale = true
		case b.Report != nil:
			var old Capabilities
			if caps.Valid {
				_ = json.Unmarshal([]byte(caps.String), &old)
			}
			// A report never moves the sign-in to another machine
			// (machines.go): it keeps the machine it signed in as.
			named, err := reportMachineTx(tx, team, runnerID, old.Machine, b.Report)
			if err != nil {
				return err
			}
			ans.Named = named
			next := nextSince(old.CLIs, sinceOf(since), b.Report.CLIs, now)
			sb, _ := json.Marshal(sinceNanos(next))
			fb, _ := json.Marshal(sinceNanos(nextFolderSince(old.Folders, sinceOf(folderSince), b.Report.Folders, now)))
			cb, _ := json.Marshal(b.Report)
			// A report with no CLI rows comes from a runner that has not
			// probed since it started (a probe has a row for every
			// harness): its rows are not known yet, so the report is not
			// reported either, though the last process's stamp was fresh.
			// reported_at absent is how a client tells "not reported yet"
			// from "reported, unknown" (#222, #303).
			unprobed := !b.Probed && len(b.Report.CLIs) == 0
			if _, err := tx.Exec(`UPDATE runners SET caps = ?, generation = ?, since = ?, folder_since = ?,
				reported = CASE WHEN ? THEN ? WHEN ? THEN NULL ELSE reported END WHERE id = ?`,
				string(cb), b.Generation, string(sb), string(fb), b.Probed, nanos(now), unprobed, runnerID); err != nil {
				return fmt.Errorf("queue: write runner: %w", err)
			}
			ans.Changed = !sameCLIs(old.CLIs, b.Report.CLIs) || (b.Probed && !wasReported.Valid)
			if err := stampHomes(tx, runnerID, b.HomesProbed, now); err != nil {
				return err
			}
		case b.Generation == held && !b.Probed:
			if err := stampHomes(tx, runnerID, b.HomesProbed, now); err != nil {
				return err
			}
		case b.Generation == held:
			if _, err := tx.Exec(`UPDATE runners SET reported = ? WHERE id = ?`, nanos(now), runnerID); err != nil {
				return fmt.Errorf("queue: write runner: %w", err)
			}
			ans.Changed = !wasReported.Valid
			if err := stampHomes(tx, runnerID, b.HomesProbed, now); err != nil {
				return err
			}
		default:
			ans.Ask = true
		}
		ans.Runner, err = scanRunner(tx.QueryRow(`SELECT `+runnerCols+` FROM runners WHERE id = ?`, runnerID))
		if err != nil {
			return fmt.Errorf("queue: read runner: %w", err)
		}
		return nil
	})
	if err == nil {
		q.wake()
	}
	return ans, err
}

// stampHomes stamps runnerID's logins rows reported now, when the beat
// carried a probe of its agent homes (Beat.HomesProbed) and control holds
// its generation: their own age, never the CLI rows'.
func stampHomes(tx *sql.Tx, runnerID string, probed bool, now time.Time) error {
	if !probed {
		return nil
	}
	if _, err := tx.Exec(`UPDATE runners SET homes_reported = ? WHERE id = ?`, nanos(now), runnerID); err != nil {
		return fmt.Errorf("queue: write runner: %w", err)
	}
	return nil
}

// RunnerRefused keeps on a runner that its last call was refused for
// speaking an older runner protocol: it is seen (the machine is there), and
// its report reads unknown (ReasonOlderAgentBus) until a call in control's
// protocol clears it. ProtocolAt stays at the first refusal of that
// protocol, so a page says since when.
func (q *Queue) RunnerRefused(runnerID string, protocol int) error {
	now := nanos(q.now())
	_, err := q.db.Exec(`UPDATE runners SET seen = ?, protocol_at = CASE WHEN protocol = ? AND protocol_at IS NOT NULL THEN protocol_at ELSE ? END,
		protocol = ? WHERE id = ? AND removed IS NULL`, now, protocol, now, protocol, runnerID)
	if err != nil {
		return fmt.Errorf("queue: write runner: %w", err)
	}
	return nil
}

// RunnerSeen marks a runner seen and nothing else: the heartbeat of a
// runner of an older protocol, which names none, so it neither keeps nor
// clears a refusal (RunnerRefused).
func (q *Queue) RunnerSeen(runnerID string) error {
	if _, err := q.db.Exec(`UPDATE runners SET seen = ? WHERE id = ? AND removed IS NULL`, nanos(q.now()), runnerID); err != nil {
		return fmt.Errorf("queue: write runner: %w", err)
	}
	return nil
}

// nextSince is each new row's Since: kept from before when the row was
// there with the same login value (and installed the same), else now.
func nextSince(old []harness.Report, since map[string]time.Time, rows []harness.Report, now time.Time) map[string]time.Time {
	was := map[string]harness.Report{}
	for _, o := range old {
		was[o.Name] = o
	}
	out := make(map[string]time.Time, len(rows))
	for _, row := range rows {
		o, ok := was[row.Name]
		if t, kept := since[row.Name]; ok && kept && o.Installed == row.Installed && o.Login == row.Login {
			out[row.Name] = t
			continue
		}
		out[row.Name] = now
	}
	return out
}

// nextFolderSince is each folder row's Since in a new report: kept from
// before when the row was there, else now. A folder the report no longer
// holds is gone from control with it (3.1a): the report is replaced whole.
func nextFolderSince(old []FolderInfo, since map[string]time.Time, rows []FolderInfo, now time.Time) map[string]time.Time {
	was := make(map[string]bool, len(old))
	for _, o := range old {
		was[o.Ref] = true
	}
	out := make(map[string]time.Time, len(rows))
	for _, row := range rows {
		if t, kept := since[row.Ref]; was[row.Ref] && kept {
			out[row.Ref] = t
			continue
		}
		out[row.Ref] = now
	}
	return out
}

// sinceOf reads the since column: each row's time, in nanoseconds.
func sinceOf(s sql.NullString) map[string]time.Time {
	if !s.Valid {
		return nil
	}
	var ns map[string]int64
	if json.Unmarshal([]byte(s.String), &ns) != nil {
		return nil
	}
	out := make(map[string]time.Time, len(ns))
	for k, v := range ns {
		out[k] = fromNanos(v)
	}
	return out
}

// sinceNanos is the since column's shape of m.
func sinceNanos(m map[string]time.Time) map[string]int64 {
	out := make(map[string]int64, len(m))
	for k, v := range m {
		out[k] = nanos(v)
	}
	return out
}
