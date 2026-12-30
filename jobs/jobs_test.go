package jobs

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/settings/settingstest"
	"github.com/staysup/agentbus/testwait"
)

const (
	mainTok   = "abm_MAIN-TOKEN-NEVER-ECHOED"
	enrollTok = "abe_ENROLL-TOKEN-NEVER-ECHOED"
)

func newServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv, _ := newServerQ(t)
	return srv
}

// newServerQ is newServer and its queue, where the tests make jobs: the
// client API that makes them is package api's.
func newServerQ(t *testing.T) (*httptest.Server, *queue.Queue) {
	t.Helper()
	return newServerQWait(t, 200*time.Millisecond)
}

// newServerQWait is newServerQ with its own bound on a take's long poll.
func newServerQWait(t *testing.T, maxWait time.Duration) (*httptest.Server, *queue.Queue) {
	t.Helper()
	q, err := openQueue(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Queue: q, TurnKeys: TurnKeysOf(mainTok), EnrollToken: enrollTok, MaxWait: maxWait})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(func() { srv.Close(); q.Close() })
	return srv, q
}

// rearm makes srv's enrollment token enrollTok again, not spent, as agentbus
// up does for each start of its runner: the token adds one runner only.
func rearm(t *testing.T, srv *httptest.Server) {
	t.Helper()
	s, ok := srv.Config.Handler.(*Server)
	if !ok {
		t.Fatal("the test server's handler is not the jobs server")
	}
	s.NewEnrollToken(enrollTok)
}

// makeJob makes a turn job of spec, its folder kept by its reference.
func makeJob(t *testing.T, q *queue.Queue, spec queue.Spec) queue.Job {
	t.Helper()
	fr, err := testFolders(t)
	if err != nil {
		t.Fatal(err)
	}
	// A typed path is kept as its reference, as a folder job's runner
	// registers it.
	if spec.Folder != "" {
		ref, err := fr.Register(spec.Folder)
		if err != nil {
			t.Fatal(err)
		}
		spec.Folder, spec.FolderRef, spec.Machine = "", ref, fr.Machine()
	}
	j, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", spec, queue.Links{})
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func send(t *testing.T, srv *httptest.Server, tok, method, path string, body any, out any) int {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, srv.URL+path, rd)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	for _, secret := range []string{mainTok, enrollTok} {
		if strings.Contains(string(b), secret) {
			t.Fatalf("%s %s: a token is in the reply", method, path)
		}
	}
	if out != nil && resp.StatusCode/100 == 2 {
		_ = json.Unmarshal(b, out)
	}
	return resp.StatusCode
}

func enroll(t *testing.T, srv *httptest.Server, capacity int) Enrolled {
	t.Helper()
	return enrollOn(t, srv, capacity, testConnector)
}

// enrollOther enrolls a runner of a machine of its own. A second enroll on
// testConnector is that machine signing in again, which retires the first
// (queue/machines.go).
func enrollOther(t *testing.T, srv *httptest.Server, capacity int) Enrolled {
	t.Helper()
	return enrollOn(t, srv, capacity, queue.NewID("con_"))
}

// enrollOn enrolls a runner of machine.
func enrollOn(t *testing.T, srv *httptest.Server, capacity int, machine string) Enrolled {
	t.Helper()
	var e Enrolled
	rearm(t, srv)
	if code := send(t, srv, enrollTok, "POST", "/api/v0/runner/register", EnrollRequest{Name: "r", Capacity: capacity, Protocol: ProtocolVersion,
		Capabilities: &queue.Capabilities{Wall: &queue.WallReport{Engine: "srt", Levels: []string{queue.WallCopy}, InPlace: true}, Machine: machine}}, &e); code != 201 {
		t.Fatalf("enroll: %d", code)
	}
	if !strings.HasPrefix(e.Token, runnerTokenPrefix) || len(e.Token) != len(runnerTokenPrefix)+64 {
		t.Fatalf("runner token shape: %d", len(e.Token))
	}
	return e
}

