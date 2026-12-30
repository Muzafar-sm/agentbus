package jobs

// turn.asked, turn.taken, on.registered, on.removed and on.skipped: control's record of
// what changed in the queue with no other event, so a client that follows the
// record need not poll GET /api/v0/turns and GET /api/v0/ons; and
// runner.asked, runner.declined, runner.gone and runner.back, so it need not
// poll GET /api/v0/runners for the machines. The queue marks
// each due in the transaction that makes it true (queue/due.go); RecordDue,
// the one place they are written, appends each under an id fixed by its job
// or on, then clears its mark: the record first, the mark second, as for an
// outcome with no finish (lost.go).
//
// It runs as soon as the queue says something changed (RunDue), and before a
// runner is handed a turn (Server.take) or told to start it (Server.start),
// so a turn's turn.asked and turn.taken are always before its turn.started.
// It also runs at each tick of control's sweep, before the turn ends are
// written, for whatever a stop or a failed write left.

import (
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/integrationrow"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

// duePage is how many due facts one read takes.
var duePage = 100

// Logf is a log of fixed words and ids. A nil one writes nothing.
type Logf func(format string, args ...any)

func (l Logf) line(format string, args ...any) {
	if l != nil {
		l(format, args...)
	}
}

// Settler gives the facts the queue owes the record (queue.Queue).
type Settler interface {
	SettleDue(page int, write func(queue.Due) error, aside func(queue.Due)) (int, error)
}

// RecordDue writes the event of each fact due, in order, and says how many.
// One call runs at a time (queue.SettleDue). A fault of the store stops it,
// and the next call goes on from there; a fact that can never be recorded is
// logged by its kind and id, and holds back no other.
func RecordDue(q Settler, rec Appender, logf Logf) (int, error) {
	return q.SettleDue(duePage, func(d queue.Due) error {
		e := dueEvent(d)
		if e.ID == "" {
			return nil // nothing to tell (machineEvent)
		}
		_, err := rec.AppendOnce(e)
		if err == nil && e.Kind == event.RunnerBack {
			logf.line("runner.back id=%s machine=%s", d.ID, d.Machine)
		}
		if errors.Is(err, store.ErrNeverStored) {
			return queue.ErrNeverRecorded
		}
		return err
	}, func(d queue.Due) {
		logf.line("record.never_stored kind=%s id=%s", d.What, d.ID)
	})
}

// RecordDueAndEnds is a tick's pass: what is due, then the turn ends
// (RecordTurnEnds). When the first cannot be written no end is, so a
// turn.ended is never in the record before its turn's turn.asked.
func RecordDueAndEnds(q *queue.Queue, rec Appender, logf Logf, after *queue.Job, atOrBefore time.Time, limit int) (int, *queue.Job, error) {
	if _, err := RecordDue(q, rec, logf); err != nil {
		return 0, after, err
	}
	return RecordTurnEnds(q, rec, after, atOrBefore, limit)
}

// RunDue is RecordDue at its start, for what a stop left, and each time the
// queue says a fact came due, until stop closes. The sweep's tick tries a
// failed write again.
func RunDue(stop <-chan struct{}, q *queue.Queue, rec Appender, logf Logf) {
	for {
		if _, err := RecordDue(q, rec, logf); err != nil {
			logf.line("record.due_failed")
		}
		select {
		case <-stop:
			return
		case <-q.Told():
		}
	}
}

// dueEvent is the event of fact d: ids, kinds and the reason, never a
// prompt. It carries no session, as turn.ended does not (recordTurnEnded says
// why): JobSession names it.
func dueEvent(d queue.Due) event.Event {
	switch d.What {
	case queue.DueRunnerAsked, queue.DueJoinEnded, queue.DueRunnerGone, queue.DueRunnerBack, queue.DueRunnerNamed:
		return machineEvent(d)
	case queue.DueAgentChanged:
		return agentChanged(d)
	case queue.DueIntegrationChanged:
		return integrationChanged(d)
	case queue.DueKeyMade:
		return keyEvent("evt_kc_", event.KeyCreated, d.APIKey, byOf(d.Actor), time.Unix(0, d.At))
	case queue.DueKeyUpdated:
		e := keyEvent("", event.KeyUpdated, d.APIKey, byOf(d.Actor), time.Unix(0, d.At))
		e.ID = d.ID // the change's own: a key changes more than once
		return e
	case queue.DueKeyRevoked:
		return keyEvent("evt_kr_", event.KeyRevoked, d.APIKey, byOf(d.Actor), time.Unix(0, d.At))
	case queue.DueSignInMade, queue.DueSignInEnded:
		return signInEvent(d)
	}
	if d.What == queue.DueTurnAsked || d.What == queue.DueTurnTaken {
		j := d.Job
		ws, mode := placeOf(j)
		e := event.Event{ID: "evt_tq_" + j.ID, Kind: event.TurnAsked, Time: time.Unix(0, d.At).UTC(), Turn: j.Turn, JobSession: j.Session,
			JobWorkspace: ws, AgentID: j.Spec.AgentID, Origin: jobOrigin(j), Message: j.Links.Message,
			KeyID: j.Links.KeyID, KeyName: j.Links.KeyName, SignIn: signInOf(j), AgentKeyID: j.Spec.AgentKey, Policy: mode}
		if d.What == queue.DueTurnTaken {
			e.ID, e.Kind, e.Runner = "evt_tk_"+j.ID, event.TurnTaken, d.By
		}
		return e
	}
	o := d.On
	e := event.Event{ID: "evt_on_" + o.ID, Kind: event.OnRegistered, Time: time.Unix(0, o.Created).UTC(), JobSession: o.Session, On: onOf(o)}
	if first := o.FirstDue(); !first.IsZero() {
		e.On.Due = &first
	}
	if m := o.Maker; m.Turn != "" {
		e.By = &event.By{Kind: event.ByAgent, Session: m.Session, Turn: m.Turn, Agent: ids.AgentID(d.Agent)}
	} else if m.Key != "" {
		e.By = &event.By{Kind: event.ByPerson, KeyID: m.Key, KeyName: d.Key, SignIn: m.SignIn}
	}
	if d.What == queue.DueOnRemoved {
		e.ID, e.Kind, e.Time, e.By = "evt_of_"+o.ID, event.OnRemoved, time.Unix(0, d.Off).UTC(), nil
		e.On.Reason, e.On.Due = d.Why, nil
	}
	if k := o.Skipped; d.What == queue.DueOnSkipped && k != nil {
		// Its id is fixed by the timer and the due time.
		e.ID, e.Kind, e.Time, e.By = "evt_os_"+o.ID+"_"+strconv.FormatInt(k.Due.UnixNano(), 10), event.OnSkipped, k.At.UTC(), nil
		e.On.Reason, e.On.Due, e.Error = k.Reason, &k.Due, k.Error
		if k.Error != "" {
			e.ErrorOf = &event.ErrorOf{Author: event.ErrorAgentBus, Kind: event.WhyRefused}
		}
		if k.Turn != "" { // of an on over an event: fixed by the turn
			e.ID, e.On.Due, e.On.Turn = "evt_os_"+o.ID+"_"+k.Turn, nil, k.Turn
		}
	}
	return e
}

// onOf is o as the record names it: never a timer's prompt.
func onOf(o queue.On) *event.On {
	on := &event.On{ID: o.ID, Event: o.Event, Watches: o.Filter.Session, Subject: o.Subject, Report: o.Report,
		Automation: o.Action.Name, WatchesAgent: o.Filter.Agent, WatchesAutomation: o.Filter.Automation}
	if t := o.Timer; t != nil {
		on.Every, on.Cron, on.Timezone, on.At = t.Every, t.Cron, t.Timezone, t.At
	}
	return on
}

// agentChanged is the settings.changed of a change of a saved agent. It has no
// settings version: the agents are not kept with the settings.
func agentChanged(d queue.Due) event.Event {
	return event.Event{ID: d.ID, Kind: event.SettingsChanged, Time: time.Unix(0, d.At).UTC(), Setting: settings.SettingAgents,
		Keys: d.Change.Keys, By: byOf(d.Change.By), Package: packageOf(d.Change.Package)}
}

// integrationChanged is the integration.added or integration.removed of an add
// or a removal. Its id is the change's own: a name is added more than once.
func integrationChanged(d queue.Due) event.Event {
	c := d.Integration
	e := event.Event{ID: d.ID, Kind: event.IntegrationAdded, Time: time.Unix(0, d.At).UTC(), Integration: c.Name, By: byOf(c.By), Package: packageOf(c.Package)}
	if c.Kind == integrationrow.Removed {
		e.Kind = event.IntegrationRemoved
	}
	return e
}

// packageOf reads the package something was made from, as it was kept with it;
// nil for none.
func packageOf(raw json.RawMessage) *event.PackageRef {
	var from event.PackageRef
	if len(raw) == 0 || json.Unmarshal(raw, &from) != nil || from.Package == "" {
		return nil
	}
	return &from
}

// byOf reads who made a change, as it was kept with it. One that names nobody
// is AgentBus's own, or the person's with no key.
func byOf(raw json.RawMessage) *event.By {
	var by event.By
	if len(raw) == 0 || json.Unmarshal(raw, &by) != nil || by.Kind == "" {
		return nil
	}
	return &by
}

// keyEvent is the event of a key's making or end. Its id is fixed by the key,
// which is made once and ends once. Made or changed, it holds the key's own
// lines and their version.
// signInEvent is the signin.created or signin.ended of d: its key, its id, its
// label, why it ended, and who did it. Never its secret or its hash.
func signInEvent(d queue.Due) event.Event {
	s := d.SignIn
	e := event.Event{ID: "evt_sc_" + s.ID, Kind: event.SignInCreated, Time: time.Unix(0, d.At).UTC(), KeyID: s.Key, KeyName: s.KeyName,
		SignIn: &event.SignInRef{ID: s.ID, Label: s.Label}, By: byOf(d.Actor)}
	if d.What == queue.DueSignInEnded {
		e.ID, e.Kind, e.SignIn.Reason = "evt_se_"+s.ID, event.SignInEnded, s.Why
	}
	return e
}

// signInOf is the sign-in j's turn was asked through, for its events.
func signInOf(j queue.Job) *event.SignInRef {
	if j.Links.SignIn == "" {
		return nil
	}
	return &event.SignInRef{ID: j.Links.SignIn}
}

func keyEvent(prefix string, kind event.Kind, k queue.Key, by *event.By, at time.Time) event.Event {
	e := event.Event{ID: prefix + k.ID, Kind: kind, Time: at.UTC(), KeyID: k.ID, KeyName: k.Name, AgentID: k.Agent, By: by}
	if kind != event.KeyRevoked && k.Policy != nil {
		if b, err := json.Marshal(k.Policy); err == nil {
			e.KeyPolicy = string(b)
		}
		e.KeyVersion = k.Version
	}
	return e
}

// machineEvent is the event of a machine's fact d, or one with no id when
// there is nothing to tell. A request to join is told by its id, its name and
// when it stops waiting, as the pending list shows it: never its code or its token's hash, which would let a reader approve it
// or be the machine, nor what it claims of its machine, which nobody has
// approved. A runner gone or back is told by its machine's id, as
// runner.enrolled is. The ids are fixed by the row, and for the runner's by
// when it went or came back, so each absence and each return is one event.
func machineEvent(d queue.Due) event.Event {
	l := d.Login
	switch d.What {
	case queue.DueRunnerAsked:
		exp := l.Expires.UTC()
		return event.Event{ID: "evt_ra_" + l.ID, Kind: event.RunnerAsked, Time: l.Created.UTC(), Join: &event.Join{ID: l.ID, Name: l.Name, Expires: &exp}}
	case queue.DueJoinEnded:
		if l.State == queue.LoginApproved {
			// Its runner enrolled. One whose request named no machine is a
			// machine from its first report, which tells this (runnerBeat).
			if d.Machine == "" {
				return event.Event{}
			}
			return event.Event{ID: "evt_re_" + l.ID, Kind: event.RunnerEnrolled, Time: time.Unix(0, d.At).UTC(), Runner: d.Machine}
		}
		return event.Event{ID: "evt_rd_" + l.ID, Kind: event.RunnerDeclined, Time: time.Unix(0, d.At).UTC(), Join: &event.Join{ID: l.ID, Name: l.Name, Reason: l.State}}
	case queue.DueRunnerNamed:
		return event.Event{ID: "evt_rn_" + d.ID, Kind: event.RunnerEnrolled, Time: time.Unix(0, d.At).UTC(), Runner: d.Machine}
	case queue.DueRunnerGone:
		return event.Event{ID: "evt_rg_" + d.ID + "_" + strconv.FormatInt(d.Off, 10), Kind: event.RunnerGone, Time: time.Unix(0, d.Off).UTC(), Runner: d.Machine}
	}
	return event.Event{ID: "evt_rb_" + d.ID + "_" + strconv.FormatInt(d.At, 10), Kind: event.RunnerBack, Time: time.Unix(0, d.At).UTC(), Runner: d.Machine}
}

// recordDue is RecordDue before a runner is handed a turn or told to start
// it, and says whether it may be: not while its turn.asked or turn.taken is
// not in the record. A take not answered gives its claim back at once
// (queue.GiveBack), and the job is taken again on the next take; a start not
// answered is sent again by the runner.
func (s *Server) recordDue() bool {
	if s.cfg.Record == nil {
		return true
	}
	logf := Logf(s.Logf)
	if _, err := RecordDue(s.cfg.Queue, s.cfg.Record, logf); err != nil {
		logf.line("record.due_failed")
		return false
	}
	return true
}
