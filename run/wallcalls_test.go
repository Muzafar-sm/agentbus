package run

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/redact"
	"github.com/staysup/agentbus/store"
)

// refusedEvent is a wall.refused as the record's JSON holds it.
type refusedEvent struct {
	ID       string   `json:"id"`
	Tool     string   `json:"tool_id"`
	Name     string   `json:"tool_name"`
	Commands []string `json:"commands"`
	Text     string   `json:"text"`
	Refused  struct {
		Path        string `json:"path"`
		Operation   string `json:"operation"`
		Process     string `json:"process"`
		Unconfirmed bool   `json:"unconfirmed"`
		More        int    `json:"more"`
		MoreCalls   int    `json:"more_calls"`
	} `json:"refused"`
}

// callsRecord is a walled turn t_1 of session s_1 in a record of its own,
// still running, and the engine that ends it. report is its wall's.
type callsRecord struct {
	t        *testing.T
	path     string // the store's file
	st       *store.Store
	e        *Engine
	report   []WallRefusal
	expected []harness.ExpectedPath
	n        int
}

func newCallsRecord(t *testing.T) *callsRecord {
	t.Helper()
	path := filepath.Join(t.TempDir(), "events.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	r := &callsRecord{t: t, path: path, st: st}
	r.start()
	r.add(event.Event{Kind: event.TurnStarted, Text: "hi", Wall: &event.Wall{Level: WallCopy}})
	r.add(event.Event{Kind: event.RunStarted, Hold: "h_1"})
	return r
}

// start is a runner's engine started on the record.
func (r *callsRecord) start() {
	r.t.Helper()
	e, err := New(Config{Store: r.st, WallRefused: func(string) ([]WallRefusal, bool) { return r.report, false }})
	if err != nil {
		r.t.Fatal(err)
	}
	r.e = e
}

func (r *callsRecord) add(ev event.Event) {
	r.t.Helper()
	r.n++
	ev.ID, ev.Time, ev.Session, ev.Turn = fmt.Sprintf("e_%d", r.n), time.Unix(int64(r.n), 0), "s_1", "t_1"
	if _, _, err := r.st.Append(ev); err != nil {
		r.t.Fatal(err)
	}
}

// call stores a tool call of vendor's format and its result; failed is nil
// where the format has no error flag.
func (r *callsRecord) call(vendor, id, tool, input, out string, failed *bool) {
	r.t.Helper()
	r.add(event.Event{Kind: event.ToolRequested, Vendor: vendor, ToolID: id, ToolName: tool, ToolInput: json.RawMessage(input)})
	r.result(vendor, id, out, failed)
}

func (r *callsRecord) result(vendor, id, out string, failed *bool) {
	r.t.Helper()
	r.add(event.Event{Kind: event.ToolCompleted, Vendor: vendor, ToolID: id, ToolOutput: out, ToolError: failed})
}

// end records what the turn was refused, as its end does.
func (r *callsRecord) end() {
	r.e.recordRefused(turn{session: "s_1", id: "t_1"}, "/wall", time.Unix(99, 0), r.expected)
}

func (r *callsRecord) refused() []refusedEvent {
	r.t.Helper()
	recs, err := r.st.After(0, store.Filter{Turn: "t_1"}, 1000)
	if err != nil {
		r.t.Fatal(err)
	}
	var out []refusedEvent
	for _, rec := range recs {
		if rec.Kind != event.WallRefused {
			continue
		}
		var ev refusedEvent
		if err := json.Unmarshal(rec.Data, &ev); err != nil {
			r.t.Fatal(err)
		}
		out = append(out, ev)
	}
	return out
}

func (r *callsRecord) ids() (out []string) {
	for _, ev := range r.refused() {
		out = append(out, ev.Tool)
	}
	return out
}

func is(b bool) *bool { return &b }

const linuxRefusal = "touch: cannot touch '/home/me/a': Read-only file system"

// Two refused calls of a turn are both recorded, with each one's id, tool and
// command, for each format own replay reads and for agy's. With no report of
// the wall, as on Linux, the record says that only the words were seen, and
// names no path.
func TestEveryRefusedCallIsRecorded(t *testing.T) {
	for _, c := range []struct {
		vendor, tool, input string
		failed              *bool
	}{
		{"anthropic", "Bash", `{"command":%q}`, is(true)},
		{"openai", "exec_command", `{"cmd":%q}`, nil},
		{"openai", "bash", `{"command":%q}`, nil},
		{"gemini", "run_command", `{"CommandLine":%q}`, nil},
	} {
		t.Run(c.vendor+"/"+c.tool, func(t *testing.T) {
			r := newCallsRecord(t)
			r.call(c.vendor, "k1", c.tool, fmt.Sprintf(c.input, "touch /home/me/a"), linuxRefusal, c.failed)
			r.call(c.vendor, "k2", c.tool, fmt.Sprintf(c.input, "ls"), "a.go", nil)
			r.call(c.vendor, "k3", c.tool, fmt.Sprintf(c.input, "ps"), "zsh: operation not permitted: ps", c.failed)
			r.end()
			got := r.refused()
			if len(got) != 2 {
				t.Fatalf("recorded %+v, want the 2 refused calls", got)
			}
			for i, want := range []struct{ id, cmd string }{{"k1", "touch /home/me/a"}, {"k3", "ps"}} {
				g := got[i]
				if g.Tool != want.id || g.Name != c.tool || !reflect.DeepEqual(g.Commands, []string{want.cmd}) ||
					!g.Refused.Unconfirmed || g.Refused.Path != "" || !strings.Contains(g.Text, "AgentBus saw only the words") {
					t.Errorf("refused call %d: %+v, want %+v, unconfirmed", i, g, want)
				}
			}
		})
	}
}

// On macOS a write the wall's report holds is tied to the call whose result
// names its path beside the words, and to the first such call only: a later
// one may have only printed them. A path that is part of a longer one, or on
// another line, ties nothing. A call's write is kept before those of no call,
// within the turn's 20.
func TestRefusedWriteNamesItsCall(t *testing.T) {
	r := newCallsRecord(t)
	r.call("anthropic", "k1", "Bash", `{"command":"echo x > /tmp/gate"}`, "sh: /tmp/gate: Operation not permitted", is(true))
	r.call("anthropic", "k2", "Bash", `{"command":"cat log"}`, "sh: /tmp/gate: Operation not permitted", is(false))
	r.call("anthropic", "k3", "Bash", `{"command":"x"}`, "/Users/me/f0\nsh: /Users/me/f1.txt: Operation not permitted", is(true))
	for i := range RefusalsKept + 2 {
		r.report = append(r.report, WallRefusal{Path: fmt.Sprintf("/Users/me/f%d", i), Operation: "file-write-data", Process: "node"})
	}
	r.report = append(r.report, WallRefusal{Path: "/private/tmp/gate", Operation: "file-write-create", Process: "sh"})
	r.end()
	by := map[string]refusedEvent{}
	none := 0
	for _, ev := range r.refused() {
		if ev.Tool == "" {
			none++
			continue
		}
		if _, twice := by[ev.Tool]; twice {
			t.Errorf("call %s is recorded twice", ev.Tool)
		}
		by[ev.Tool] = ev
	}
	if k := by["k1"]; k.Refused.Path != "/private/tmp/gate" || k.Refused.Operation != "file-write-create" || k.Refused.Process != "sh" || k.Refused.Unconfirmed {
		t.Errorf("the call whose result names the refused write: %+v", k)
	}
	for _, id := range []string{"k2", "k3"} {
		if k := by[id]; !k.Refused.Unconfirmed || k.Refused.Path != "" {
			t.Errorf("call %s, tied to no write of the report: %+v", id, k)
		}
	}
	if none != RefusalsKept-1 {
		t.Errorf("%d writes name no call, want the first %d", none, RefusalsKept-1)
	}
}

// A call is recorded once: when the vendor's requests repeat its result, when
// the turn's end is read again, and when the runner stopped before the turn's
// end was stored and starts again, twice.
func TestRefusedCallIsRecordedOnce(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		t.Run(fmt.Sprintf("stopped=%v", stopped), func(t *testing.T) {
			r := newCallsRecord(t)
			r.call("anthropic", "k1", "Bash", `{"command":"touch /home/me/a"}`, linuxRefusal, is(true))
			r.result("anthropic", "k1", linuxRefusal, is(true))
			r.call("anthropic", "k2", "Bash", `{"command":"ps"}`, "zsh: operation not permitted: ps", is(true))
			if !stopped {
				r.end()
			}
			r.start()
			r.start()
			r.end()
			if got := r.ids(); !reflect.DeepEqual(got, []string{"k1", "k2"}) {
				t.Fatalf("recorded %v, want k1 and k2, each once", got)
			}
		})
	}
}

