package api

// GET /api/v0/runners: the runners control knows, one per machine, for a
// person, and the machines waiting for the person to approve them (agentbus
// login). Each machine is named by its own id, con_ and 16 hex digits
// (queue/machines.go); a runner row's sign-in id (run_...) never leaves
// control. Each runner is its report (runnerReports), the one source that
// GET /api/v0/runners/{id}, GET /api/v0/harnesses and GET /api/v0/folders
// read too: a new fact is a new section of it, never a new route. The runner protocol, under /api/v0/runner/, is the machines' side;
// this is the read of it a screen shows, and the person's decisions: approve
// or refuse a machine, remove one. It holds no token and no sign-in code: a
// runner's token is stored only as its hash, and that stays in the queue.

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// RunnerHomeLogin is one agent home's login as control reads it now, with
// its own age.
type RunnerHomeLogin struct {
	queue.HomeLogin
	ReportedAt *time.Time `json:"reported_at,omitempty" doc:"When control last heard a probe of this machine's agent homes, by control's clock: these rows' own age, apart from the harness rows'."`
	Reason     string     `json:"reason,omitempty" doc:"Why login reads unknown whatever the probe said: stale (no probe of homes for 3 intervals), not_reported (none yet) or older_agentbus. Absent while the rows hold."`
}

