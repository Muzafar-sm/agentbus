package main

import (
	"slices"
	"testing"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/wall"
)

// up says the runner's wall problem once, when it is first reported or
// changes, says when it is gone, and says the closed-sockets shape once.
func TestWallSay(t *testing.T) {
	t.Parallel()
	none := &queue.WallReport{Engine: wall.Engine, Problem: wall.NotInstalled}
	other := &queue.WallReport{Engine: wall.Engine, Problem: "srt did not run"}
	holds := &queue.WallReport{Engine: wall.Engine, Levels: wall.Levels}
	closed := &queue.WallReport{Engine: wall.Engine, Levels: wall.Levels, NoSockets: true}
	cant := func(p string) string {
		return "Turns in the box cannot start on mac: " + p + ". Turns with no box still run"
	}
	now := "Turns in the box can start on mac now"
	sockets := "mac: " + wall.SocketsClosed
	for _, c := range []struct {
		name      string
		said, now *queue.WallReport
		want      []string
	}{
		{"first report, no srt", nil, none, []string{cant(wall.NotInstalled)}},
		{"the same problem again", none, none, nil},
		{"another problem", none, other, []string{cant("srt did not run")}},
		{"first report, the wall holds", nil, holds, nil},
		{"the wall holds again", holds, holds, nil},
		{"srt installed while up runs", none, holds, []string{now}},
		{"the wall stops holding", holds, none, []string{cant(wall.NotInstalled)}},
		{"first report, sockets closed", nil, closed, []string{sockets}},
		{"sockets closed again", closed, closed, nil},
		{"fixed, sockets closed", none, closed, []string{now, sockets}},
	} {
		if got := wallSay("mac", c.said, c.now); !slices.Equal(got, c.want) {
			t.Errorf("%s: says %q, want %q", c.name, got, c.want)
		}
	}
}
