package runner

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/staysup/agentbus/queue"
)

// The runner builds the box unless control's job says none, and says it for a
// turn in the folder as it is. A job with nothing said, as an older control
// writes one, or with a word no build knows, is in the box.
func TestTheBoxUnlessTheJobSaysNone(t *testing.T) {
	for _, c := range []struct {
		job   string
		boxed bool
	}{
		{`{"kind":"turn","spec":{"agent":"claude","folder_ref":"fld_1"}}`, true},
		{`{"kind":"turn","spec":{"agent":"claude","folder_ref":"fld_1","agent_mode":"direct"}}`, true},
		{`{"kind":"turn","spec":{"agent":"claude","folder_ref":"fld_1","agent_box":""}}`, true},
		{`{"kind":"turn","spec":{"agent":"claude","folder_ref":"fld_1","agent_box":"off"}}`, true},
		{`{"kind":"turn","spec":{"agent":"claude","folder_ref":"fld_1","agent_box":"none"}}`, false},
	} {
		var j queue.Job
		if err := json.Unmarshal([]byte(c.job), &j); err != nil {
			t.Fatal(err)
		}
		at := &attempt{job: j, ws: &queue.Workspace{Kind: queue.WorkspaceFolder}}
		if got := (&Runner{}).boxed(at); got != c.boxed {
			t.Errorf("%s: boxed %v, want %v", c.job, got, c.boxed)
		}
	}
}

// A job of a boxed scratch, as control reads it (queue.Spec.ScratchBoxed), is
// in the box whatever it asks, a command that asks for none too, and its
// request hands the engine this runner's folder of scratches, so git
// works there as in any folder. Any other scratch's job hands none.
func TestABoxedScratchJobLiftsTheWall(t *testing.T) {
	r := &Runner{cfg: Config{Scratch: "/work/scratch"}}
	for _, c := range []struct {
		job         string
		boxed, lift bool
	}{
		{`{"kind":"turn","spec":{"agent":"claude","scratch":"s1","workspace":"s1","scratch_boxed":true}}`, true, true},
		{`{"kind":"turn","spec":{"agent":"shell","scratch":"s1","workspace":"s1","agent_box":"none","scratch_boxed":true}}`, true, true},
		{`{"kind":"turn","spec":{"agent":"claude","scratch":"s1","workspace":"s1"}}`, true, false},
		{`{"kind":"turn","spec":{"agent":"shell","scratch":"s1","workspace":"s1","agent_box":"none"}}`, false, false},
	} {
		var j queue.Job
		if err := json.Unmarshal([]byte(c.job), &j); err != nil {
			t.Fatal(err)
		}
		at := &attempt{job: j, ws: &queue.Workspace{Kind: queue.WorkspaceScratch}}
		if got := r.boxed(at); got != c.boxed {
			t.Errorf("%s: boxed %v, want %v", c.job, got, c.boxed)
		}
		req := r.request(context.Background(), at)
		if (req.BoxedScratch == r.cfg.Scratch) != c.lift || (req.BoxedScratch != "") != c.lift || req.Boxed != c.boxed {
			t.Errorf("%s: request lifts %q boxed %v, want lift %v boxed %v", c.job, req.BoxedScratch, req.Boxed, c.lift, c.boxed)
		}
	}
}