// RunnerInfo is one runner in GET /api/v0/runners.
type RunnerInfo struct {
	ID   string `json:"id" doc:"The machine's id (con_ and 16 hex digits): the id the machine makes once and keeps in its data folder, so it stays the same when the machine signs in again. Every route names the machine by it (GET /api/v0/runners/{id}, remove, turns-at-once), as do a session's machine, GET /api/v0/harnesses, GET /api/v0/folders and the runner.* events. The same as machine."`
	Name string `json:"name" doc:"The name it enrolled with, such as its machine's."`
	Role string `json:"role" doc:"runner: the one program of its machine, which holds its folders and runs its sessions. connector: a connector of a build before 0.5, which takes no work from this build."`
	// Machine is the machine's id, the same as ID: a new session names it.
	Machine     string          `json:"machine" doc:"The machine's id, the same as id: a new session on this machine names it as machine, with a folder typed for that machine."`
	Online      bool            `json:"online" doc:"It asked control for work in the last minute."`
	LastSeen    time.Time       `json:"last_seen" doc:"When it last asked control for work."`
	Enrolled    time.Time       `json:"enrolled" doc:"When it enrolled."`
	Capacity    int             `json:"capacity" doc:"Its machine's turns at once: the most delegated turns it runs at once. The value set on its row (PUT /api/v0/runners/{id}/turns-at-once), or when nobody set one, the default its runner reported (inventory.turns). Turns the person sends are not counted."`
	CapacitySet bool            `json:"capacity_set" doc:"True when capacity is a value set on its row, by the person or carried over from a setting made before 0.6.11; false when it is the machine's default."`
	Delegated   RunnerDelegated `json:"delegated" doc:"Its delegated turns (turns agents started): how many it may run at once, and how many it runs now."`
	Labels      []string        `json:"labels" doc:"The labels it enrolled with. Empty when none."`
	OS          string          `json:"os,omitempty" doc:"Its operating system, as Go names it, such as linux or darwin. Absent before its first report."`
	Arch        string          `json:"arch,omitempty" doc:"Its processor, as Go names it, such as amd64 or arm64. Absent before its first report."`
	// Harnesses: the runner's last probe of each harness.
	Harnesses []RunnerProbe        `json:"harnesses" doc:"Its last report of each CLI, in the order it reported them: one row per harness in the registry, and from 0.7.1 per custom agent. Empty for a connector, and before its first report."`
	Folders   []queue.RunnerFolder `json:"folders" doc:"Its report's folders, each as GET /api/v0/folders lists it, which is a view of this section. None for a turn that works in no folder, as there. Empty before its first report, and when it holds none."`
	Copies    *queue.CopiesReport  `json:"copies,omitempty" doc:"Retired in 0.7.7 with Copy: no runner reports it."`
	Logins    []RunnerHomeLogin    `json:"logins,omitempty" doc:"Each agent home on the machine that holds a tool's config folder: its path (home), whether the tool is signed in there on a login of the home's own (login, by the tool's status command run on the machine with its config folder at that home), whether it holds one at all (own), and line, the tool's own sign-in line for that home, which you run on the machine to sign the agent in. AgentBus runs no sign-in. A turn of the agent on access subscription runs on the home's login or ends failed, naming line: it never uses your own login. The rows have their own age, reported_at, apart from the harness rows': once it is 3 probe intervals old every row reads unknown. Absent from a runner before protocol 18, and when the machine holds no such home."`
	Storage   *queue.StorageReport `json:"storage,omitempty" doc:"What its runner's own folder holds, by kind, and the free space on that folder's disk, as its runner measured it: control only reads it, and no path is in it. state, taking and why say how its disk stands against the runner's marks and whether it asks for new turns; freed_bytes what it cleared to make room; outside_bytes what else uses its disk. unrecorded is what the runner found in its work folder that it has no record of, such as a folder made there by hand: it never uses it and never removes it. Absent from a runner before protocol 16, and until its first walk of its folder ends."`
	Wall      *RunnerWall          `json:"wall,omitempty" doc:"Its last probe of the wall it can put around a turn's processes. Absent before its first wall probe ends, and from a runner of a build before 0.6.9: such a runner takes no turn that must run in a wall."`
	// The report's own facts (queue/report.go).
	ReportedAt *time.Time       `json:"reported_at,omitempty" doc:"When control last heard that its report still stands, by control's clock: a report, or a beat naming the report's generation. The runner probes its CLIs every interval (a minute by default) and beats after each probe. Once this is 3 intervals old every row's login reads unknown with reason stale, though online may still be true: online says the machine asks for work, this says its report is fresh. Absent while its runner has not reported its CLIs since it started, as for the few seconds its first probe takes: harnesses is then empty, and a client says the machine is still checking, not that a CLI is signed out. A runner.reported event says when it lands."`
	Generation int64            `json:"generation,omitempty" doc:"The generation of the report control holds: its runner's own counter, which grows with each report that replaces the last. A beat that confirms the report leaves it as it is. Read the runner again on a runner.reported event: the same generation is the same report. Absent before its first report."`
	Inventory  *queue.Inventory `json:"inventory,omitempty" doc:"What it can run at once, per class, as its runner reported it: turns is the machine's own default turns at once, folder_jobs its folder jobs, cpus its CPUs. capacity is what holds now: a value set on its row, else this turns. How many are used is counted by control (delegated). Absent before its first report, and from a runner of a build before 0.6.11."`
	Traits     []string         `json:"traits" doc:"Its yes-or-no qualities now, worked out from its report: OS_<GOOS>, ARCH_<GOARCH>, WALL_COPY when it can build the wall, CLI_<NAME> for each CLI installed (NAME is the registry name in upper case) and CLI_<NAME>_LOGGED_IN for each whose login reads yes. A custom agent's row is named CUSTOM_<NAME>, and stands for CLI_<NAME>. Sorted. Empty while its report is not fresh: a trait is never read from a report too old to trust."`
	// Finishing: the runner said it was told to stop (queue.FinishingNow).
	Finishing *queue.Finishing `json:"finishing,omitempty" doc:"Set while its runner was asked to stop and finishes the turns it runs first, taking no new ones: agentbus up's built-in runner when up starts from another build, and agentbus runner -finish-within on SIGTERM, as at an upgrade. turns is how many it still runs. New turns for this machine wait, queued, and start on the runner that replaces it once those have ended; each such turn says so (wait_reason runner_finishing). The runner reports it, control only reads it. Absent when its runner reports nothing of it, and once it is offline."`
	// OlderProtocol: the refusal control keeps on the runner.
	OlderProtocol int `json:"older_protocol,omitempty" doc:"Set when its last call was refused for speaking an older runner protocol: this machine runs an older AgentBus, and takes no work until it is updated there. Its rows then read unknown with reason older_agentbus. Absent when it speaks control's."`
}

// RunnerWall is a runner's last probe of its wall.
type RunnerWall struct {
	Engine    string   `json:"engine" doc:"What builds the wall: srt (sandbox-runtime)."`
	Version   string   `json:"version,omitempty" doc:"The engine's version found there. Absent when it is not installed or did not say."`
	Levels    []string `json:"levels" doc:"The walls it can put around a turn now. A turn that must run in a level goes to a runner that lists it, and any other runner refuses it with problem, or with why its build cannot. copy, the one there is: every turn but one that runs with no box runs in it, and goes only to a runner that lists it."`
	Problem   string   `json:"problem,omitempty" doc:"Why it can build no wall, such as srt not installed, or a write outside the probe's wall not refused. Absent when the probe passed."`
	NoSockets bool     `json:"no_sockets,omitempty" doc:"True when its walls close Unix sockets, so Docker and ssh-agent do not work in a turn in the box on this machine. A Linux runner does that where its bubblewrap cannot stop a command in the wall from making a user namespace (it needs bubblewrap 0.8 or later, not setuid). Absent when they are open."`
}

