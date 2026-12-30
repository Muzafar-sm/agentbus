package queue

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/harness"
)

func capsRunner(t *testing.T, q *Queue, labels []string, caps *Capabilities) Runner {
	t.Helper()
	r, err := q.RegisterRunner(DefaultTeam, "r", labels, HashToken(NewID("tok_")), caps)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// twinRunner is a second live row of caps' machine, written as data from
// before one id per machine may hold it: an enroll now moves the machine to
// the new sign-in (machines.go), so none makes such a row.
func twinRunner(t *testing.T, q *Queue, caps *Capabilities) Runner {
	t.Helper()
	b, _ := json.Marshal(caps)
	id, now := NewID("run_"), nanos(q.now())
	if _, err := q.db.Exec(`INSERT INTO runners(id, team, name, labels, capacity, token_hash, created, seen, caps) VALUES(?,?,'r','[]',0,?,?,?,?)`,
		id, DefaultTeam, HashToken(NewID("tok_")), now, now, string(b)); err != nil {
		t.Fatal(err)
	}
	r, err := q.GetRunner(DefaultTeam, id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func makeJob(t *testing.T, q *Queue, sp Spec) Job {
	t.Helper()
	sp.Prompt = "hi"
	j, err := oldJob(q, sp, Links{})
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// ranIn is where turn j ran, as its runner's finish says it: a folder as it is, or,
// for one of a copy, its copy.
func ranIn(j Job) *Workspace {
	if j.Spec.Isolate {
		return &Workspace{Kind: WorkspaceCopy, Space: j.ID}
	}
	return &Workspace{Kind: WorkspaceFolder, FolderRef: refX}
}

// oldJob is a turn of sp in the queue, one of a copy too, as a control from before
// 0.7.7 queued it: such a turn is made no more (turnRefusal), but one an upgrade
// finds is still in the table. It is made as a turn in a folder, and its row then
// says what that control wrote.
func oldJob(q *Queue, sp Spec, links Links) (Job, error) {
	key := string(CopyKey(sp.Workspace, string(sp.Session)))
	var kind string
	_ = q.db.QueryRow(`SELECT kind FROM copies WHERE id = ?`, key).Scan(&kind)
	asked, wasCopy := sp, kind == WorkspaceCopy || kind == WorkspaceWorktree
	sp.Isolate, sp.AgentMode = false, ""
	if wasCopy {
		if _, err := q.db.Exec(`UPDATE copies SET kind = 'folder' WHERE id = ?`, key); err != nil {
			return Job{}, err
		}
	}
	j, _, err := q.Create(DefaultTeam, KindTurn, "", sp, links)
	if wasCopy {
		if _, err := q.db.Exec(`UPDATE copies SET kind = ? WHERE id = ?`, kind, key); err != nil {
			return Job{}, err
		}
	}
	if err != nil || !asked.Isolate {
		return j, err
	}
	asked.AgentBox = j.Spec.AgentBox
	if _, err := q.db.Exec(`UPDATE jobs SET spec = json_set(spec, '$.isolate', json('true'), '$.wall', ?, '$.agent_mode', ?) WHERE id = ?`, WallOf(KindTurn, asked), asked.AgentMode, j.ID); err != nil {
		return Job{}, err
	}
	return q.Get(DefaultTeam, j.ID)
}

func takes(t *testing.T, q *Queue, r Runner) string {
	t.Helper()
	return takesKind(t, q, r, false)
}

// takesFolder is takes of a folder job.
func takesFolder(t *testing.T, q *Queue, r Runner) string {
	t.Helper()
	return takesKind(t, q, r, true)
}

func takesKind(t *testing.T, q *Queue, r Runner, folders bool) string {
	t.Helper()
	j, _, ok, err := q.Take(r.ID, lease, laneOf(folders))
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return ""
	}
	return j.ID
}

const (
	conA = "con_aaaaaaaaaaaaaaaa"
	conB = "con_bbbbbbbbbbbbbbbb"
	refX = "fld_0123456789abcdef"
)

// A job that names a folder goes only to the runner of that folder's
// machine; a runner of none, or of another, never takes it.
func TestTakeRoutesByConnector(t *testing.T) {
	q, _ := open(t)
	none := capsRunner(t, q, nil, nil)
	other := capsRunner(t, q, nil, &Capabilities{Machine: conB})
	owner := capsRunner(t, q, nil, &Capabilities{Machine: conA})
	j := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA})
	if got := takes(t, q, none); got != "" {
		t.Fatalf("a runner with no connector took %s", got)
	}
	if got := takes(t, q, other); got != "" {
		t.Fatalf("another connector's runner took %s", got)
	}
	if got := takes(t, q, owner); got != j.ID {
		t.Fatalf("the owner took %q, want %s", got, j.ID)
	}
}

// A job's labels must all be the runner's.
func TestTakeRoutesByLabels(t *testing.T) {
	q, _ := open(t)
	plain := capsRunner(t, q, []string{"agentbus"}, nil)
	gpu := capsRunner(t, q, []string{"agentbus", "gpu"}, nil)
	j := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Labels: []string{"gpu"}})
	if got := takes(t, q, plain); got != "" {
		t.Fatalf("a runner without the label took %s", got)
	}
	if got := takes(t, q, gpu); got != j.ID {
		t.Fatalf("the gpu runner took %q", got)
	}
}

