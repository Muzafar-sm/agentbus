package main

import (
	"time"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/wall"
)

// startWallSay has up say, where the person started it, what each online
// runner's wall probe found: that turns in the box cannot start on that
// machine and why, as soon as the runner reports it, and again when that
// changes. up probes nothing itself: it reads the report each runner sent to
// control (queue.Capabilities.Wall), the one GET /api/v0/runners lists and a
// refused turn quotes, each time the queue wakes. Before this, a source build
// with no srt learned it only from its first failed turn (#451): the built-in
// runner's own lines go to logs/runner.out, not to up's terminal. Control
// does not know which runner is up's own, so each line names its runner.
func (s *service) startWallSay(logf func(string, ...any)) {
	if s.queue == nil || logf == nil {
		return
	}
	stop := make(chan struct{})
	s.stopWallSay = func() { close(stop) }
	ch, cancel := s.queue.Notify()
	go func() {
		defer cancel()
		said := map[string]*queue.WallReport{}
		for {
			rs, err := s.queue.Runners(queue.DefaultTeam)
			if err == nil {
				for _, r := range rs {
					if r.Caps == nil || r.Caps.Wall == nil || time.Since(r.Seen) > queue.RunnerFresh {
						continue
					}
					for _, l := range wallSay(r.Name, said[r.ID], r.Caps.Wall) {
						logf("%s", l)
					}
					said[r.ID] = r.Caps.Wall
				}
			}
			select {
			case <-stop:
				return
			case <-ch:
			}
		}
	}()
}

// wallSay is what up says when the wall report of the runner named name
// moves from said (nil before the first) to w: the runner's own problem,
// word for word, when it is new; that they can start, when a
// problem it said is gone; and once, that its walls close Unix sockets.
// Nothing when nothing a person acts on changed.
func wallSay(name string, said, w *queue.WallReport) []string {
	var out []string
	switch {
	case w.Problem != "":
		if said == nil || said.Problem != w.Problem {
			out = append(out, "Turns in the box cannot start on "+name+": "+w.Problem+". Turns with no box still run")
		}
		return out
	case said != nil && said.Problem != "":
		out = append(out, "Turns in the box can start on "+name+" now")
	}
	if w.NoSockets && (said == nil || !said.NoSockets) {
		out = append(out, name+": "+wall.SocketsClosed)
	}
	return out
}