// refusedWrites is a call whose result names n refused files of dir, and the
// wall's report of them.
func (r *callsRecord) refusedWrites(id, dir string, n int) {
	r.t.Helper()
	var out strings.Builder
	for i := range n {
		p := fmt.Sprintf("%s/f%c%c", dir, 'a'+i/26, 'a'+i%26)
		fmt.Fprintf(&out, "cp: %s: Operation not permitted\n", p)
		r.report = append(r.report, WallRefusal{Path: p, Operation: "file-write-create", Process: "cp"})
	}
	in, _ := json.Marshal(map[string]string{"command": "cp -r src " + dir})
	r.call("anthropic", id, "Bash", string(in), out.String(), is(true))
}

// A turn's record has at most RefusalsKept refused writes, those of a call
// too, and counts the rest. One call's many writes leave room for the next
// call's, and only a call's first event holds its commands. Calls no write
// names have events of their own, as many at most, and the rest are counted.
func TestRefusalsOfCallsAreBounded(t *testing.T) {
	r := newCallsRecord(t)
	r.refusedWrites("cp", "/Users/me/out", 300)
	r.refusedWrites("late", "/Users/me/late", 1)
	for i := range RefusalsKept + 5 {
		r.call("anthropic", fmt.Sprintf("words%d", i), "Bash", `{"command":"ps"}`, "zsh: operation not permitted: ps", is(true))
	}
	r.end()
	got := r.refused()
	writes, words, commands := map[string]int{}, 0, 0
	for _, ev := range got {
		if ev.Refused.Path != "" {
			writes[ev.Tool]++
			commands += len(ev.Commands)
		} else {
			words++
		}
	}
	if !reflect.DeepEqual(writes, map[string]int{"cp": RefusalsKept - 1, "late": 1}) || words != RefusalsKept {
		t.Errorf("recorded the writes %v and %d calls of words only, want %d writes in all, one of them late's, and %d calls", writes, words, RefusalsKept, RefusalsKept)
	}
	if commands != 2 {
		t.Errorf("%d events of the 2 calls hold a command, want the first of each", commands)
	}
	if last := got[len(got)-1].Refused; last.More != 301-RefusalsKept || last.MoreCalls != 5 {
		t.Errorf("the last event: %+v, want more %d and more_calls 5", last, 301-RefusalsKept)
	}
}

