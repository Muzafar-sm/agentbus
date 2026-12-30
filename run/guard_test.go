package run

import (
	"reflect"
	"testing"

	"github.com/staysup/agentbus/harness"
)

// The gateway reads a running turn's replaced tools, and none for a turn with
// no tool server, another turn, or one that ended.
func TestTurnReplacements(t *testing.T) {
	e := &Engine{}
	rs := []harness.Replacement{{Tool: "Bash", Field: "run_in_background", Value: "true", By: "run_command", Why: "w"}}
	e.replaced.set("s1", "t_1", rs)
	if got := e.Replaced("s1", "t_1"); !reflect.DeepEqual(got, rs) {
		t.Errorf("Replaced = %+v", got)
	}
	if got := e.Replaced("s1", "t_2"); got != nil {
		t.Errorf("another turn: %+v", got)
	}
	e.replaced.clear("s1", "t_1")
	if got := e.Replaced("s1", "t_1"); got != nil {
		t.Errorf("after clear: %+v", got)
	}
}