func found(names ...string) []harness.Report {
	var out []harness.Report
	for _, n := range []string{"claude", "codex"} {
		r := harness.Report{Name: n}
		for _, f := range names {
			if f == n {
				r.Installed, r.Login = true, harness.LoginUnknown
			}
		}
		out = append(out, r)
	}
	return out
}

// A first job on a harness goes to a runner that has it. When no runner
// seen lately has it, any runner takes it, so its engine says how to install
// the program; a runner that has not probed yet takes any.
func TestTakeRoutesByHarness(t *testing.T) {
	q, c := open(t)
	noCodex := capsRunner(t, q, nil, &Capabilities{CLIs: found("claude")})
	both := capsRunner(t, q, nil, &Capabilities{CLIs: found("claude", "codex")})
	j := makeJob(t, q, Spec{Harness: "codex", AgentID: "codex", AgentBox: "asker", Folder: "/x"})
	if got := takes(t, q, noCodex); got != "" {
		t.Fatalf("a runner without codex took %s while another has it", got)
	}
	if got := takes(t, q, both); got != j.ID {
		t.Fatalf("the runner with codex took %q", got)
	}

	// Now no runner has codex: the one that had it reports it gone.
	if _, err := q.RunnerBeat(both.ID, Beat{Generation: 1, Report: &Capabilities{CLIs: found("claude")}}); err != nil {
		t.Fatal(err)
	}
	j2 := makeJob(t, q, Spec{Harness: "codex", AgentID: "codex", AgentBox: "asker", Folder: "/x"})
	if got := takes(t, q, noCodex); got != j2.ID {
		t.Fatalf("with no runner that has codex, %q was taken, want %s", got, j2.ID)
	}

	// A runner that reported codex but was not seen within RunnerFresh does
	// not hold jobs back from the others.
	stale := capsRunner(t, q, nil, &Capabilities{CLIs: found("codex")})
	if _, err := q.db.Exec(`UPDATE runners SET seen = ? WHERE id = ?`, nanos(c.now().Add(-2*RunnerFresh)), stale.ID); err != nil {
		t.Fatal(err)
	}
	j3 := makeJob(t, q, Spec{Harness: "codex", AgentID: "codex", AgentBox: "asker", Folder: "/x"})
	if got := takes(t, q, noCodex); got != j3.ID {
		t.Fatalf("a stale runner's report held the job back: %q", got)
	}

	// A runner that has not reported its harnesses takes any.
	fresh := capsRunner(t, q, nil, &Capabilities{OS: "linux"})
	j4 := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x"})
	if got := takes(t, q, fresh); got != j4.ID {
		t.Fatalf("an unprobed runner took %q", got)
	}
}

// A runner's report is checked: ids shaped as issued, and bounded lists.
func TestCapabilitiesCheck(t *testing.T) {
	for _, c := range []Capabilities{
		{Machine: "con_x"},
		{Folders: []FolderInfo{{Ref: refX, Name: "a"}}},
		{Machine: conA, Folders: []FolderInfo{{Ref: "/abs/path", Name: "a"}}},
		{Machine: conA, Folders: []FolderInfo{{Ref: refX, Name: strings.Repeat("a", 256)}}},
	} {
		if c.Check() == "" {
			t.Errorf("accepted %+v", c)
		}
	}
	if msg := (Capabilities{Machine: conA, Folders: []FolderInfo{{Ref: refX, Name: "a"}}}).Check(); msg != "" {
		t.Fatal(msg)
	}
}