// Calls whose refused writes are all past the turn's RefusalsKept are named
// still, by an event with no path that does not say unconfirmed: the wall
// did refuse them.
func TestCallsPastTheWritesKeptAreNamed(t *testing.T) {
	r := newCallsRecord(t)
	for i := range 2*RefusalsKept + 5 {
		r.refusedWrites(fmt.Sprintf("k%d", i), fmt.Sprintf("/Users/me/d%d", i), 1)
	}
	r.end()
	got := r.refused()
	if len(got) != 2*RefusalsKept {
		t.Fatalf("%d events, want %d", len(got), 2*RefusalsKept)
	}
	for i, ev := range got {
		if ev.Tool != fmt.Sprintf("k%d", i) || len(ev.Commands) != 1 || ev.Refused.Unconfirmed || (ev.Refused.Path != "") != (i < RefusalsKept) {
			t.Errorf("event %d: %+v", i, ev)
		}
	}
	if last := got[len(got)-1].Refused; last.More != RefusalsKept+5 || last.MoreCalls != 5 {
		t.Errorf("the last event: %+v, want more %d and more_calls 5", last, RefusalsKept+5)
	}
}

// The turn's last event keeps what it says of the rest when the turn is read
// again: a result that came after the first read adds no event behind it.
func TestReadAgainKeepsWhatTheLastEventSays(t *testing.T) {
	r := newCallsRecord(t)
	for i := range RefusalsKept + 5 {
		r.report = append(r.report, WallRefusal{Path: fmt.Sprintf("/Users/me/f%d", i), Operation: "file-write-data", Process: "node"})
	}
	r.end()
	r.call("anthropic", "late", "Bash", `{"command":"ps"}`, "zsh: operation not permitted: ps", is(true))
	r.start()
	got := r.refused()
	if last := got[len(got)-1].Refused; len(got) != RefusalsKept || last.More != 5 {
		t.Errorf("%d events, the last %+v, want %d and more 5", len(got), last, RefusalsKept)
	}
}

