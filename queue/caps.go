package queue

// What a runner can do, and the folders it owns. A runner reports them at
// enroll and on its heartbeat; Take routes a job only to a runner that can
// run it. plans/IDENTITIES.md in the notes says who issues each id.

import (
	"database/sql"
	"fmt"
	"regexp"
	"time"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/policy"
)

// Capabilities is what one runner reports of itself. Runners hold no
// secrets: which credential an agent uses is the control plane's business,
// so none is listed here.
type Capabilities struct {
	OS   string `json:"os,omitempty"`
	Arch string `json:"arch,omitempty"`
	// Isolation was the names of the isolation backends the build knew,
	// retired in 0.6.11 for what the runner found it can do (Copies, and
	// each folder's Method). A runner of an earlier 0.6.11 build still
	// sends it, and the runner-wire decode is strict, so control accepts
	// the key and keeps nothing of it (Retired).
	Isolation Retired `json:"isolation,omitzero" doc:"Retired in 0.6.11: see copies and each folder's method."`
	// Copies is how this machine makes a copy of a folder, as its runner
	// found (DESIGN_0_6_11 3.1b). Nil from a runner before it.
	Copies *CopiesReport `json:"copies,omitempty"`
	// Storage is what the runner's own folder holds, by kind, and the free
	// space on its disk (storage.go). Nil from a runner before protocol 16,
	// and until its first walk of the folder ends.
	Storage *StorageReport `json:"storage,omitempty"`
	// CLIs: one row per registry CLI (and, from 0.7.1, per custom agent,
	// named CUSTOM_ and its name): installed, its version, and whether it is
	// logged in. Nil until the runner's first probe has ended. Protocol 9
	// renamed harnesses to clis; a runner of 8 is refused before its body is
	// read (jobs.ProtocolVersion), so no old key is kept.
	CLIs []harness.Report `json:"clis,omitempty"`
	// Logins: for each agent home on the machine that holds a tool's config
	// folder, whether the tool is signed in there on the home's own login
	// (homelogins.go). Nil from a runner before protocol 18, which sends it
	// only to a control of 18 or more, and before its first probe of homes.
	Logins []HomeLogin `json:"logins,omitempty"`
	// Inventory is what the runner can run at once, per class (report.go).
	// Absent from a runner's enroll, before its first report.
	Inventory *Inventory `json:"inventory,omitempty"`
	// Machine: the id of the runner's machine (con_ and 16 hex digits), the
	// id of the folders it holds. A job that names it goes to this runner
	// only. Folders are those folders, at most MaxFolders.
	Machine string       `json:"machine,omitempty"`
	Folders []FolderInfo `json:"folders,omitempty"`
	// Sandbox was a runner's report of the whole-agent wall, retired on
	// 2026-11-22 for each vendor's per-command sandbox. compat 0.6.5: drop
	// sandbox. A runner of a build before 0.6.5 still sends it, and the
	// runner-wire decode is strict, so control accepts the key and keeps
	// nothing of it (Retired).
	Sandbox Retired `json:"sandbox,omitzero" doc:"Retired in 0.6.5. A runner of an older build sends its report of the whole-agent wall here; control ignores it."`
	// Scratch says the runner makes the scratch folder of a session with no
	// working folder (protocol 21). A runner of an older build says nothing of
	// it and refuses such a turn, so it is never handed one (scratchTake).
	Scratch bool `json:"scratch,omitempty"`
	// Wall is the runner's last probe of the wall it can put around a turn's
	// processes (package wall, plans/DESIGN_one_wall.md). Nil until its
	// first wall probe ends, and from a runner of a build before 0.6.9, which
	// never takes a walled job (wallTake).
	Wall *WallReport `json:"wall,omitempty"`
	// Role was RoleConnector for a connector of a build before 0.5. A
	// runner stored with it is listed as such; none may report it now.
	Role string `json:"role,omitempty"`
	// Finishing says the runner was told to stop and lets the jobs it took
	// end first, taking no new one (runner.Config.Retire): agentbus up's
	// built-in runner when up starts from another build, and agentbus runner
	// -finish-within on SIGTERM. The runner reports it; control hands such a
	// runner no job and answers its takes at once (TakesJobs). Nil from
	// a runner that is not finishing.
	Finishing *Finishing `json:"finishing,omitempty"`
}

// Finishing is a runner's report that it is finishing (Capabilities.Finishing).
type Finishing struct {
	Turns int `json:"turns" doc:"How many turns it still runs: it stops once they have ended. 0 once the last has."`
}

// FinishingNow is what rn's runner reported of its finishing, while it is
// online (seen within RunnerFresh of now), else nil: a runner that left is
// finishing nothing. The runner reports it; control only reads it, for its
// row in GET /api/v0/runners and for the turns that wait for its machine.
func (rn Runner) FinishingNow(now time.Time) *Finishing {
	if rn.Caps == nil || rn.Caps.Finishing == nil || now.Sub(rn.Seen) > RunnerFresh {
		return nil
	}
	f := *rn.Caps.Finishing
	return &f
}

