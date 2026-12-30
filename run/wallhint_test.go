package run

import (
	"strings"
	"testing"

	"github.com/staysup/agentbus/redact"
	"github.com/staysup/agentbus/replay"
)

const dontLine = "Don't try another path or tool to get around it; the wall refuses the same."

func testHint() *wallHint {
	expected := func(p string) int {
		if strings.HasPrefix(p, "/Users/me/.claude.json") {
			return 0
		}
		return -1
	}
	return newWallHint([]string{"/copy", "/temps/s"}, "/temps/s/", "t_1", "/wall", expected)
}

// A refused write the wall's report holds is named, with the one way round it
// for its kind, and the line that says not to try another: a write in the
// shared /tmp is told the turn's $TMPDIR (case 1 of 12-15), one anywhere else
// the paths the turn may write (case 3). Each kind comes once a turn, and a
// write a note already looked at is not named again.
func TestWallNoteNamesTheRefusal(t *testing.T) {
	w := testHint()
	got := w.note([]WallRefusal{{Path: "/private/tmp/gate.95226", Operation: "file-write-create", Process: "sh"}})
	want := "Refused by this turn's wall: writing /private/tmp/gate.95226. To keep temporary files, use $TMPDIR (/temps/s/).\n" + dontLine
	if got != want {
		t.Fatalf("a refused /tmp write:\n got %q\nwant %q", got, want)
	}
	got = w.note([]WallRefusal{
		{Path: "/private/tmp/gate.95226", Operation: "file-write-create", Process: "sh"},
		{Path: "/private/var/folders/k5/xyz/T/tmp.AbC123", Operation: "file-write-create", Process: "mktemp"},
		{Path: "/Users/me/project/a.txt", Operation: "file-write-unlink", Process: "rm"},
	})
	want = "Refused by this turn's wall: removing /Users/me/project/a.txt. This turn may write only in: /copy, /temps/s.\n" + dontLine
	if got != want {
		t.Fatalf("a refused write outside, after a temp one was named:\n got %q\nwant %q", got, want)
	}
	// A second write of a kind already named is not named again: the
	// refusal gets the general note instead, and after it nothing more.
	if got := w.note([]WallRefusal{{Path: "/Users/me/other", Operation: "file-write-create", Process: "touch"}}); !strings.Contains(got, "If it was this turn's wall") {
		t.Errorf("a second write of a kind already named did not bring the general note: %q", got)
	}
	if got := w.note([]WallRefusal{{Path: "/Users/me/third", Operation: "file-write-create", Process: "touch"}}); got != "" {
		t.Errorf("a note came after every kind was given: %q", got)
	}
}

// Two kinds at once are one line each, then the one line not to try another,
// and the count says how many more writes of a kind there were.
func TestWallNoteTwoKinds(t *testing.T) {
	got := testHint().note([]WallRefusal{
		{Path: "/Users/me/project/a.txt", Operation: "file-write-create", Process: "sh"},
		{Path: "/tmp/x", Operation: "file-write-create", Process: "sh"},
		{Path: "/tmp/y.*", Operation: "file-write-create", Process: "sh", Count: 3},
	})
	want := "Refused by this turn's wall: writing /tmp/x (and 3 more like it). To keep temporary files, use $TMPDIR (/temps/s/).\n" +
		"Refused by this turn's wall: writing /Users/me/project/a.txt. This turn may write only in: /copy, /temps/s.\n" + dontLine
	if got != want {
		t.Fatalf("\n got %q\nwant %q", got, want)
	}
}

// A refusal the report does not hold (a refused ps, a write the log has not
// shown yet, Linux, where nothing is kept) brings the general note, once a
// turn; a harness's own refused write, which the record labels expected, is
// not the agent's and is never named. A write the report holds later is
// named then.
func TestWallNoteGeneralWhenTheReportHoldsNone(t *testing.T) {
	w := testHint()
	own := []WallRefusal{{Path: "/Users/me/.claude.json.tmp.1.2", Operation: "file-write-create", Process: "claude"}}
	got := w.note(own)
	if !strings.Contains(got, "If it was this turn's wall") || !strings.Contains(got, "GET /api/v0/turns/t_1/processes") ||
		!strings.Contains(got, "  - /copy\n") || strings.Contains(got, ".claude.json") {
		t.Fatalf("not the general note: %q", got)
	}
	if got := w.note(own); got != "" {
		t.Errorf("the general note came twice: %q", got)
	}
	got = w.note(append(own, WallRefusal{Path: "/tmp/late", Operation: "file-write-create", Process: "sh"}))
	if !strings.HasPrefix(got, "Refused by this turn's wall: writing /tmp/late.") {
		t.Errorf("a write the report held later was not named: %q", got)
	}
}

// A refusal always gets a note while one is left to give: a temp write was
// named, then a ps is refused while the report holds a new temp write. That
// kind was named already, so the call gets the general note, which says
// where the turn's processes are; once given, it never comes again.
func TestWallNoteGeneralWhenNoNamedLineIsLeft(t *testing.T) {
	w := testHint()
	if got := w.note([]WallRefusal{{Path: "/tmp/a", Operation: "file-write-create", Process: "sh"}}); !strings.HasPrefix(got, "Refused by this turn's wall: writing /tmp/a.") {
		t.Fatalf("the first temp write was not named: %q", got)
	}
	report := []WallRefusal{
		{Path: "/tmp/a", Operation: "file-write-create", Process: "sh"},
		{Path: "/tmp/b", Operation: "file-write-create", Process: "sh"},
	}
	if got := w.note(report); !strings.Contains(got, "If it was this turn's wall") || !strings.Contains(got, "GET /api/v0/turns/t_1/processes") {
		t.Fatalf("a refusal with no named line left got no general note: %q", got)
	}
	if got := w.note(append(report, WallRefusal{Path: "/tmp/c", Operation: "file-write-create", Process: "sh"})); got != "" {
		t.Errorf("the general note came twice: %q", got)
	}
}

// The note names the calls whose results hold the refusal, a long list and a
// long command cut short, and a known secret hidden.
func TestWallNoteNamesTheCalls(t *testing.T) {
	const secret = "FAKEnotecommandsecret0123456789"
	redact.Known.Remember(secret)
	e := &Engine{cfg: Config{}}
	e.wallHints.set("s", "t_1", testHint())
	calls := []replay.RefusedCall{
		{ID: "k1", Tool: "Bash", Commands: []string{"TOKEN=" + secret + " touch /x\necho done"}},
		{ID: "k2", Tool: "Write"}, {ID: "k3"}, {ID: "k4"}, {ID: "k5"}, {ID: "k6"}, {ID: "k7"}}
	got := e.WallNote("s", "t_1", calls)
	want := "\nThe refusal is in the result of: Bash call k1 (TOKEN=[hidden] touch /x echo done); Write call k2; call k3; call k4; call k5; and 2 more."
	if !strings.HasSuffix(got, want) || !strings.Contains(got, "If it was this turn's wall") {
		t.Fatalf("the note:\n%s\nwant it to end %q", got, want)
	}
	if got := e.WallNote("s", "t_1", calls); got != "" {
		t.Errorf("a second note came for a kind already given: %q", got)
	}
}