// Folders lists what runners report, once per reference.
func TestFoldersListed(t *testing.T) {
	q, _ := open(t)
	capsRunner(t, q, nil, &Capabilities{Machine: conA, Folders: []FolderInfo{{Ref: refX, Name: "proj"}}})
	capsRunner(t, q, nil, nil)
	list, err := q.Folders(DefaultTeam)
	if err != nil || len(list) != 1 || list[0].Ref != refX || list[0].Machine != conA || list[0].Name != "proj" {
		t.Fatalf("%+v %v", list, err)
	}
}

// A queue from an earlier build gets the new columns. A job of a queue from
// before references keeps its path: control has no folders to turn it into
// a reference, in agentbus up as in server, and the runner that takes the
// job registers it there (runner.folderPath).
func TestAddedColumns(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.db")
	q, err := openRooted(path, nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	j, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/p/q", Prompt: "hi"}, Links{})
	if err != nil {
		t.Fatal(err)
	}
	// The columns as an earlier build made them: none, and so no trigger
	// that reads them (runners_named, due.go).
	for _, s := range []string{`DROP TRIGGER runners_named`, `ALTER TABLE runners DROP COLUMN caps`, `ALTER TABLE runners DROP COLUMN folder_since`, `ALTER TABLE copies DROP COLUMN snapshot`} {
		if _, err := q.db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	q.Close()
	if q, err = openRooted(path, nil, "own_0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	for _, c := range []struct{ table, col string }{{"runners", "caps"}, {"runners", "folder_since"}, {"copies", "snapshot"}} {
		var n int
		if err := q.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, c.table, c.col).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s.%s: %d %v", c.table, c.col, n, err)
		}
	}
	if got := state(t, q, j.ID); got.Spec.Folder != "/p/q" || got.Spec.FolderRef != "" {
		t.Fatalf("%+v", got.Spec)
	}
}

// A queue made before jobs.turn gets it filled: the id of the attempt that
// started the turn, even after its lease ran out and expiry cleared
// jobs.attempt, so Lost still finds that turn.
func TestFillTurnFromStartedAttempt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.db")
	q, err := openRooted(path, nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	r := runner(t, q, 5)
	j := job(t, q, "")
	_, a := take(t, q, r)
	if _, _, err := q.Start(r.ID, a.ID, a.Number, lease); err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.AddEvents(r.ID, a.ID, a.Number, 1, []AttemptEvent{{Seq: 1, Time: time.Now(), Kind: "turn.created",
		Data: json.RawMessage(`{"session":"` + j.Session + `","turn":"` + a.ID + `"}`)}}); err != nil {
		t.Fatal(err)
	}
	queued := job(t, q, "")
	// As an earlier build left it: the lease ran out, expiry cleared
	// jobs.attempt, and there is no turn column.
	for _, s := range []string{`UPDATE attempts SET state = 'lost'`, `UPDATE jobs SET attempt = NULL, state = 'failed', ended = 1 WHERE id = '` + j.ID + `'`,
		`DROP INDEX jobs_turn`, `DROP INDEX jobs_maker_key`, `ALTER TABLE jobs DROP COLUMN turn`} {
		if _, err := q.db.Exec(s); err != nil {
			t.Fatal(s, err)
		}
	}
	q.Close()
	if q, err = openRooted(path, nil, "own_0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	if got := state(t, q, j.ID); got.Turn != a.ID {
		t.Fatalf("turn %q, want the started attempt %s", got.Turn, a.ID)
	}
	if got := state(t, q, queued.ID); got.Turn == "" || got.Turn == a.ID {
		t.Fatalf("the queued job's turn %q", got.Turn)
	}
	if lost, err := q.Lost([]string{a.ID}); err != nil || !lost[a.ID] {
		t.Fatalf("Lost after the fill: %v %v", lost, err)
	}
}

