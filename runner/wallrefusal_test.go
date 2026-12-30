package runner

import (
	"strings"
	"testing"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/wall"
)

// A runner refuses a walled turn plainly when it cannot put the wall around it:
// its srt is missing, its build knows another, or it has not probed yet. It runs
// one when its probe lists the wall.
func TestWallRefusal(t *testing.T) {
	for _, c := range []struct {
		name   string
		walled *wall.Result
		want   string
	}{
		{"no probe yet", nil, "this turn must run in a copy wall, and this runner has not probed for one yet"},
		{"no srt", &wall.Result{Problem: wall.NotInstalled}, "this turn must run in a copy wall, and this runner cannot build one: " + wall.NotInstalled},
		{"a build without it", &wall.Result{Version: wall.Version, Levels: []string{"vm"}},
			"this turn must run in a copy wall, and this runner's build cannot put one around a turn: upgrade agentbus on this machine"},
		{"this build", &wall.Result{Version: wall.Version, Levels: wall.Levels}, ""},
	} {
		r := &Runner{walled: c.walled}
		got, _ := r.wallReading(queue.WallCopy)
		if (c.want == "") != (got == "") || !strings.HasPrefix(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if !wall.Builds(queue.WallCopy) || wall.Copy != queue.WallCopy {
		t.Errorf("the wall package builds %q; the queue names %s", wall.Levels, queue.WallCopy)
	}
}

// A turn is boxed by its job, never by the stamp control keeps for older
// runners. One in a copy is refused before this is asked
// (TestNothingRunsForACopy).
func TestBoxed(t *testing.T) {
	for _, c := range []struct {
		name string
		spec queue.Spec
		want bool
	}{
		{"copy", queue.Spec{Isolate: true}, true},
		{"in the folder", queue.Spec{}, true},
		{"in the folder, no box", queue.Spec{AgentBox: "none"}, false},
		{"no box, stamped", queue.Spec{AgentBox: "none", Wall: queue.WallCopy}, false},
	} {
		at := &attempt{job: queue.Job{Kind: queue.KindTurn, Spec: c.spec}}
		if got := (&Runner{}).boxed(at); got != c.want {
			t.Errorf("%s: boxed %v, want %v", c.name, got, c.want)
		}
	}
}
