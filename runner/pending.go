package runner

// A turn's end kept on disk until control has it (Config.Finishes). A runner
// that leaves while control is away (agentbus up stopped, its built-in runner
// with no agent left to run) leaves the ends it could not send here, and the
// next runner of this machine sends them when it starts: control renews every
// lease when it starts (queue.RenewLeases), so the attempt is still current.
// An end is dropped only on control's answer: taken, or refused as no longer
// current (lease.go).

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/redact"
)

// kept is one attempt's end as kept on disk: what finish needs to send it.
// Attempt is the attempt as control started it, so what control decided at
// the start (Attempt.OwnLogin: who recorded the turn's calls) goes with it.
type kept struct {
	Job     queue.Job            `json:"job"`
	Attempt queue.Attempt        `json:"attempt"`
	Finish  queue.Finish         `json:"finish"`
	Events  []queue.AttemptEvent `json:"events,omitempty"`
	Next    int64                `json:"next"`
	// Space is the copy's id, of an end a runner before 0.7.7 kept of a turn in
	// one (keptOfCopy).
	Space     string           `json:"space,omitempty"`
	Workspace *queue.Workspace `json:"workspace,omitempty"`
	Session   string           `json:"session,omitempty"`
}

func (r *Runner) keptPath(attemptID string) string {
	return filepath.Join(r.cfg.Finishes, attemptID+".json")
}

// keep writes the attempt's end f to disk, whole or not at all.
func (r *Runner) keep(at *attempt, f queue.Finish) {
	if r.cfg.Finishes == "" {
		return
	}
	at.mu.Lock()
	k := kept{Job: at.job, Attempt: at.a, Finish: f, Events: append([]queue.AttemptEvent(nil), at.pending...), Next: at.next,
		Workspace: at.ws, Session: at.session}
	at.mu.Unlock()
	b, err := json.Marshal(k)
	if err == nil {
		// Hide every credential the runner handled and AgentBus's own key
		// shapes before persisting to disk, matching callErr on the wire.
		if hid, changed := redact.Known.HideJSON(b, wireJSON); changed {
			b = hid
		}
		err = os.MkdirAll(r.cfg.Finishes, 0o700)
	}
	if err == nil {
		tmp := r.keptPath(at.a.ID) + ".tmp"
		if err = os.WriteFile(tmp, b, 0o600); err == nil {
			err = os.Rename(tmp, r.keptPath(at.a.ID))
		}
	}
	if err != nil {
		r.cfg.Logf("job %s: the turn's end could not be kept on disk", at.job.ID)
	}
}

// unkeep removes the attempt's kept end: control has it, or the attempt is
// gone.
func (r *Runner) unkeep(at *attempt) {
	if r.cfg.Finishes != "" {
		_ = os.Remove(r.keptPath(at.a.ID))
	}
}

// sendKept sends, each on its own, the ends a runner before this one kept,
// until ctx ends.
func (r *Runner) sendKept(ctx context.Context, wg *sync.WaitGroup) {
	if r.cfg.Finishes == "" {
		return
	}
	entries, _ := os.ReadDir(r.cfg.Finishes)
	for _, e := range entries {
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		b, err := os.ReadFile(r.keptPath(id))
		var k kept
		if err != nil || json.Unmarshal(b, &k) != nil || k.Attempt.ID != id {
			r.cfg.Logf("finishes.unreadable file=%s", e.Name())
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.busy.Add(1)
			defer r.busy.Add(-1)
			r.sendOne(ctx, k)
		}()
	}
}

// copyNotRead is why a turn that ran in a copy as the runner was updated ends
// failed. Fixed wording.
const copyNotRead = "Copy is retired, so AgentBus did not read what this turn changed in its copy, and changed nothing there. Your folder is unchanged."

// keptOfCopy makes a turn's kept end f say its changes were not kept, when it ran
// in the copy space, before the runner was one that touches none: what it changed
// is in the copy and stays there.
func keptOfCopy(f *queue.Finish, kind, space string) {
	if space != "" && kind == queue.KindTurn {
		failNotKept(f, copyNotRead)
	}
}

// sendOne sends one kept end, as the runner that kept it would have.
func (r *Runner) sendOne(ctx context.Context, k kept) {
	at := &attempt{r: r, job: k.Job, a: k.Attempt, next: k.Next, pending: k.Events, ws: k.Workspace, session: k.Session,
		cancel: make(chan struct{}), stale: make(chan struct{})}
	keptOfCopy(&k.Finish, k.Job.Kind, k.Space)
	r.cfg.Logf("job %s attempt %d: sending the end a runner before kept", k.Job.ID, k.Attempt.Number)
	done := make(chan struct{})
	defer close(done)
	go at.heartbeats(ctx, done)
	at.finish(ctx, k.Finish)
}