// Each token reaches its own routes only, and a runner reaches only its own
// attempts. The main token reaches none of the runner protocol.
func TestTokenScopes(t *testing.T) {
	srv, q := newServerQ(t)
	a, b := enroll(t, srv, 1), enrollOther(t, srv, 1)
	j := makeJob(t, q, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"})
	// A's enroll spent the token; the bad bodies below are refused on
	// their body, with a token not spent.
	rearm(t, srv)
	for _, c := range []struct {
		tok, method, path string
		body              any
		want              int
	}{
		{mainTok, "GET", "/api/v0/runner/settings", nil, 401},
		{enrollTok, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, 401},
		{mainTok, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, 401},
		{mainTok, "POST", "/api/v0/runner/register", EnrollRequest{Name: "x", Capacity: 1, Protocol: ProtocolVersion}, 401},
		{a.Token, "POST", "/api/v0/runner/register", EnrollRequest{Name: "x", Capacity: 1, Protocol: ProtocolVersion}, 401},
		{"abr_wrong", "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, 401},
		{enrollTok, "POST", "/api/v0/runner/register", EnrollRequest{Name: "x", Capacity: 1, Protocol: 99}, 400},
		// A runner of protocol 4 is a pre-0.5.10 binary, the version an old
		// -gateway local runner speaks. It is refused at register and at its
		// next take, before any turn, so it never reaches the attempts/calls
		// route (gone in 0.5.10) with a 404 mid-turn.
		{a.Token, "POST", "/api/v0/runner/take", TakeRequest{Protocol: 4}, 400},
		{enrollTok, "POST", "/api/v0/runner/register", EnrollRequest{Name: "x", Capacity: 1, Protocol: 4}, 400},
		{enrollTok, "POST", "/api/v0/runner/register", EnrollRequest{Name: "x", Capacity: 65, Protocol: ProtocolVersion}, 400},
	} {
		if got := send(t, srv, c.tok, c.method, c.path, c.body, nil); got != c.want {
			t.Errorf("%s %s: %d, want %d", c.method, c.path, got, c.want)
		}
	}
	var taken TakenWork
	if code := send(t, srv, a.Token, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &taken); code != 200 || taken.Job.ID != j.ID {
		t.Fatalf("take: %d %+v", code, taken)
	}
	att := "/api/v0/runner/attempts/" + taken.Attempt.ID
	// b cannot touch a's attempt: not found, not refused, so it learns nothing.
	for _, op := range []string{"start", "heartbeat"} {
		if got := send(t, srv, b.Token, "POST", att+"/"+op, AttemptCall{Number: 1}, nil); got != 404 {
			t.Errorf("b %s on a's attempt: %d, want 404", op, got)
		}
	}
	if got := send(t, srv, b.Token, "POST", att+"/finish", Finishing(1, queue.Finish{Status: "finished"}), nil); got != 404 {
		t.Errorf("b finish on a's attempt: %d, want 404", got)
	}
	// The wrong number is stale.
	if got := send(t, srv, a.Token, "POST", att+"/start", AttemptCall{Number: 2}, nil); got != 409 {
		t.Errorf("wrong number: %d, want 409", got)
	}
	if got := send(t, srv, a.Token, "POST", att+"/start", AttemptCall{Number: 1}, nil); got != 200 {
		t.Errorf("start: %d", got)
	}
	// An unknown field is refused.
	if got := send(t, srv, a.Token, "POST", att+"/heartbeat", map[string]any{"number": 1, "x": 1}, nil); got != 400 {
		t.Errorf("unknown field: %d, want 400", got)
	}
	var beat AttemptBeat
	if got := send(t, srv, a.Token, "POST", att+"/heartbeat", AttemptCall{Number: 1}, &beat); got != 200 || beat.Cancel {
		t.Errorf("heartbeat: %d %+v", got, beat)
	}
	if _, err := q.Cancel(queue.DefaultTeam, j.ID); err != nil {
		t.Errorf("cancel: %v", err)
	}
	if got := send(t, srv, a.Token, "POST", att+"/heartbeat", AttemptCall{Number: 1}, &beat); got != 200 || !beat.Cancel {
		t.Errorf("heartbeat after cancel: %d %+v", got, beat)
	}
	if got := send(t, srv, a.Token, "POST", att+"/finish", Finishing(1, queue.Finish{Status: "cancelled"}), &j); got != 200 || j.State != "cancelled" {
		t.Errorf("finish: %d %+v", got, j)
	}
}

// A take with nothing queued waits, then answers 204; a job created while it
// waits is answered at once. The server's bound on a take is the default, well
// above the 5 s the second take asks for: under the 200 ms the other tests use,
// a job made later than that on a loaded machine met a 204 (run 46015114918).
func TestTakeLongPoll(t *testing.T) {
	srv, q := newServerQWait(t, MaxWait)
	a := enroll(t, srv, 1)
	path := "/api/v0/runner/take"
	start := time.Now()
	got := send(t, srv, a.Token, "POST", path, TakeRequest{WaitMS: 100, Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, nil)
	// A lower bound: a slow machine only makes the take longer.
	if took := time.Since(start); got != 204 || took < 90*time.Millisecond {
		t.Fatalf("empty take: %d after %s", got, took)
	}
	// The job is made from another goroutine once the take waits for work,
	// and the test waits for it, so a slow take cannot leave it running past
	// the end.
	made := make(chan error, 1)
	go func() {
		testwait.Until(t, "the take to wait for work", func() bool { return q.Listeners() == 1 })
		_, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Session: "s1", Prompt: "next"}, queue.Links{})
		made <- err
	}()
	var taken TakenWork
	got = send(t, srv, a.Token, "POST", path, TakeRequest{WaitMS: 30000, Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &taken)
	if err := <-made; err != nil {
		t.Fatal(err)
	}
	if got != 200 || taken.Job.Spec.Session != "s1" {
		t.Fatalf("take while a job is made: %d %+v", got, taken)
	}
}

// A runner's capabilities are checked at enroll and on its heartbeat.
func TestEnrollCapabilities(t *testing.T) {
	srv := newServer(t)
	bad := &queue.Capabilities{Machine: "con_short"}
	if code := send(t, srv, enrollTok, "POST", "/api/v0/runner/register", EnrollRequest{Name: "r", Capacity: 1, Protocol: ProtocolVersion, Capabilities: bad}, nil); code != 400 {
		t.Fatalf("bad capabilities at enroll: %d", code)
	}
	if code := send(t, srv, enrollTok, "POST", "/api/v0/runner/register", EnrollRequest{Name: "r", Capacity: 1, Protocol: ProtocolVersion, Labels: []string{"a b"}}, nil); code != 400 {
		t.Fatalf("bad label at enroll: %d", code)
	}
	e := enroll(t, srv, 1)
	if code := send(t, srv, e.Token, "POST", "/api/v0/runner/heartbeat", RunnerBeat{Protocol: ProtocolVersion, Generation: 1, Capacity: 1, Capabilities: bad}, nil); code != 400 {
		t.Fatalf("bad capabilities on a heartbeat: %d", code)
	}
	var rn queue.Runner
	good := &queue.Capabilities{OS: "linux", Arch: "arm64", Machine: testConnector}
	if code := send(t, srv, e.Token, "POST", "/api/v0/runner/heartbeat", RunnerBeat{Protocol: ProtocolVersion, Generation: 1, Capacity: 1, Capabilities: good}, &rn); code != 200 ||
		rn.Caps == nil || rn.Caps.Arch != "arm64" {
		t.Fatalf("heartbeat: %d %+v", code, rn.Caps)
	}
}

// The routes of a runner that no longer are, and the idle heartbeat, for the runner the token names.
func TestSessionRoutes(t *testing.T) {
	srv := newServer(t)
	a, b := enroll(t, srv, 1), enrollOther(t, srv, 1)
	// Control takes no blob and no report of a removed copy: Copy is retired.
	for path, method := range map[string]string{"removed": "POST", "blobs": "POST", "packs": "POST", "packs/fetch": "POST", "blobs/" + strings.Repeat("a", 64): "PUT"} {
		if got := send(t, srv, a.Token, method, "/api/v0/runner/"+path, map[string]string{"session": "s"}, nil); got != 404 {
			t.Errorf("%s %s: %d, want no such route", method, path, got)
		}
	}
	var rn queue.Runner
	// A beat's capacity is ignored since 0.6.11: the row's turns at once
	// stays as it was.
	if got := send(t, srv, a.Token, "POST", "/api/v0/runner/heartbeat", RunnerBeat{Protocol: ProtocolVersion}, &rn); got != 200 {
		t.Fatalf("idle heartbeat: %d %+v", got, rn)
	}
	before := rn.Capacity
	if got := send(t, srv, a.Token, "POST", "/api/v0/runner/heartbeat", RunnerBeat{Protocol: ProtocolVersion, Capacity: 5}, &rn); got != 200 || rn.Capacity != before {
		t.Fatalf("a heartbeat with capacity 5: %d %+v, want the row's %d", got, rn, before)
	}
	if got := send(t, srv, b.Token, "POST", "/api/v0/runner/heartbeat", RunnerBeat{Protocol: ProtocolVersion, Capacity: 1}, &rn); got != 200 || rn.ID != b.Runner.ID {
		t.Fatalf("b's heartbeat: %d %+v", got, rn)
	}
	if got := send(t, srv, a.Token, "POST", "/api/v0/runner/heartbeat", RunnerBeat{Protocol: ProtocolVersion, Capacity: 65}, nil); got != 400 {
		t.Fatalf("capacity 65: %d", got)
	}
}

// A runner reads the server's settings with its own token, fresh on each
// call: a hand edit on the server is in the next read. A token that is not
// a runner's is refused, and a broken file is 503 with why.
func TestRunnerSettings(t *testing.T) {
	q, err := openQueue(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	s, err := New(Config{Queue: q, TurnKeys: TurnKeysOf(mainTok), EnrollToken: enrollTok, Settings: settings.NewFiles(dir)})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(func() { srv.Close(); q.Close() })
	a, b := enroll(t, srv, 1), enrollOther(t, srv, 1)
	path := "/api/v0/runner/settings"
	var got settings.RunnerSettings
	if code := send(t, srv, a.Token, "GET", path, nil, &got); code != 200 || len(got.Permissions.HomeFiles) != 0 {
		t.Fatalf("no files: %d %+v", code, got)
	}
	if err := os.WriteFile(filepath.Join(dir, settings.PolicyFile), []byte("home_files = [\"~/.gitconfig\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := send(t, srv, a.Token, "GET", path, nil, &got); code != 200 || !slices.Equal(got.Permissions.HomeFiles, []string{"~/.gitconfig"}) {
		t.Fatalf("after a hand edit: %d %+v", code, got)
	}
	if code := send(t, srv, b.Token, "GET", path, nil, nil); code != 200 {
		t.Errorf("another runner's own read: %d", code)
	}
	for _, tok := range []string{mainTok, enrollTok} {
		if code := send(t, srv, tok, "GET", path, nil, nil); code != 401 {
			t.Errorf("another token: %d", code)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, settings.PolicyFile), []byte("home_files = git\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := send(t, srv, a.Token, "GET", path, nil, nil); code != 503 {
		t.Fatalf("a broken file: %d", code)
	}
}

// A runner gets the settings version with the settings, from one read, so a
// turn on it records the version it ran under; and the history budget, so its
// own replay keeps the person's.
func TestRunnerSettingsVersion(t *testing.T) {
	q, err := openQueue(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), settings.DBFile)
	db, err := settings.OpenDB(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	settingstest.Set(t, path, `{"home_files":["~/mine"]}`)
	settingstest.Set(t, path, `{"context.history_budget":0.25}`)
	s, err := New(Config{Queue: q, TurnKeys: TurnKeysOf(mainTok), EnrollToken: enrollTok, Settings: db})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(func() { srv.Close(); q.Close(); db.Close() })
	a := enroll(t, srv, 1)
	var got settings.RunnerSettings
	if code := send(t, srv, a.Token, "GET", "/api/v0/runner/settings", nil, &got); code != 200 || got.SettingsVersion != 2 || !slices.Equal(got.Permissions.HomeFiles, []string{"~/mine"}) || got.Budget != 0.25 {
		t.Fatalf("%d %+v", code, got)
	}
}

// testConnector is the connector id of testFolders: the runners the tests
// enroll report it, so they take the jobs that name its folders.
const testConnector = "con_0123456789abcdef"

func testFolders(t *testing.T) (*folders.Registry, error) {
	p := filepath.Join(t.TempDir(), "folders.json")
	if err := os.WriteFile(p, []byte(`{"machine":"`+testConnector+`","folders":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return folders.Open(p)
}