// PendingMachine is a machine waiting for the person's approval.
type PendingMachine struct {
	ID      string    `json:"id" doc:"The sign-in's id (lgn_ and 16 hex digits): approve or refuse it by this."`
	Machine string    `json:"machine,omitempty" doc:"The machine's id it asks to sign in as (con_ and 16 hex digits), which agentbus join reads from the machine's data folder. When a machine in runners has it, approving moves that machine to this sign-in: it keeps its row, its turns at once and its sessions, and its old sign-in's token stops working. Absent when the request named none."`
	Name    string    `json:"name" doc:"The name the machine gave, such as its host name. Anyone who reaches control can ask; the code the machine shows is what proves it is yours."`
	OS      string    `json:"os,omitempty" doc:"Its operating system, as it reported it."`
	Arch    string    `json:"arch,omitempty" doc:"Its processor, as it reported it."`
	Labels  []string  `json:"labels" doc:"The labels it asked for. Empty when none."`
	Asked   time.Time `json:"asked" doc:"When it asked."`
	Expires time.Time `json:"expires" doc:"When it stops waiting: then agentbus join must be run again."`
	// MachineOnline: approving it moves a machine that runs now.
	MachineOnline bool `json:"machine_online" doc:"True when a runner of the machine it names was seen in the last minute: that machine is running now, and approving this sign-in moves it here and stops its runner's sign-in. Approve it only if you ran agentbus join on that machine yourself."`
}

// RunnerProbe is one harness as one runner last probed it.
type RunnerProbe struct {
	Name     string `json:"name" doc:"The harness, such as claude."`
	Found    bool   `json:"found" doc:"The binary is on that runner's PATH."`
	Version  string `json:"version,omitempty" doc:"From <bin> --version there. Absent when not found or not shaped like a version."`
	SignedIn *bool  `json:"signed_in,omitempty" doc:"Login as a yes or no: true for yes, false for no, absent for unknown and ineligible. Kept beside login through 0.6.x; it goes in 0.7.0."`
	LoginReading
}

// LoginReading is one CLI's login on one runner, as control reads it now
// (queue.Runner.ReadCLI).
type LoginReading struct {
	Login  string     `json:"login" doc:"yes, no, ineligible or unknown: whether the CLI is logged in there, from its own status command, by its exit code alone unless the harness reads its output (agy usage). ineligible: logged in, with an account the vendor says is not eligible (agy only). unknown says reason. A turn is refused only on a known no or ineligible."`
	Since  *time.Time `json:"since,omitempty" doc:"When login last took this value, by control's clock: when the report first said it, or when it went unknown because the report went stale or the machine was refused. Absent when control cannot say."`
	Reason string     `json:"reason,omitempty" doc:"Why login is unknown: not_reported (no report of this machine yet, or no row of this CLI in it), stale (its report is 3 probe intervals old), older_agentbus (the machine runs an older AgentBus; update it there), not_installed, no_status_command (the CLI has no offline status command), no_login (no access of the CLI uses its own login, as OpenCode on a key: there is nothing to sign in to, and a client shows no sign-in for it), or no_answer (its status command gave no clear answer). Absent for yes and no."`
}

// loginReading is rd for the API, and signed_in for the compat field.
func loginReading(rd queue.Reading) (LoginReading, *bool) {
	v := LoginReading{Login: string(rd.Login), Reason: rd.Reason}
	if !rd.Since.IsZero() {
		t := rd.Since.UTC()
		v.Since = &t
	}
	var signedIn *bool
	switch rd.Login {
	case harness.LoginYes:
		t := true
		signedIn = &t
	case harness.LoginNo:
		f := false
		signedIn = &f
	}
	return v, signedIn
}

// RunnerDelegated is one runner's delegated turns.
type RunnerDelegated struct {
	AtOnce int `json:"at_once" doc:"How many delegated turns it runs at once: its capacity, the machine's turns at once."`
	Busy   int `json:"busy" doc:"How many delegated turns it has taken or runs now."`
	// Waiting: the delegated turns only this runner can take.
	Waiting int `json:"waiting" doc:"How many delegated turns wait for one of its places: those of a session on its machine. A first turn that names no machine may go to any runner, so it counts only in the list's own waiting."`
}