// TakesJobs says the runner that reported c asks for jobs: every runner but
// one that is finishing. Control reads it at every take and decides nothing
// of it.
func (c *Capabilities) TakesJobs() bool {
	return c == nil || c.Finishing == nil
}

// WallReport is what a runner's probe of its wall found. Levels are the
// walls it can build now: the levels its build knows, when the probe held a
// write outside the wall. Problem says why it can build none, in fixed
// wording; empty when the probe passed. NoSockets says its walls close Unix
// sockets (wall.Result.NoSockets).
type WallReport struct {
	Engine    string   `json:"engine"`
	Version   string   `json:"version,omitempty"`
	Levels    []string `json:"levels,omitempty"`
	Problem   string   `json:"problem,omitempty"`
	NoSockets bool     `json:"no_sockets,omitempty"`
	// InPlace says the runner's build puts a wall around a turn in the folder
	// as it is, too (protocol 20), whether or not it can build one now. A
	// runner of an older build says nothing of it: it runs every such turn
	// with no wall, so it is never handed one that has the box (wallTake).
	InPlace bool `json:"in_place,omitempty"`
}

// Retired is a key a runner of an older build still sends: a strict decode
// accepts it, nothing of it is read or kept, and it is never sent.
type Retired struct{}

// UnmarshalJSON reads nothing.
func (*Retired) UnmarshalJSON([]byte) error { return nil }

// IsZero is always true, so omitzero never sends the key.
func (Retired) IsZero() bool { return true }

// RoleConnector is the Capabilities.Role of a connector of a build before
// 0.5, when a machine's folders had a program of their own.
const RoleConnector = "connector"

// FolderInfo is one folder a runner holds, as control may know it: its
// reference and the last part of its path. The path itself stays on the
// runner's machine.
type FolderInfo struct {
	Ref  string `json:"ref"`
	Name string `json:"name"`
	// Method and Fallback: how a new copy of the folder was made on its
	// machine, before 0.7.7. No runner of this version sends them.
	Method   string `json:"method,omitempty"`
	Fallback string `json:"fallback,omitempty"`
	// Used is when a job last named the folder on its machine. Missing:
	// the folder is no longer there, so it has no method; its machine
	// drops it MissingFor after (folders.Tidy).
	Used    *time.Time `json:"used,omitempty"`
	Missing bool       `json:"missing,omitempty"`
}

// CopiesReport is how a machine makes copies, as its runner found: whether
// it can mount an overlay, and when not, why.
type CopiesReport struct {
	Overlay    bool   `json:"overlay" doc:"Retired in 0.7.7 with Copy: no runner reports it."`
	OverlayWhy string `json:"overlay_why,omitempty" doc:"Retired in 0.7.7 with Copy: no runner reports it."`
}

// MaxFolders bounds the folders one runner reports.
const MaxFolders = 1000

