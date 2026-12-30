package releasecheck

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// The check scripts wait for a turn to end by its state, as the API says it.
// When the states took A2A's names (finished became completed, stopped became
// canceled), the scripts kept the old ones, so launch-check.sh waited out every
// turn that had completed and failed the release it checks. This test ties the
// scripts' words to the record's.
var (
	endedStates = []string{store.TurnCompleted, store.TurnFailed, store.TurnCanceled}
	liveStates  = []string{queue.TurnSubmitted, store.TurnWorking}
)

func readTool(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func sameStates(got, want []string) bool {
	a, b := slices.Clone(got), slices.Clone(want)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func TestCheckScriptsWaitForTheRecordsEndedStates(t *testing.T) {
	caseRe := regexp.MustCompile(`case "\$state" in\s+([a-z-]+(?: \| [a-z-]+)+)\)`)
	// Every test of $state in brackets, and the one form this test can read: a
	// check written another way fails here instead of going unread.
	testRe := regexp.MustCompile(`\[[^\]\n]*\$\{?state\b[^\]\n]*\]`)
	okRe := regexp.MustCompile(`^\[ "\$state" = (?:([a-z-]+)|"([a-z-]+)"|'([a-z-]+)') \]$`)
	for _, name := range []string{"launch-check.sh", "subagents-check.sh", "tools-check.sh"} {
		s := readTool(t, name)
		lists := caseRe.FindAllStringSubmatch(s, -1)
		if n := strings.Count(s, `case "$state" in`); n == 0 || n != len(lists) {
			t.Errorf("%s: read %d lists of ended states of %d", name, len(lists), n)
		}
		for _, m := range lists {
			if got := strings.Split(m[1], " | "); !sameStates(got, endedStates) {
				t.Errorf("%s: waits for %v, the record's ended states are %v", name, got, endedStates)
			}
		}
		checks := testRe.FindAllString(s, -1)
		if len(checks) == 0 {
			t.Errorf("%s: no check of a turn that ended well found", name)
		}
		for _, c := range checks {
			m := okRe.FindStringSubmatch(c)
			if m == nil {
				t.Errorf("%s: cannot read the state check %s", name, c)
				continue
			}
			if got := m[1] + m[2] + m[3]; got != store.TurnCompleted {
				t.Errorf("%s: takes %q as a turn that ended well, the record says %q", name, got, store.TurnCompleted)
			}
		}
	}
}

func TestAgentTestNamesTheRecordsStates(t *testing.T) {
	s := readTool(t, filepath.Join("agenttest", "agenttest.py"))
	for _, l := range []struct {
		name string
		want []string
	}{{"ENDED", endedStates}, {"LIVE", liveStates}} {
		m := regexp.MustCompile(`(?m)^` + l.name + ` = \(([^)]*)\)`).FindStringSubmatch(s)
		if m == nil {
			t.Errorf("agenttest.py: no %s found", l.name)
			continue
		}
		var got []string
		for _, w := range strings.Split(m[1], ",") {
			got = append(got, strings.Trim(strings.TrimSpace(w), `"'`))
		}
		if !sameStates(got, l.want) {
			t.Errorf("agenttest.py: %s is %v, the record's states are %v", l.name, got, l.want)
		}
	}

	// Every place the script reads a turn's state, by .get("state") or by
	// ["state"], and the forms of check this test can read: == or != with one
	// quoted name, and in or not in ENDED or LIVE. A check written another way
	// fails here instead of going unread. A seed turn that did not end well is
	// the one check written with !=. The others wait for one state by name,
	// which must be one the API still says.
	readRe := regexp.MustCompile(`\.get\(\s*["']state["']\s*(?:,[^)\n]*)?\)|\[\s*["']state["']\s*\]`)
	opRe := regexp.MustCompile(`^(?:==|!=|<|>|\.|\[|(?:not\s+in|in|is)\b)`)
	nameRe := regexp.MustCompile(`^(==|!=)\s*(?:"([a-z-]+)"|'([a-z-]+)')\s*(?:[:)\]},]|$|(?:and|or|if|else)\b)`)
	listRe := regexp.MustCompile(`^(?:not\s+)?in\s+(?:ENDED|LIVE)\b`)
	turnedRe := regexp.MustCompile(`(?:==|!=|<|>|\b(?:in|is|not))\s*(?:\([^()]*\)|[\w.\[\]]+)?$`)
	known := slices.Concat(endedStates, liveStates)
	checks, wellEnded := 0, 0
	for n, line := range strings.Split(s, "\n") {
		for _, at := range readRe.FindAllStringIndex(line, -1) {
			before, after := line[:at[0]], strings.TrimSpace(line[at[1]:])
			if turnedRe.MatchString(before) {
				t.Errorf("agenttest.py:%d: cannot read the state check %s", n+1, strings.TrimSpace(line))
				continue
			}
			if !opRe.MatchString(after) {
				continue // the state is passed on or printed, not checked
			}
			checks++
			if listRe.MatchString(after) {
				continue
			}
			m := nameRe.FindStringSubmatch(after)
			if m == nil {
				t.Errorf("agenttest.py:%d: cannot read the state check %s", n+1, strings.TrimSpace(line))
				continue
			}
			got := m[2] + m[3]
			if !slices.Contains(known, got) {
				t.Errorf("agenttest.py:%d: compares a turn's state with %q, the record's states are %v", n+1, got, known)
			}
			if m[1] == "!=" {
				wellEnded++
				if got != store.TurnCompleted {
					t.Errorf("agenttest.py:%d: takes %q as a turn that ended well, the record says %q", n+1, got, store.TurnCompleted)
				}
			}
		}
	}
	if checks == 0 {
		t.Error("agenttest.py: no check of a turn's state found")
	}
	if wellEnded == 0 {
		t.Error("agenttest.py: no check of a turn that ended well found")
	}
}