// Delegated is how delegated work stands across the runners.
type Delegated struct {
	Busy    int `json:"busy" doc:"Delegated turns taken or running now, on every runner."`
	Waiting int `json:"waiting" doc:"Delegated turns waiting for a place: queued, due, and not waiting for an earlier job of their own workspace. Each runner's own waiting counts those bound to it; this counts every one."`
}

// RunnerList is the answer to GET /api/v0/runners.
type RunnerList struct {
	Runners []RunnerInfo     `json:"runners" doc:"Newest seen first, one per machine, by its machine id. A machine is listed once control knows its id: from its approval, as agentbus join sends it, or else from its runner's first report. A machine that signs in again with the same data folder keeps its one row, with its turns at once and its sessions. A runner that stopped stays listed, offline, until the person removes it. A connector of a build before 0.5 is listed only while no runner reports its machine."`
	Pending []PendingMachine `json:"pending" doc:"Machines that ran agentbus join and wait for the person, oldest first. None of them takes work. Empty when none."`
	// Delegated: turns agents start, in all ("5 busy, 2 waiting"). Each
	// machine's own limit is its capacity.
	Delegated Delegated `json:"delegated" doc:"Delegated turns (turns agents started, and the replies delivered into sessions agents started), counted apart from the person's own turns, which are not limited and start at once."`
	// Record: control's record, which control reports; each runner's own
	// machine facts are in its report.
	Record *store.RecordSize `json:"record" doc:"Control's record: its size on disk, how fast it grows, the free space on its disk, and a warning when that is low. Null when control cannot read it."`
}

