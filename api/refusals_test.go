package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// testClock is a clock a test moves.
type testClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *testClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.at }
func (c *testClock) pass(d time.Duration) {
	c.mu.Lock()
	c.at = c.at.Add(d)
	c.mu.Unlock()
}

// One caller's same refusal within a minute is answered each time and recorded
// once; the next one recorded says how many were left out. Another caller's,
// action's or object's is its own.
func TestRepeatedRefusalsAreCounted(t *testing.T) {
	t.Parallel()
	x := newSessionRuleEnv(t)
	clock := &testClock{at: time.Now()}
	x.api.cfg.Now = clock.now
	pol := `"policy":{"allow":[{"action":"read","on":"Session::none"}]}`
	a, b := keyWith(t, x.env, token, "a", pol), keyWith(t, x.env, token, "b", pol)
	ask := func(k MadeKey, path string, times int) {
		t.Helper()
		for range times {
			if code, raw := with(t, x.env, k.Key, "GET", path, ""); code != http.StatusForbidden || !strings.Contains(raw, `"rule"`) {
				t.Fatalf("GET %s: %d %s, want 403 each time", path, code, raw)
			}
		}
	}
	recorded := func() string {
		var out []string
		for _, e := range refusals(t, x.env) {
			out = append(out, e.By.KeyName+" "+e.Action+" "+strconv.Itoa(e.Repeats))
		}
		return strings.Join(out, ", ")
	}
	ask(a, "/api/v0/sessions/"+x.s1, 5)
	ask(b, "/api/v0/sessions/"+x.s1, 1)
	ask(a, "/api/v0/sessions/"+x.s2, 1)
	ask(a, "/api/v0/turns/"+x.t1, 1)
	want := "a getSession 0, b getSession 0, a getSession 0, a getTurn 0"
	if got := recorded(); got != want {
		t.Errorf("within a minute: %s; want %s", got, want)
	}
	clock.pass(59 * time.Second)
	ask(a, "/api/v0/sessions/"+x.s1, 1)
	clock.pass(time.Second)
	ask(a, "/api/v0/sessions/"+x.s1, 2)
	want += ", a getSession 5"
	if got := recorded(); got != want {
		t.Errorf("after a minute: %s; want %s", got, want)
	}
	clock.pass(time.Minute)
	ask(a, "/api/v0/sessions/"+x.s1, 1)
	if got := recorded(); got != want+", a getSession 1" {
		t.Errorf("a minute later: %s; want the 1 left out since", got)
	}
}

// The refusals remembered are bounded, one that could not be written is tried at
// once and counted, and a clock set back holds none off.
func TestRefusalsRemembered(t *testing.T) {
	t.Parallel()
	var f refusalCounts
	now := time.Unix(1_800_000_000, 0)
	var wrote []int
	ok := func(left int) error { wrote = append(wrote, left); return nil }
	for i := range maxRefusals + 50 {
		f.note(now.Add(time.Duration(i)*time.Millisecond), ok, "k", strconv.Itoa(i))
	}
	if len(f.last) != maxRefusals || len(wrote) != maxRefusals+50 {
		t.Errorf("%d remembered of %d recorded, want %d", len(f.last), len(wrote), maxRefusals)
	}
	last := strconv.Itoa(maxRefusals + 49)
	now = now.Add(2 * time.Second)
	wrote = nil
	f.note(now, ok, "k", last)
	if len(wrote) != 0 {
		t.Error("the newest was forgotten, not the oldest")
	}
	f.note(now, func(int) error { return errors.New("no") }, "new")
	f.note(now, ok, "new")
	f.note(now.Add(-time.Hour), ok, "k", last)
	if len(wrote) != 2 || wrote[0] != 1 || wrote[1] != 1 {
		t.Errorf("wrote %v, want 1 for the one that failed and 1 after the clock went back", wrote)
	}
}
