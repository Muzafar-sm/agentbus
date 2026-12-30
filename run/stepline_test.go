package run

import (
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
)

// A step's turn is told the automation, the run and the step, and whose words a
// result in its prompt is. One a turn's run started is also told where it was
// asked from. No other turn is told so.
func TestAStepsTurnIsTold(t *testing.T) {
	t.Parallel()
	o := event.StepOrigin("gap_scan", "ar_1", "file", "s1", "t_1")
	got := stepLine(o)
	for _, want := range []string{"step file", "automation gap_scan", "run ar_1", "not the person speaking"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %q", want, got)
		}
	}
	if askedBy(o) != o || askedBy(event.StepOrigin("gap_scan", "ar_1", "file", "", "")) != nil {
		t.Error("who asked is the turn that started the run, and none for a key's")
	}
	if stepLine(nil) != "" || stepLine(&event.Origin{Kind: event.OriginAsked, Session: "s", Turn: "t"}) != "" {
		t.Error("another turn is told it is a step")
	}
}