// A turn's refusals are stored together: when one cannot be, none is, so the
// next start reads the turn as one never read.
func TestRefusalsAreStoredTogether(t *testing.T) {
	r := newCallsRecord(t)
	r.call("anthropic", "k1", "Bash", `{"command":"touch /home/me/a"}`, linuxRefusal, is(true))
	r.call("anthropic", "k2", "Bash", `{"command":"ps"}`, "zsh: operation not permitted: ps", is(true))
	allow := r.refuseToStore("k2")
	r.end()
	if got := r.ids(); len(got) != 0 {
		t.Fatalf("recorded %v, though k2's could not be stored", got)
	}
	allow()
	r.start()
	if got := r.ids(); !reflect.DeepEqual(got, []string{"k1", "k2"}) {
		t.Fatalf("after the runner started again: %v, want k1 and k2", got)
	}
}

// The words in a file the agent only read are no refusal when the harness
// says the tool worked and it ran no command. Where nothing says so (a format
// with no error flag, or a command that prints the file), the call is
// recorded as unconfirmed: it looks the same as touch x; echo done.
func TestRefusalWordsInAFileRead(t *testing.T) {
	const file = "the docs say: Operation not permitted"
	r := newCallsRecord(t)
	r.call("anthropic", "read", "Read", `{"file_path":"/a.md"}`, file, is(false))
	r.call("anthropic", "write", "Write", `{"file_path":"/x"}`, "EPERM: operation not permitted, open '/x'", is(true))
	r.call("anthropic", "cat", "Bash", `{"command":"cat /a.md"}`, file, is(false))
	r.call("openai", "noflag", "read", `{"filePath":"/a.md"}`, file, nil)
	r.end()
	if got := r.ids(); !reflect.DeepEqual(got, []string{"write", "cat", "noflag"}) {
		t.Fatalf("recorded %v, want write, cat and noflag, never read", got)
	}
	for _, ev := range r.refused() {
		if !ev.Refused.Unconfirmed {
			t.Errorf("%s says the wall refused it: %+v", ev.Tool, ev)
		}
	}
}

// Calls that share an id, as the Gemini API's own do, are each recorded, with
// no command: which of them a result is of is not known.
func TestRefusedCallsThatShareAnID(t *testing.T) {
	r := newCallsRecord(t)
	r.call("gemini", "run_command", "run_command", `{"CommandLine":"touch /home/me/a"}`, linuxRefusal, nil)
	r.call("gemini", "run_command", "run_command", `{"CommandLine":"ps"}`, "ps: Operation not permitted", nil)
	r.end()
	got := r.refused()
	if len(got) != 2 || got[0].Commands != nil || got[1].Commands != nil || got[0].Name != "run_command" {
		t.Fatalf("recorded %+v, want both, with no command", got)
	}
}