// The harness rule counts only runners that could take the job: a runner of
// another machine that has the harness does not hold back the folder's
// own runner, whose engine then says how to install it.
func TestHarnessRuleCountsOnlyEligibleRunners(t *testing.T) {
	q, _ := open(t)
	owner := capsRunner(t, q, nil, &Capabilities{Machine: conA, CLIs: found("claude")})
	capsRunner(t, q, []string{"gpu"}, &Capabilities{Machine: conB, CLIs: found("claude", "codex")})
	j := makeJob(t, q, Spec{Harness: "codex", AgentID: "codex", AgentBox: "asker", FolderRef: refX, Machine: conA})
	if got := takes(t, q, owner); got != j.ID {
		t.Fatalf("the folder's runner took %q, want %s", got, j.ID)
	}
	// Labels count the same way: a runner without the job's label does not
	// count as having the harness.
	plain := capsRunner(t, q, []string{"cuda"}, &Capabilities{CLIs: found("claude")})
	capsRunner(t, q, nil, &Capabilities{CLIs: found("codex")})
	j2 := makeJob(t, q, Spec{Harness: "codex", AgentID: "codex", AgentBox: "asker", Folder: "/x", Labels: []string{"cuda"}})
	if got := takes(t, q, plain); got != j2.ID {
		t.Fatalf("the only runner with the label took %q, want %s", got, j2.ID)
	}
}

// Equal paths on two machines are two folders.
func TestFoldersOfTwoConnectors(t *testing.T) {
	q, _ := open(t)
	capsRunner(t, q, nil, &Capabilities{Machine: conA, Folders: []FolderInfo{{Ref: refX, Name: "p"}}})
	capsRunner(t, q, nil, &Capabilities{Machine: conB, Folders: []FolderInfo{{Ref: refX, Name: "p"}}})
	if list, err := q.Folders(DefaultTeam); err != nil || len(list) != 2 || list[0].Machine == list[1].Machine {
		t.Fatalf("%+v %v", list, err)
	}
}

// A heartbeat's labels replace the runner's, as after a restart with others.
func TestHeartbeatReplacesLabels(t *testing.T) {
	q, _ := open(t)
	r := capsRunner(t, q, []string{"agentbus"}, nil)
	got, err := q.RunnerBeat(r.ID, Beat{Labels: []string{"agentbus", "gpu"}})
	if err != nil || len(got.Runner.Labels) != 2 || got.Runner.Labels[1] != "gpu" {
		t.Fatalf("%+v %v", got.Runner.Labels, err)
	}
	if got, _ := q.RunnerBeat(r.ID, Beat{}); len(got.Runner.Labels) != 2 {
		t.Fatalf("a heartbeat without labels changed them: %+v", got.Runner.Labels)
	}
}

// The machine id has one key, machine, on a runner's caps and on a job's
// spec. The old key connector (before 0.6) is no longer read: control's
// strict runner-wire decode refuses it, and no spec carries it.
func TestMachineIsTheOnlyKey(t *testing.T) {
	b, err := json.Marshal(Capabilities{OS: "darwin", Machine: conA})
	if err != nil || !strings.Contains(string(b), `"machine":"`+conA+`"`) || strings.Contains(string(b), "connector") {
		t.Fatalf("caps: %s, %v", b, err)
	}
	d := json.NewDecoder(strings.NewReader(`{"os":"darwin","connector":"` + conA + `"}`))
	d.DisallowUnknownFields()
	if err := d.Decode(&Capabilities{}); err == nil {
		t.Fatal("a strict decode took caps with the old connector key")
	}
	b, err = json.Marshal(Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA})
	if err != nil || !strings.Contains(string(b), `"machine":"`+conA+`"`) || strings.Contains(string(b), "connector") {
		t.Fatalf("spec: %s, %v", b, err)
	}
}

// compat 0.6.5: drop sandbox. A runner of a build before 0.6.5 still reports
// the retired wall under "sandbox". Control's runner-wire decode is strict,
// so the key must decode; nothing of it is kept, and no runner sends it now.
func TestCapabilitiesAcceptRetiredSandbox(t *testing.T) {
	old := `{"os":"linux","sandbox":{"can":false,"why":"AppArmor refuses user namespaces"}}`
	d := json.NewDecoder(strings.NewReader(old))
	d.DisallowUnknownFields()
	var c Capabilities
	if err := d.Decode(&c); err != nil {
		t.Fatalf("a strict decode refused a pre-0.6.5 runner's caps: %v", err)
	}
	if c.OS != "linux" || c.Check() != "" {
		t.Fatalf("caps %+v, check %q", c, c.Check())
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "sandbox") {
		t.Fatalf("the retired key was kept or sent: %s", b)
	}
}