// Shapes of the ids a runner issues for its machine and its folders.
var (
	ConnectorShape = regexp.MustCompile(`^con_[0-9a-f]{16}$`)
	FolderRefShape = regexp.MustCompile(`^fld_[0-9a-f]{16}$`)
	labelShape     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,63}$`)
)

// LabelOK says a label is 1 to 64 of A-Z, a-z, 0-9 and . _ : -, starting with a
// letter or digit.
func LabelOK(l string) bool { return labelShape.MatchString(l) }

// Check says what is wrong with c, or "".
func (c Capabilities) Check() string {
	mid := c.Machine
	if mid != "" && !ConnectorShape.MatchString(mid) {
		return "capabilities.machine must be con_ and 16 hex digits"
	}
	if c.Role != "" {
		return "agentbus connector was retired in 0.5: run agentbus runner on the folder's machine, with the same data folder"
	}
	if len(c.Folders) > MaxFolders || len(c.CLIs) > 64 || len(c.OS) > 32 || len(c.Arch) > 32 {
		return "capabilities lists too much"
	}
	if len(c.Folders) > 0 && mid == "" {
		return "capabilities.folders need capabilities.machine"
	}
	for _, f := range c.Folders {
		if !FolderRefShape.MatchString(f.Ref) || len(f.Name) > 255 || len(f.Method) > 32 || len(f.Fallback) > 1024 {
			return "each folder needs ref fld_ and 16 hex digits, a name of at most 255 bytes, a method of at most 32 and a fallback of at most 1024"
		}
	}
	if msg := checkCLIs(c.CLIs); msg != "" {
		return msg
	}
	if msg := checkLogins(c.Logins); msg != "" {
		return msg
	}
	if msg := c.Inventory.check(); msg != "" {
		return msg
	}
	if c.Copies != nil && len(c.Copies.OverlayWhy) > 1024 {
		return "capabilities.copies.overlay_why is at most 1024 bytes"
	}
	if msg := c.Storage.check(); msg != "" {
		return msg
	}
	if f := c.Finishing; f != nil && (f.Turns < 0 || f.Turns > 1<<16) {
		return "capabilities.finishing.turns must be 0 to 65536"
	}
	if w := c.Wall; w != nil {
		if len(w.Engine) > 32 || len(w.Version) > 64 || len(w.Problem) > 512 || len(w.Levels) > 16 {
			return "capabilities.wall lists too much"
		}
		for _, l := range w.Levels {
			if len(l) > 32 {
				return "a wall level's name is at most 32 bytes"
			}
		}
	}
	return ""
}

// RunnerFresh is how recently a runner must have been seen for its report
// to count when Take decides whether some runner has a job's harness.
const RunnerFresh = time.Minute

// harnessTake is Take's harness rule for a job j and runner r: a session's
// first job on a harness goes to a runner that reports it found. When no
// runner that could take the job (seen within RunnerFresh, on the job's
// machine, with every label it asks for) does, or this runner has not
// reported yet, any runner may take it, and its engine refuses it with how
// to install the program, as on one machine. A job of a known session goes
// to its copy's machine whatever it reports.
const harnessTake = `(j.session IS NOT NULL AND EXISTS (SELECT 1 FROM copies s WHERE s.id = COALESCE(NULLIF(json_extract(j.spec, '$.workspace'), ''), j.session) AND s.team = j.team))
	OR COALESCE(json_extract(j.spec, '$.agent'), '') = ''
	OR json_extract(r.caps, '$.clis') IS NULL
	OR EXISTS (SELECT 1 FROM json_each(r.caps, '$.clis') h
		WHERE json_extract(h.value, '$.name') = json_extract(j.spec, '$.agent') AND json_extract(h.value, '$.installed'))
	OR NOT EXISTS (SELECT 1 FROM runners o, json_each(o.caps, '$.clis') h WHERE o.team = j.team AND o.seen >= ? AND o.removed IS NULL
		AND json_extract(h.value, '$.name') = json_extract(j.spec, '$.agent') AND json_extract(h.value, '$.installed')
		AND (COALESCE(json_extract(j.spec, '$.machine'), '') = '' OR json_extract(j.spec, '$.machine') = json_extract(o.caps, '$.machine'))
		AND NOT EXISTS (SELECT 1 FROM json_each(j.spec, '$.labels') l WHERE l.value NOT IN (SELECT value FROM json_each(o.labels))))`

// machineTake: a job that names a machine (spec.machine) goes to the runner
// on that machine and no other. A session runs on the machine that holds its
// folder. One exception keeps a session made before 0.5 going: a next job of
// a session whose copy another machine holds (its first turn was built there
// from a snapshot) stays with that machine (copyHeldBy). Folder jobs never take it:
// one is always the folder's own machine's.
var machineTake = `COALESCE(json_extract(j.spec, '$.machine'), '') = ''
	OR json_extract(j.spec, '$.machine') = json_extract(r.caps, '$.machine')
	OR (j.kind NOT IN ` + folderKinds + ` AND EXISTS (SELECT 1 FROM copies s WHERE s.id = COALESCE(NULLIF(json_extract(j.spec, '$.workspace'), ''), j.session) AND s.team = j.team AND ` + copyHeldBy("s", "r") + `))`

// folderKinds are the jobs a runner does to its machine's folders, not in a
// session's copy: they take a runner's folder places (Take), not its turn
// places, so a folder check never waits behind running turns.
const folderKinds = `('folder','home','processes')`

// FolderCapacity is how many folder jobs (folderKinds) a runner of this
// build runs at once, besides its turns, and reports as its
// inventory.folder_jobs; Take reads each runner's own report
// (Capabilities.folderPlaces). Applies of one folder take turns (package
// connector).
const FolderCapacity = 4

// SpaceShape is an old copy's id on its runner: a job id.
var SpaceShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// inCopy says a turn job is one of a copy (or a worktree) an older build queued:
// it asks for the wall, and is refused before it runs (WorksInCopy).
const inCopy = `(COALESCE(json_extract(j.spec, '$.isolate'), 0) != 0
	OR COALESCE(json_extract(j.spec, '$.repo'), '') != '' OR COALESCE(json_extract(j.spec, '$.repo_ref'), '') != '')`

// boxInPlace says a turn job runs in the box in the folder as it is: not in a
// copy, and it does not ask for no box (NoBox). A job that says nothing of the
// box is one.
// A turn in a boxed scratch is one whatever it asks (NoBox).
var boxInPlace = `(j.kind = 'turn' AND NOT ` + inCopy + ` AND (COALESCE(json_extract(j.spec, '$.agent_box'), '') != '` + policy.BoxNone + `' OR ` + scratchBoxed("j") + `))`

// wallOf is the wall a job's turn runs in, from the job itself: the Copy wall
// for every turn in a copy, and for a turn in the box in the folder as it is:
// the rule create stamps as spec.wall (WallOf). It is read
// from the job's own fields, never the stamp, so a job queued before the stamp
// existed (by a build before 0.6.9, then taken again after a lapsed attempt,
// or found again by an idempotent retry) needs the wall all the same (found
// in review 2026-11-28).
var wallOf = `(CASE WHEN ` + boxInPlace + ` OR j.kind = 'turn' AND ` + inCopy + ` THEN '` + WallCopy + `' ELSE '' END)`

// wallTake: a job whose turn runs in a wall (wallOf) goes to a runner whose
// last wall probe lists that level. When no runner that could take the job
// (seen within RunnerFresh, on the job's machine, with every label it asks
// for) lists it, a runner that reported a wall probe at all may take it, and
// refuses it with the probe's reason, so the turn ends failed with it. A
// runner that reported no probe (one of a build before 0.6.9, which does not
// know the field, or one whose first probe has not ended) never takes a
// walled job: it would run the turn without the wall. A turn in the box in the
// folder as it is (boxInPlace) goes, by both rules, only to a runner whose
// build walls such a turn (WallReport.InPlace), so on a machine whose runner
// is older it waits until the runner is updated. Its parameter is the
// freshness cut, as harnessTake's.
var wallTake = wallOf + ` = ''
	OR (NOT ` + boxInPlace + ` OR COALESCE(json_extract(r.caps, '$.wall.in_place'), 0) != 0) AND (
	EXISTS (SELECT 1 FROM json_each(r.caps, '$.wall.levels') l WHERE l.value = ` + wallOf + `)
	OR (json_extract(r.caps, '$.wall') IS NOT NULL AND NOT EXISTS (SELECT 1 FROM runners o, json_each(o.caps, '$.wall.levels') l
		WHERE o.team = j.team AND o.seen >= ? AND o.removed IS NULL AND l.value = ` + wallOf + `
		AND (NOT ` + boxInPlace + ` OR COALESCE(json_extract(o.caps, '$.wall.in_place'), 0) != 0)
		AND (COALESCE(json_extract(j.spec, '$.machine'), '') = '' OR json_extract(j.spec, '$.machine') = json_extract(o.caps, '$.machine'))
		AND NOT EXISTS (SELECT 1 FROM json_each(j.spec, '$.labels') x WHERE x.value NOT IN (SELECT value FROM json_each(o.labels))))))`

// labelsTake: a job with labels goes only to a runner with every one.
const labelsTake = `NOT EXISTS (SELECT 1 FROM json_each(j.spec, '$.labels') l
	WHERE l.value NOT IN (SELECT value FROM json_each(r.labels)))`

// Folders is every folder the team's runners report, by runner, newest
// report first: control keeps no list of its own (DESIGN_0_6_11 3.1a). A
// folder (its machine and reference) reported by two runners is listed once,
// from the one seen last. Equal paths on two machines have one reference,
// and are two folders. A report that does not hold now (Runner.ReportState)
// lists its folders with the reason, as its CLIs read unknown. Each row is
// the runner's own (Runner.FolderRows).
func (q *Queue) Folders(team string) ([]RunnerFolder, error) {
	all, err := q.Runners(team)
	if err != nil {
		return nil, err
	}
	now := q.now()
	sections := make([][]RunnerFolder, len(all))
	for i, r := range all {
		sections[i] = r.FolderRows(now)
	}
	return UniqueFolders(sections), nil
}

// UniqueFolders is the folders of runners' reports, each its folders
// section, in their order, each machine's folder once: from the first
// report that holds it.
func UniqueFolders(sections [][]RunnerFolder) []RunnerFolder {
	out := []RunnerFolder{}
	seen := map[string]bool{}
	for _, fs := range sections {
		for _, f := range fs {
			key := f.Machine + "/" + f.Ref
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, f)
		}
	}
	return out
}

// FolderRows is the folders section of r's report as control reads it at
// now: one row per folder it reports, with when it first appeared, the
// report's age and, when the report does not hold now, why.
func (r Runner) FolderRows(now time.Time) []RunnerFolder {
	out := []RunnerFolder{}
	if r.Caps == nil {
		return out
	}
	reason, _ := r.ReportState(now)
	var reported *time.Time
	if !r.Reported.IsZero() {
		t := r.Reported
		reported = &t
	}
	mid := r.Caps.Machine
	for _, f := range r.Caps.Folders {
		rf := RunnerFolder{Ref: f.Ref, Name: f.Name, Machine: mid, Runner: mid, Method: f.Method, Fallback: f.Fallback, Used: f.Used, Missing: f.Missing, ReportedAt: reported, Reason: reason}
		if t, ok := r.FolderSince[f.Ref]; ok {
			rf.Since = &t
		}
		out = append(out, rf)
	}
	return out
}

// RunnerFolder is one folder in Folders: a row of its machine's report.
type RunnerFolder struct {
	Ref     string `json:"ref" doc:"The folder's reference: name it as folder_ref."`
	Name    string `json:"name" doc:"The last part of the folder's path, for a screen. The path stays on the folder's machine."`
	Machine string `json:"machine" doc:"The machine that holds the folder (con_ and 16 hex digits): a session in it names it as machine, and runs there."`
	Runner  string `json:"runner" doc:"The machine whose runner reported it, by its id: the same as machine, as GET /api/v0/runners names it."`
	// Method and Fallback are the machine's own choice (FolderInfo).
	Method   string     `json:"method,omitempty" doc:"Retired in 0.7.7 with Copy: no runner reports it."`
	Fallback string     `json:"fallback,omitempty" doc:"Retired in 0.7.7 with Copy: no runner reports it."`
	Used     *time.Time `json:"used,omitempty" doc:"When a job last named the folder (a turn), or it was last added, by its machine's clock. A folder not used for 30 days is not listed; it stays protected on its machine."`
	Missing  bool       `json:"missing,omitempty" doc:"True when the folder is no longer there on its machine, so a screen says folder missing, and a new session does not offer it. Its machine forgets it after 7 days missing; added again, it gets the same reference."`
	// Since, ReportedAt and Reason read the row as a CLI's row is read
	// (report.go): by control's clock, and stale by the one rule.
	Since      *time.Time `json:"since,omitempty" doc:"When the folder first appeared in its machine's report, by control's clock. Absent for a folder reported before control kept the time."`
	ReportedAt *time.Time `json:"reported_at,omitempty" doc:"When the machine's report was last confirmed by a probe, by control's clock: the report's age."`
	Reason     string     `json:"reason,omitempty" doc:"Empty while the machine's report holds. Else why it may no longer be true: stale (no probe for 3 intervals), not_reported (no probe yet) or older_agentbus (the machine runs an older AgentBus)."`
}

// MachineSeen says whether a runner on the machine of this id (one that
// reports it as its machine) asked for work within RunnerFresh. A
// connected one asks about once a second, so one not seen that long is
// gone: its folders' checks wait for nothing.
func (q *Queue) MachineSeen(team, machine string) (bool, error) {
	var n int
	err := q.db.QueryRow(`SELECT COUNT(*) FROM runners WHERE team = ? AND seen >= ? AND removed IS NULL
		AND COALESCE(json_extract(caps, '$.role'), '') = '' AND json_extract(caps, '$.machine') = ?`,
		team, nanos(q.now().Add(-RunnerFresh)), machine).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("queue: read runners: %w", err)
	}
	return n > 0, nil
}

// Runners is every runner of the team not removed, newest seen first.
func (q *Queue) Runners(team string) ([]Runner, error) {
	rows, err := q.db.Query(`SELECT `+runnerCols+` FROM runners WHERE team = ? AND removed IS NULL ORDER BY seen DESC, id`, team)
	if err != nil {
		return nil, fmt.Errorf("queue: read runners: %w", err)
	}
	defer rows.Close()
	var out []Runner
	for rows.Next() {
		r, err := scanRunner(rows)
		if err != nil {
			return nil, fmt.Errorf("queue: read runners: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// addColumns adds the columns a queue made by an earlier build lacks:
// runners.caps, runners.removed, sessions.snapshot and jobs.turn. The first
// three start empty.
// jobs.turn is filled for the turn and review jobs made before it: the id of
// the attempt that started the turn, which was the turn's id then, or a new
// id for a job whose turn no runner has started.
func addColumns(db *sql.DB) error {
	for _, c := range []struct{ table, column, decl string }{
		{"runners", "caps", "TEXT"},
		{"runners", "removed", "INTEGER"},
		{"copies", "snapshot", "TEXT NOT NULL DEFAULT ''"},
		{"jobs", "turn", "TEXT"},
		{"ons", "idem_key", "TEXT NOT NULL DEFAULT ''"},
		{"ons", "chain", "TEXT"},
		{"attempts", "rules", "TEXT"},
		{"attempts", "settings", "TEXT"},
		{"ons", "asked", "INTEGER"},
		{"ons", "limits", "TEXT"},
		{"jobs", "tree", "TEXT"},
		{"jobs", "not_before", "INTEGER"},
		{"jobs", "idem_scope", "TEXT NOT NULL DEFAULT ''"},
		{"ons", "action", "TEXT"},
		{"ons", "cursor", "INTEGER"},
		{"ons", "filter", "TEXT"},
		{"ons", "report", "TEXT"},
		{"ons", "held", "TEXT"},
		{"runners", "generation", "INTEGER NOT NULL DEFAULT 0"},
		{"runners", "reported", "INTEGER"},
		{"runners", "probe_ms", "INTEGER NOT NULL DEFAULT 0"},
		{"runners", "since", "TEXT"},
		{"runners", "folder_since", "TEXT"},
		{"runners", "protocol", "INTEGER NOT NULL DEFAULT 0"},
		{"runners", "protocol_at", "INTEGER"},
		// 0.7.1: when a beat last carried the runner's probe of agent homes
		// (protocol 18, homelogins.go).
		{"runners", "homes_reported", "INTEGER"},
		{"attempts", "own_login", "INTEGER"},
		// 0.7.1: the turn runs on its agent home's own login (Attempt.HomeLogin).
		{"attempts", "home_login", "INTEGER"},
		// 0.7.1: why the attempt's turn cannot start, pinned with its login (LoginChoice).
		{"attempts", "login_refused", "TEXT"},
		// 0.6.11: turns at once, set on the machine's row (atonce.go). NULL is
		// the machine's default.
		{"runners", "at_once", "INTEGER"},
		// 0.6.14: the job's end number (endNumbers). A development build of
		// 0.6.14 also added jobs.input_required, an agent's own mark of its
		// turn; no build reads it now, and a turn it marked reads its job's
		// state (his call, 2026-12-08). It is kept, not dropped.
		{"jobs", "end_seq", "INTEGER"},
		// 0.6.15: the owner whose authority the job acts with (Job.Owner).
		// The jobs made before it are given the queue's owner (giveOwner).
		{"jobs", "owner", "TEXT NOT NULL DEFAULT ''"},
		// 0.6.15: a steer's note names its job, its message and who sent
		// it (notes.go).
		{"notes", "job", "TEXT"},
		{"notes", "message", "TEXT"},
		{"notes", "sender", "TEXT"},
		{"notes", "claimed", "TEXT"},
		// 0.7.3: an attempt keeps the lines its turn started with (live.go).
		{"attempts", "lines", "TEXT"},
		// 0.7.2: what the record does not hold yet, and why an on ended
		// (due.go).
		{"jobs", "asked_due", "INTEGER"},
		{"jobs", "taken_due", "INTEGER"},
		{"ons", "made_due", "INTEGER"},
		{"ons", "off_due", "INTEGER"},
		{"ons", "off_why", "TEXT"},
		// 0.7.6: a timer (timer.go).
		{"ons", "timer", "TEXT"},
		{"ons", "due", "INTEGER"},
		{"ons", "skipped", "TEXT"},
		{"ons", "skip_due", "INTEGER"},
		// 0.7.2: the machines' facts the record does not hold yet (due.go,
		// gone.go): a request to join and its end, and a runner gone, when
		// control found it so (gone, cleared when it asks again; went keeps
		// it), and back, when it asked again. A runner quiet at the upgrade
		// is told gone once.
		{"logins", "asked_due", "INTEGER"},
		{"logins", "over_due", "INTEGER"},
		// 1 once its runner.asked was marked: only such a request's end
		// is told (due.go).
		{"logins", "asked", "INTEGER"},
		{"runners", "gone", "INTEGER"},
		{"runners", "went", "INTEGER"},
		{"runners", "back", "INTEGER"},
		{"runners", "gone_due", "INTEGER"},
		{"runners", "back_due", "INTEGER"},
		// When a sign-in that named no machine first named one, and its
		// mark (runner.enrolled).
		{"runners", "named", "INTEGER"},
		{"runners", "named_due", "INTEGER"},
		// 0.7.7: a scratch's mark, written once as it is made (scratch.go,
		// scratchBoxed). A scratch made before it is unmarked, as it was.
		{"copies", "boxed", "INTEGER NOT NULL DEFAULT 0"},
	} {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, c.table, c.column).Scan(&n); err != nil {
			return fmt.Errorf("queue: read tables: %w", err)
		}
		if n > 0 {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE ` + c.table + ` ADD COLUMN ` + c.column + ` ` + c.decl); err != nil {
			return fmt.Errorf("queue: add %s.%s: %w", c.table, c.column, err)
		}
		if c.table == "ons" && c.column == "asked" {
			// An on made before 0.6.x said it counted as asked work by holding a
			// chain, a copy of its maker's tree; the flag replaces it.
			if _, err := db.Exec(`UPDATE ons SET asked = 1 WHERE chain IS NOT NULL`); err != nil {
				return fmt.Errorf("queue: add ons.asked: %w", err)
			}
		}
		if c.table == "jobs" && c.column == "tree" {
			// A turn job made before trees were recorded belongs to the tree its
			// chain names, or, for the person's own turn, its session's.
			if _, err := db.Exec(`UPDATE jobs SET tree = COALESCE(json_extract(links, '$.chain.root'), session)
				WHERE kind = 'turn' AND tree IS NULL`); err != nil {
				return fmt.Errorf("queue: fill jobs.tree: %w", err)
			}
		}
		if c.column == "turn" {
			// The attempt that started the turn named it then. Expiry clears
			// jobs.attempt, so the attempt is found by its turn.created.
			if _, err := db.Exec(`UPDATE jobs SET turn = COALESCE(
					(SELECT a.id FROM attempts a WHERE a.job = jobs.id AND EXISTS (SELECT 1 FROM attempt_events e
						WHERE e.attempt = a.id AND e.kind = 'turn.created') ORDER BY a.number DESC LIMIT 1),
					attempt, 't_' || lower(hex(randomblob(8))))
				WHERE turn IS NULL AND kind IN ('turn', 'review')`); err != nil {
				return fmt.Errorf("queue: fill jobs.turn: %w", err)
			}
		}
	}
	if err := endNumbers(db); err != nil {
		return err
	}
	if err := dueMarks(db); err != nil {
		return err
	}
	if _, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS jobs_turn ON jobs(turn) WHERE turn IS NOT NULL`); err != nil {
		return fmt.Errorf("queue: index jobs.turn: %w", err)
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS jobs_tree ON jobs(team, tree) WHERE tree IS NOT NULL`); err != nil {
		return fmt.Errorf("queue: index jobs.tree: %w", err)
	}
	// A workspace's jobs, by the workspace they run in (jobWorkspace): every
	// Get reads the workspace's head through it (workspaceOf), and without it
	// each read was a scan of every job's JSON (4 ms at 1,000 jobs, 870 of
	// them at a start). The queries name jobWorkspace itself, so SQLite
	// matches them to this index.
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS jobs_workspace ON jobs(team, (` + jobWorkspace + `), kind)`); err != nil {
		return fmt.Errorf("queue: index jobs by workspace: %w", err)
	}
	// A session's latest turn, whose state a session shows (LatestTurns):
	// one search per session, newest first.
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS jobs_session_latest ON jobs(team, session, kind, created)`); err != nil {
		return fmt.Errorf("queue: index jobs by session: %w", err)
	}
	// The ended jobs by when they were asked for: the turn list's page reads
	// the turns that ended before they started from its own time on
	// (NeverStarted), never every job the queue ever held (2026-12-08).
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS jobs_ended_created ON jobs(team, created) WHERE ended IS NOT NULL`); err != nil {
		return fmt.Errorf("queue: index ended jobs: %w", err)
	}
	// Whether a job was ever taken (Job.Taken, hidden): one search per job.
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS attempts_job ON attempts(job)`); err != nil {
		return fmt.Errorf("queue: index attempts by job: %w", err)
	}
	// A key's tree is read down its makers (AgentsBelow).
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS api_keys_made_by ON api_keys(team, made_by) WHERE made_by IS NOT NULL`); err != nil {
		return fmt.Errorf("queue: index keys by maker: %w", err)
	}
	// The turns a key is named on (OpenWork), never a scan of every job's JSON.
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS jobs_maker_key ON jobs(json_extract(links, '$.key_id')) WHERE turn IS NOT NULL`); err != nil {
		return fmt.Errorf("queue: index jobs by key: %w", err)
	}
	// GET /api/v0/sessions/{id}/messages/{message} finds a message's job by its id (JobByMessage).
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS jobs_message ON jobs(team, kind, json_extract(links, '$.message'))`); err != nil {
		return fmt.Errorf("queue: index jobs by message: %w", err)
	}
	// One job per idempotency key in its caller's scope (idem_scope, Asked):
	// the same key from two callers is two keys. It replaces jobs_key, one job
	// per key in the team, and is made after the column exists, as ons_idem.
	if _, err := db.Exec(`DROP INDEX IF EXISTS jobs_key`); err != nil {
		return fmt.Errorf("queue: drop index jobs_key: %w", err)
	}
	if _, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS jobs_scoped_key ON jobs(team, idem_scope, idem_key) WHERE idem_key IS NOT NULL`); err != nil {
		return fmt.Errorf("queue: index jobs by key: %w", err)
	}
	// One on per idempotency key (B15): added after the column exists, since a
	// fresh queue has it from the schema and an older one gets it from the ALTER
	// above. A partial index, so the empty key (an on with none) never collides.
	if _, err := db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS ons_idem ON ons(team, idem_key) WHERE idem_key != ''`); err != nil {
		return fmt.Errorf("queue: index ons.idem_key: %w", err)
	}
	// The ons over a session, by the session they watch, and the ons that
	// hold a result: the tick (FireWatchOns) finds the ons an event concerns,
	// and the ons it must check again, through these, never by reading every
	// on (#219). Made here, after the ALTERs that give filter and held.
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS ons_watched ON ons(team, (` + watchedSession + `)) WHERE subject = '' AND off IS NULL`); err != nil {
		return fmt.Errorf("queue: index ons by watched session: %w", err)
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS notes_held ON notes(team, job) WHERE claimed IS NOT NULL AND delivered IS NULL`); err != nil {
		return fmt.Errorf("queue: index the notes that are held: %w", err)
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS ons_held ON ons(team, created) WHERE held IS NOT NULL AND off IS NULL`); err != nil {
		return fmt.Errorf("queue: index ons holding a result: %w", err)
	}
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS ons_timers ON ons(team, due) WHERE due IS NOT NULL AND off IS NULL`); err != nil {
		return fmt.Errorf("queue: index timers: %w", err)
	}
	// The ons of an automation, those that ended too (AutomationOns).
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS ons_automation ON ons(team, json_extract(action, '$.automation')) WHERE action IS NOT NULL`); err != nil {
		return fmt.Errorf("queue: index ons by automation: %w", err)
	}
	// The live ons that deliver into a session, by that session: a held
	// result's check (waits) walks the session's asked work through them.
	// Through ons_live it read every live on for each session it walked, so
	// one held result over a coordinator with 1,240 asks cost 0.8 s a tick
	// (2026-12-08, the 99% CPU; TestWatchTickWalksOnlyTheAskedOns).
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS ons_into ON ons(team, session, event) WHERE off IS NULL`); err != nil {
		return fmt.Errorf("queue: index ons by the session they deliver into: %w", err)
	}
	// A queue from before the shared position: its live ons over a session
	// each kept their own cursor. The shared one starts at the lowest, so no
	// on misses an event; an on whose cursor is past an event skips it.
	if _, err := db.Exec(`INSERT OR IGNORE INTO watch_cursors(team, kind, seq)
		SELECT team, 'turn.ended', MIN(COALESCE(cursor, 0)) FROM ons
		WHERE subject = '' AND filter IS NOT NULL AND off IS NULL AND event = 'turn.completed' GROUP BY team`); err != nil {
		return fmt.Errorf("queue: start the shared record position: %w", err)
	}

	// B15: an on is deduped by its key only, so the pre-B15 one-on-per-subject
	// uniqueness is dropped — several ons may watch one turn. An older queue
	// that has the ons_subject index loses it here.
	if _, err := db.Exec(`DROP INDEX IF EXISTS ons_subject`); err != nil {
		return fmt.Errorf("queue: drop ons_subject: %w", err)
	}
	return nil
}

// The highest end number given, 0 before the first. The IS NOT NULL term
// lets the partial index jobs_end_seq serve MAX: without it SQLite reads
// every job, at every end (TestEndNumbersUseTheirIndex; CodeRabbit on 0.6.14
// part B).
const maxEndSQL = `SELECT COALESCE(MAX(end_seq), 0) FROM jobs WHERE end_seq IS NOT NULL`

// endNumbers gives every ended job its end number, and makes the triggers
// that give the next ones theirs.
//
// A job's end number counts up across the queue, one per job that ends, in
// the transaction that sets its ended, whatever path ends it: the finisher,
// a lost lease, a stop, a removal. It is the one order of ends:
// the turn of a session that ended last is its job with the highest end
// number (watchon.go, lastRead). The record's event order is not that order
// (the runner pushes a started turn's end late, control writes a
// never-started one's at once), and a timestamp ties. Like a log offset, the
// counter has one owner, this database, and a single connection serialises
// its writes (Open).
//
// Jobs that ended before 0.6.14 get theirs in the upgrade, in the order they
// ended, then by id.
//
// Earlier 0.6.14 builds also gave each job a start number (start_seq), read
// by a session status that is gone. The column stays in their files, never
// read; its trigger is dropped here.
func endNumbers(db *sql.DB) error {
	for _, stmt := range []string{
		`CREATE UNIQUE INDEX IF NOT EXISTS jobs_end_seq ON jobs(end_seq) WHERE end_seq IS NOT NULL`,
		// The numbers are worked out into a table first and then written: an
		// UPDATE that numbered its rows in a subquery read that subquery
		// again as it wrote, so two jobs of an upgrade got one number.
		`DROP TABLE IF EXISTS temp.seq_fill`,
		`CREATE TEMP TABLE seq_fill AS SELECT id, (` + maxEndSQL + `) + ROW_NUMBER() OVER (ORDER BY ended, id) AS n
			FROM jobs WHERE ended IS NOT NULL AND end_seq IS NULL`,
		`UPDATE jobs SET end_seq = (SELECT n FROM temp.seq_fill f WHERE f.id = jobs.id) WHERE id IN (SELECT id FROM temp.seq_fill)`,
		`DROP TABLE temp.seq_fill`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("queue: make the end numbers: %w", err)
		}
	}
	// The triggers, in one transaction, so another process writing this file
	// never ends a job with none in place. Earlier 0.6.14 builds made others,
	// dropped here.
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("queue: make the end numbers: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []string{
		`DROP TRIGGER IF EXISTS jobs_end_seq_on_update`,
		`DROP TRIGGER IF EXISTS jobs_end_seq_on_insert`,
		`DROP TRIGGER IF EXISTS jobs_end_number_on_update`,
		`DROP TRIGGER IF EXISTS jobs_end_number_on_insert`,
		`DROP TRIGGER IF EXISTS jobs_start_number`,
		`DROP TRIGGER IF EXISTS jobs_start_n`,
		// Made again at every Open, so a file an earlier build made gets
		// today's bodies.
		`DROP TRIGGER IF EXISTS jobs_end_n_on_update`,
		`DROP TRIGGER IF EXISTS jobs_end_n_on_insert`,
		`CREATE TRIGGER IF NOT EXISTS jobs_end_n_on_update AFTER UPDATE OF ended ON jobs
			WHEN NEW.ended IS NOT NULL AND NEW.end_seq IS NULL
			BEGIN
				UPDATE jobs SET end_seq = (` + maxEndSQL + `) + 1 WHERE id = NEW.id;
			END`,
		`CREATE TRIGGER IF NOT EXISTS jobs_end_n_on_insert AFTER INSERT ON jobs
			WHEN NEW.ended IS NOT NULL AND NEW.end_seq IS NULL
			BEGIN
				UPDATE jobs SET end_seq = (` + maxEndSQL + `) + 1 WHERE id = NEW.id;
			END`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("queue: make the end numbers: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("queue: make the end numbers: %w", err)
	}
	return nil
}