// A secret in a refused command is hidden in its wall.refused as everywhere
// in the record, also one AgentBus learned only after the call was stored, and
// a long command is cut at a word.
func TestSecretInARefusedCommandIsHidden(t *testing.T) {
	const secret = "FAKErefusedcommandsecret0123456789"
	r := newCallsRecord(t)
	in, _ := json.Marshal(map[string]string{"command": "TOKEN=" + secret + " touch /home/me/a " + strings.Repeat("word ", 2000)})
	r.call("anthropic", "k1", "Bash", string(in), linuxRefusal, is(true))
	redact.Known.Remember(secret)
	r.end()
	got := r.refused()
	if len(got) != 1 || len(got[0].Commands) != 1 {
		t.Fatalf("recorded %+v, want the call and its command", got)
	}
	cmd := got[0].Commands[0]
	if strings.Contains(cmd, secret) || !strings.HasPrefix(cmd, "TOKEN=[hidden] touch /home/me/a word") {
		t.Errorf("the command is recorded as %.80q", cmd)
	}
	if len(cmd) > 5000 || !strings.HasSuffix(cmd, "word (cut)") {
		t.Errorf("a long command is %d bytes, ending %q", len(cmd), cmd[len(cmd)-20:])
	}
}

// refuseToStore makes the store refuse the wall.refused that names call id,
// until allow is called.
func (r *callsRecord) refuseToStore(id string) (allow func()) {
	r.t.Helper()
	db, err := sql.Open("sqlite", r.path)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON events WHEN NEW.kind = 'wall.refused'
		AND json_extract(NEW.data, '$.tool_id') = '` + id + `' BEGIN SELECT RAISE(ABORT, 'no'); END`); err != nil {
		r.t.Fatal(err)
	}
	return func() {
		if _, err := db.Exec(`DROP TRIGGER refuse`); err != nil {
			r.t.Fatal(err)
		}
	}
}

// A turn left open whose refused calls could not be stored stays open, so the
// next start records them: the start that could not says so.
func TestLeftCallsThatCouldNotBeStoredAreReadAgain(t *testing.T) {
	r := newCallsRecord(t)
	r.call("anthropic", "k1", "Bash", `{"command":"ps"}`, "zsh: operation not permitted: ps", is(true))
	allow := r.refuseToStore("k1")
	if _, err := New(Config{Store: r.st}); err == nil {
		t.Error("a start that could not record a left turn's refused calls succeeded")
	}
	allow()
	r.start()
	if got := r.ids(); !reflect.DeepEqual(got, []string{"k1"}) {
		t.Fatalf("after the next start: %v, want k1", got)
	}
}

// A write on the harness's list of expected ones is the call's when a call's
// result names it; the CLI's own there stay expected, with no call.
func TestExpectedWriteACallNamesIsTheCalls(t *testing.T) {
	r := newCallsRecord(t)
	r.expected = []harness.ExpectedPath{{Root: "/Users/me/.claude", Rel: "*", Why: "on purpose"}}
	r.call("anthropic", "k1", "Bash", `{"command":"touch /Users/me/.claude/a"}`, "touch: /Users/me/.claude/a: Operation not permitted", is(true))
	r.report = []WallRefusal{{Path: "/Users/me/.claude/own", Operation: "file-write-create", Process: "claude"},
		{Path: "/Users/me/.claude/a", Operation: "file-write-create", Process: "touch"}}
	r.end()
	got := r.refused()
	if len(got) != 2 || got[0].Tool != "" || got[0].Text != "on purpose" || got[1].Tool != "k1" ||
		got[1].Refused.Path != "/Users/me/.claude/a" || got[1].Refused.Unconfirmed || got[1].Text == "on purpose" {
		t.Fatalf("recorded %+v, want the CLI's own write as expected and k1's as its own", got)
	}
}

// A path is named whole: before a space, a colon, a quote or the line's end,
// and never as a part of a longer one.
func TestNamesPath(t *testing.T) {
	for line, want := range map[string]bool{
		"Operation not permitted writing /tmp/gate (errno 1)": true, "sh: /tmp/gate: Operation not permitted": true,
		"open '/private/tmp/gate'": true, "/tmp/gate/child: x": false, "/tmp/gate2 x": false, "/x/tmp/gate x": false,
	} {
		if got := namesPath(line, "/private/tmp/gate"); got != want {
			t.Errorf("%q names the path: %v, want %v", line, got, want)
		}
	}
}