func (a *API) listRunners(w http.ResponseWriter, r *http.Request) {
	if !noBody(w, r) {
		return
	}
	list, del, err := a.runnerReports(r)
	if err != nil {
		a.internal(w)
		return
	}
	pending := []PendingMachine{}
	if a.cfg.Queue != nil {
		logins, err := a.cfg.Queue.PendingLogins(queue.DefaultTeam)
		if err != nil {
			a.internal(w)
			return
		}
		online, err := a.cfg.Queue.Machines(queue.DefaultTeam)
		if err != nil {
			a.internal(w)
			return
		}
		for _, l := range logins {
			p := pendingMachine(l)
			for _, m := range online {
				if p.Machine != "" && m.ID == p.Machine {
					p.MachineOnline = true
				}
			}
			pending = append(pending, p)
		}
	}
	out := RunnerList{Runners: list, Pending: pending, Delegated: del}
	if a.cfg.Store != nil {
		// A size control cannot read leaves record null: the list of
		// runners still answers.
		if size, err := a.cfg.Store.Size(a.cfg.Now()); err == nil {
			out.Record = &size
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// getRunner serves GET /api/v0/runners/{id}: one runner's report, its row
// of GET /api/v0/runners.
func (a *API) getRunner(w http.ResponseWriter, r *http.Request, id string) {
	if !noBody(w, r) {
		return
	}
	list, _, err := a.runnerReports(r)
	if err != nil {
		a.internal(w)
		return
	}
	for _, v := range list {
		if v.ID == id {
			writeJSON(w, http.StatusOK, v)
			return
		}
	}
	writeError(w, http.StatusNotFound, "no machine by that id")
}

// runnerReports is every runner control knows, each its report as the
// caller may read it, newest seen first, and how delegated turns stand
// across them. It is the one source of GET /api/v0/runners, its rows at
// GET /api/v0/runners/{id}, and the views GET /api/v0/harnesses and GET
// /api/v0/folders. A turn that works in the folder as it is reads every folder; one that
// works in none reads none (agentLimits.machines).
func (a *API) runnerReports(r *http.Request) ([]RunnerInfo, Delegated, error) {
	list := []RunnerInfo{}
	if a.cfg.Queue == nil {
		return list, Delegated{}, nil
	}
	count, err := a.cfg.Queue.Delegated(queue.DefaultTeam)
	if err != nil {
		return nil, Delegated{}, err
	}
	del := Delegated{Waiting: count.Waiting}
	for _, n := range count.Busy {
		del.Busy += n
	}
	all, err := a.cfg.Queue.MachineRows(queue.DefaultTeam)
	if err != nil {
		return nil, Delegated{}, err
	}
	reach, err := callerOf(r).limits.machines(a)
	if err != nil {
		return nil, Delegated{}, err
	}
	now := a.cfg.Now()
	for _, rn := range all {
		v := runnerInfo(rn, now)
		v.Delegated = RunnerDelegated{AtOnce: rn.Capacity, Busy: count.Busy[rn.ID], Waiting: count.WaitingFor[rn.ID]}
		kept := make([]queue.RunnerFolder, 0, len(v.Folders))
		for _, f := range v.Folders {
			if reach.folder(f.Machine, f.Ref) {
				kept = append(kept, f)
			}
		}
		v.Folders = kept
		list = append(list, v)
	}
	return list, del, nil
}

// runnerInfo is rn as a person reads it, online when seen within
// queue.RunnerFresh of now.
func runnerInfo(rn queue.Runner, now time.Time) RunnerInfo {
	v := RunnerInfo{ID: rn.MachineID(), Machine: rn.MachineID(), Name: rn.Name, Role: "runner", Online: now.Sub(rn.Seen) <= queue.RunnerFresh,
		LastSeen: rn.Seen.UTC(), Enrolled: rn.Created.UTC(), Capacity: rn.Capacity, CapacitySet: rn.CapacitySet, Labels: rn.Labels, Harnesses: []RunnerProbe{},
		Folders: rn.FolderRows(now), Generation: rn.Generation, Traits: rn.Traits(now), OlderProtocol: rn.Protocol}
	if v.Labels == nil {
		v.Labels = []string{}
	}
	if !rn.Reported.IsZero() {
		t := rn.Reported.UTC()
		v.ReportedAt = &t
	}
	c := rn.Caps
	if c == nil {
		return v
	}
	if c.Role == queue.RoleConnector {
		v.Role = queue.RoleConnector
	}
	v.Finishing = rn.FinishingNow(now)
	v.OS, v.Arch = c.OS, c.Arch
	if c.Inventory != nil {
		// As the runner reported it: turns is its default; capacity is
		// what holds now, a person's value when one is set.
		inv := *c.Inventory
		v.Inventory = &inv
	}
	if c.Copies != nil {
		cp := *c.Copies
		v.Copies = &cp
	}
	for _, row := range c.CLIs {
		rd, signedIn := loginReading(rn.ReadCLI(row.Name, now))
		v.Harnesses = append(v.Harnesses, RunnerProbe{Name: row.Name, Found: row.Installed, Version: row.Version, SignedIn: signedIn, LoginReading: rd})
	}
	for _, l := range c.Logins {
		row, _ := rn.HomeLogin(l.Agent, l.Harness, now)
		hl := RunnerHomeLogin{HomeLogin: row}
		if reason, _ := rn.HomesState(now); reason != "" {
			hl.Reason = reason
		}
		if !rn.HomesReported.IsZero() {
			at := rn.HomesReported
			hl.ReportedAt = &at
		}
		v.Logins = append(v.Logins, hl)
	}
	if st := c.Storage; st != nil {
		cp := *st
		cp.Kinds = append([]queue.StorageKind{}, st.Kinds...)
		v.Storage = &cp
	}
	if w := c.Wall; w != nil {
		v.Wall = &RunnerWall{Engine: w.Engine, Version: w.Version, Levels: append([]string{}, w.Levels...), Problem: w.Problem, NoSockets: w.NoSockets}
	}
	return v
}

func pendingMachine(l queue.Login) PendingMachine {
	p := PendingMachine{ID: l.ID, Name: l.Name, Labels: l.Labels, Asked: l.Created.UTC(), Expires: l.Expires.UTC()}
	if p.Labels == nil {
		p.Labels = []string{}
	}
	if l.Caps != nil {
		p.OS, p.Arch, p.Machine = l.Caps.OS, l.Caps.Arch, l.Caps.Machine
	}
	return p
}

// Approval is the body of POST /api/v0/runners/pending/{id}/approve.
type Approval struct {
	Code string `json:"code" doc:"The code agentbus join shows on the machine, such as BCDF-GHJK; the dash and case do not matter. The list never holds it: typing it proves the machine is the one in front of you."`
}

// POST /api/v0/runners/pending/{id}/approve
func (a *API) approveMachine(w http.ResponseWriter, r *http.Request, id string) {
	var body Approval
	if !decodeObject(r, &body) || body.Code == "" || len(body.Code) > 32 {
		writeError(w, http.StatusBadRequest, "the body must be one JSON object with code, the code the machine shows")
		return
	}
	if a.cfg.Jobs == nil {
		writeError(w, http.StatusNotFound, "this service keeps no job queue")
		return
	}
	_, err := a.cfg.Jobs.ApproveLoginBy(id, body.Code, askedBy(r))
	switch {
	case a.writeKeyEnded(w, r, err):
	case errors.Is(err, queue.ErrNotFound):
		writeError(w, http.StatusNotFound, "no machine waits by that id")
	case errors.Is(err, queue.ErrBadState):
		writeError(w, http.StatusConflict, "that machine was approved or refused already, or waited too long: run agentbus join on it again")
	case errors.Is(err, queue.ErrWrongCode):
		writeError(w, http.StatusBadRequest, "that is not the code the machine shows")
	case err != nil:
		a.internal(w)
	default:
		// The machine is listed by its machine id, which a request that
		// named none gets only from its runner's first report.
		w.WriteHeader(http.StatusNoContent)
	}
}

// POST /api/v0/runners/pending/{id}/refuse
func (a *API) refuseMachine(w http.ResponseWriter, r *http.Request, id string) {
	if !noBody(w, r) {
		return
	}
	if a.cfg.Jobs == nil {
		writeError(w, http.StatusNotFound, "this service keeps no job queue")
		return
	}
	err := a.cfg.Jobs.RefuseLoginBy(id, askedBy(r))
	switch {
	case a.writeKeyEnded(w, r, err):
	case errors.Is(err, queue.ErrNotFound):
		writeError(w, http.StatusNotFound, "no machine waits by that id")
	case errors.Is(err, queue.ErrBadState):
		writeError(w, http.StatusConflict, "that machine was approved or refused already, or waited too long")
	case err != nil:
		a.internal(w)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// POST /api/v0/runners/{id}/remove
func (a *API) removeRunner(w http.ResponseWriter, r *http.Request, id string) {
	if !noBody(w, r) {
		return
	}
	if a.cfg.Jobs == nil {
		writeError(w, http.StatusNotFound, "this service keeps no job queue")
		return
	}
	err := a.cfg.Jobs.RemoveRunnerBy(id, askedBy(r))
	switch {
	case a.writeKeyEnded(w, r, err):
	case errors.Is(err, queue.ErrNotFound):
		writeError(w, http.StatusNotFound, "no machine by that id")
	case errors.Is(err, queue.ErrRunnerOnline):
		writeError(w, http.StatusConflict, "that runner is online: stop it on its machine first, then remove it a minute later")
	case err != nil:
		a.internal(w)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// TurnsAtOnce is the body of PUT /api/v0/runners/{id}/turns-at-once.
type TurnsAtOnce struct {
	TurnsAtOnce *int `json:"turns_at_once" doc:"How many delegated turns the machine runs at once, 1 to 64; null returns it to the default its runner reports."`
}

// PUT /api/v0/runners/{id}/turns-at-once
func (a *API) setTurnsAtOnce(w http.ResponseWriter, r *http.Request, id string) {
	var body map[string]json.RawMessage
	if !decodeObject(r, &body) {
		writeError(w, http.StatusBadRequest, turnsAtOnceBody)
		return
	}
	raw, ok := body["turns_at_once"]
	if !ok || len(body) != 1 {
		writeError(w, http.StatusBadRequest, turnsAtOnceBody)
		return
	}
	var n *int
	if string(raw) != "null" {
		var v int
		if json.Unmarshal(raw, &v) != nil || v < 1 || v > queue.MaxTurnsAtOnce {
			writeError(w, http.StatusBadRequest, turnsAtOnceBody)
			return
		}
		n = &v
	}
	if a.cfg.Queue == nil {
		writeError(w, http.StatusNotFound, "this service keeps no job queue")
		return
	}
	rn, err := a.cfg.Queue.SetTurnsAtOnceBy(queue.DefaultTeam, id, n, askedBy(r))
	switch {
	case a.writeKeyEnded(w, r, err):
	case errors.Is(err, queue.ErrNotFound):
		writeError(w, http.StatusNotFound, "no machine by that id")
	case err != nil:
		a.internal(w)
	default:
		writeJSON(w, http.StatusOK, runnerInfo(rn, a.cfg.Now()))
	}
}

// turnsAtOnceBody is the refusal of a body PUT /api/v0/runners/{id}/turns-at-once cannot take.
const turnsAtOnceBody = "the body must be one JSON object with turns_at_once, a whole number from 1 to 64, or null for the machine's default"
