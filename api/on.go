package api

// POST /api/v0/ons, GET /api/v0/ons and DELETE /api/v0/ons/{id}: register,
// list and remove an on, the standing instruction "when this event happens, do
// this" (queue/watchon.go). The public on watches an event kind on the record
// with a filter: for now turn.completed, filtered by session, so every turn of
// that session that ends from now on has its reply delivered to a session as
// that session's next turn. ask_agent composes it itself
// (packagetool.go). The on over one turn, and POST /api/v0/turns' delivery, were
// removed in 0.6.8 (ARCHITECTURE, "no shortcuts in the API"): both answer 410.
// The other public on is a timer: every, cron or at, and the turn it starts
// (timer.go).
//
// The caller's key decides what it may do, for an API key and a turn alike: on
// the session watched and the one delivered to. A turn token's own session is the
// target when it names none, and a target must be one where its edits may land
// (worksInSession), since each reply starts a turn there. Registering an on is
// free; each turn it delivers counts as work its maker asked for (queue/asked.go).
// An API key names the session to deliver to.

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
)

// OnRequest is the body of POST /api/v0/ons.
type OnRequest struct {
	Event   string    `json:"event,omitempty" doc:"The event to react to. turn.completed: a turn ended, however it ended. Send exactly one of event, every, cron and at."`
	Filter  *OnFilter `json:"filter,omitempty" doc:"With event, required: which events it reacts to, by filter.session."`
	Report  string    `json:"report,omitempty" doc:"When it delivers. done (the default): once the watched session's work is done, the reply of its latest turn, held until that session has nothing of its own in flight (a turn queued or running, a result delivered into it and not yet read, an ask, review or command it started that has not come back); a turn that fails or is stopped with nothing in flight is delivered too. every: each turn's reply as the turn ends."`
	Session string    `json:"session,omitempty" doc:"The session each reply is delivered to as its next turn. An API key must set it. A turn token's own is used when it leaves this out; one that works in no folder may name only a session of its own scratch or of a workspace its session made. It may not be the watched session, nor one whose replies already reach the watched session through other ons (409): that would deliver in a circle."`
	// Every, Cron, Timezone, At, Key and Turn make a timer (timer.go).
	Every    string  `json:"every,omitempty" doc:"A timer that is due each time this passes, counted from when it was made: a whole number and m, h or d, such as 30m, 2h or 1d, from 1m to 366d."`
	Cron     string  `json:"cron,omitempty" doc:"A timer that is due at the times of five cron fields, read in timezone: minute, hour, day of the month, month, day of the week (0 and 7 are Sunday), in numbers. Each is *, a number, a range (1-5), a step (*/15, 8-18/2) or a list with commas. With both days named, a day that matches either counts."`
	Timezone string  `json:"timezone,omitempty" doc:"Required with cron: the IANA timezone it is read in, such as Europe/Belgrade, or UTC."`
	At       string  `json:"at,omitempty" doc:"A one-time timer that is due once at this RFC 3339 time with its offset, such as 2027-01-04T10:19:00Z (through 2200), and then is over. Takes no timezone. A time that has passed is refused."`
	Key      string  `json:"key,omitempty" doc:"Required for a timer: the key that asks for each turn, by its id or its name. It must be the caller's own key (a turn's is its agent's) or one that key made."`
	Turn     *OnTurn `json:"turn,omitempty" doc:"Required for a timer: the turn it starts each time."`
	// IdempotencyKey is the same mechanism POST /api/v0/turns takes: a key
	// already used returns the on it made, so a retry does not add a second.
	IdempotencyKey string `json:"idempotency_key,omitempty" doc:"An optional idempotency key, as POST /api/v0/turns takes: the same key with the same fields returns the same on; with other fields it is 409."`
}

// OnFilter narrows an on's event.
type OnFilter struct {
	Session string `json:"session" doc:"The session whose turns it watches. A turn token may name any its key lets it, its own too."`
}

// OnWatches is which turns an on watches.
type OnWatches struct {
	Session    string `json:"session,omitempty" names:"session" doc:"Those of this session."`
	Agent      string `json:"agent,omitempty" names:"agent" doc:"Those of this agent, by name."`
	Automation string `json:"automation,omitempty" names:"automation" doc:"Those a step of this automation started."`
}

// OnView is a registered on, as the API shows it. The queue's job id stays out.
type OnView struct {
	ID         string     `json:"id" doc:"The on's id (on_...), to remove it with DELETE /api/v0/ons/{id}."`
	Event      string     `json:"event" doc:"The event it reacts to: turn.completed, timer for a timer, or command.ended for a command an agent handed to AgentBus through POST /api/v0/commands before that route was removed."`
	Filter     *OnWatches `json:"filter,omitempty" doc:"For an on over a session: the session whose turns it watches. For one that starts an automation by an event: which turns. It stays until it is removed."`
	Automation string     `json:"automation,omitempty" names:"automation" doc:"The automation it starts a run of, for one made with an automation that a schedule or an event starts."`
	Turn       string     `json:"turn,omitempty" doc:"For an on over one turn or command, which control registers itself (a command's delivery, or an on made before 0.6.8): the turn it watches, or for command.ended the command (c_...). It goes once it fires."`
	// Session is where the on delivers, for both shapes.
	Session string `json:"session" names:"session" doc:"The session its action delivers to. For a timer: the session its turns run in, empty when each opens a new one."`
	Report  string `json:"report,omitempty" doc:"For an on over a session, when it delivers: done (once the watched session's work is done, its latest turn's reply) or every (each turn's reply)."`
	// A timer's.
	Every    string     `json:"every,omitempty" doc:"For a timer: its interval."`
	Cron     string     `json:"cron,omitempty" doc:"For a timer: its cron fields."`
	Timezone string     `json:"timezone,omitempty" doc:"For a timer with cron: its timezone."`
	At       string     `json:"at,omitempty" doc:"For a one-time timer: the time it is due, with its offset."`
	Key      string     `json:"key,omitempty" names:"key,leave" doc:"For a timer, and for one that starts an automation: the id of the key that asks for each turn or run. Absent when it is not yours and your key may not read it (getKey)."`
	Starts   *OnTurn    `json:"starts,omitempty" doc:"For a timer: the turn it starts, as turn was sent."`
	Due      *time.Time `json:"due,omitempty" doc:"For a timer: when it is next due, in UTC."`
	Skipped  *OnSkip    `json:"skipped,omitempty" doc:"For a timer, and for one that starts an automation: the last start it skipped, and why. Absent once it has started one since."`
	// By is who registered it, as the queue's Maker names it.
	By *OnMaker `json:"by,omitempty" names:",leave" doc:"The turn whose token registered the on, and that turn's session. Absent for an on an API key registered, and when your key may not read the ons of that session."`
}

// OnMaker is the turn that registered an on.
type OnMaker struct {
	Session string `json:"session" names:"session" doc:"The registering turn's session."`
	Turn    string `json:"turn" names:"session:Session" doc:"The registering turn."`
}

// OnList is the reply of GET /api/v0/ons.
type OnList struct {
	Ons []OnView `json:"ons" doc:"The ons waiting to react, oldest first. Empty when none."`
}

// onView is on as the API shows it.
func onView(on queue.On) OnView {
	v := OnView{ID: on.ID, Event: on.Event, Turn: on.Subject, Session: on.Session, Report: on.Report, Automation: on.Action.Name, Key: on.AsksWith()}
	if f := on.Filter; f != (queue.OnFilter{}) {
		v.Filter = &OnWatches{Session: f.Session, Agent: f.Agent, Automation: f.Automation}
	}
	if s := on.Skipped; s != nil {
		v.Skipped = &OnSkip{Turn: s.Turn, Reason: s.Reason, Error: s.Error, Times: s.Times,
			Kept: kept{of: &event.ErrorOf{Author: event.ErrorAgentBus, Kind: event.WhyRefused}, key: on.AsksWith(), automation: on.Action.Name}}
		if !s.Due.IsZero() {
			v.Skipped.Due = &s.Due
		}
	}
	if t := on.Timer; t != nil {
		due := time.Unix(0, on.Due).UTC()
		v.Every, v.Cron, v.Timezone, v.At, v.Due = t.Every, t.Cron, t.Timezone, t.At, &due
		var turn OnTurn
		if json.Unmarshal(t.Turn, &turn) == nil {
			v.Starts = &turn
		}
	}
	if on.Maker.Turn != "" {
		v.By = &OnMaker{Session: on.Maker.Session, Turn: on.Maker.Turn}
	}
	return v
}

const (
	// onTurnGone and deliveryGone answer the forms removed in 0.6.8.
	onTurnGone    = "an on over one turn was removed in 0.6.8: register an on over the turn's session instead, {\"event\":\"turn.completed\",\"filter\":{\"session\":\"<session>\"},\"report\":\"every\"}, which delivers the reply of each of its turns that ends from now on (leave report out to hear once, when the session's work is done)"
	deliveryGone  = "delivery was removed in 0.6.8: first register an on over the session (POST /api/v0/ons {\"event\":\"turn.completed\",\"filter\":{\"session\":\"<session>\"}}), then start the turn without delivery"
	onOtherReport = "an on over this session already delivers to that session with another report (GET /api/v0/ons); remove it first"
	onKeyUsed     = "idempotency_key was already used to register an on with other fields; send a new key"
	onCircle      = "this on would deliver in a circle: replies to the session it delivers to already reach the session it watches, through other ons (GET /api/v0/ons); remove one of them first"
)

// sentField says the JSON object data has a top-level field name.
func sentField(data []byte, name string) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(data, &m) != nil {
		return false
	}
	_, ok := m[name]
	return ok
}

// POST /api/v0/ons
func (a *API) registerOn(w http.ResponseWriter, r *http.Request) {
	if a.cfg.Queue == nil || a.cfg.Store == nil {
		writeError(w, http.StatusNotFound, noTurns)
		return
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "the body must be a JSON object with an event and a filter")
		return
	}
	if isTimer(data) {
		a.registerTimer(w, r, data)
		return
	}
	if sentField(data, "turn") {
		writeError(w, http.StatusGone, onTurnGone)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(data))
	var body OnRequest
	if !decodeObject(r, &body) {
		writeError(w, http.StatusBadRequest, "the body must be a JSON object with an event and a filter")
		return
	}
	if body.Event != queue.OnTurnCompleted {
		writeError(w, http.StatusBadRequest, "event is required: turn.completed is the event an on may watch. A timer sends every, cron or at in its place")
		return
	}
	if body.Filter == nil || !sessionID.MatchString(body.Filter.Session) {
		writeError(w, http.StatusBadRequest, "filter.session is required: the session whose turns it watches")
		return
	}
	if body.Report != "" && body.Report != queue.OnReportDone && body.Report != queue.OnReportEvery {
		writeError(w, http.StatusBadRequest, "report must be done or every")
		return
	}
	if body.Session != "" && !sessionID.MatchString(body.Session) {
		writeError(w, http.StatusBadRequest, "session must match "+sessionID.String())
		return
	}
	// The same key validator as POST /turns (his call, 2026-11-19): a key with a
	// '/' is refused here too, so no caller can land on an internal delivery/
	// result/ or apply/ key and collide with work the core registers itself.
	if msg := checkIdempotencyKey(body.IdempotencyKey); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	c := callerOf(r)
	to, ok := c.limits.watch(a, w, &body)
	if !ok {
		return
	}
	// The on reads the session it watches and writes into the one it
	// delivers to: the caller's policy decides registerOn on both.
	if !c.decideIn(a, w, "registerOn", body.Filter.Session) || !c.decideIn(a, w, "registerOn", to) {
		return
	}
	// Both sessions must exist, whoever asks: a session the record does not
	// hold would make an on that can never fire, or never deliver.
	for _, s := range []string{body.Filter.Session, to} {
		switch _, found, err := a.workspaceOf(s); {
		case err != nil:
			a.internal(w)
			return
		case !found:
			writeError(w, http.StatusNotFound, "no such session: "+s)
			return
		}
	}
	on, err := a.cfg.Queue.RegisterWatchOn(queue.DefaultTeam, body.Event, queue.OnFilter{Session: body.Filter.Session}, to, body.Report, body.IdempotencyKey, c.maker(), a.cfg.Store.Last())
	switch {
	case a.writeKeyEnded(w, r, err):
		return
	case errors.Is(err, queue.ErrCycle):
		writeError(w, http.StatusConflict, onCircle)
		return
	case errors.Is(err, queue.ErrOtherReport):
		writeError(w, http.StatusConflict, onOtherReport)
		return
	case errors.Is(err, queue.ErrKeyConflict):
		writeError(w, http.StatusConflict, onKeyUsed)
		return
	case err != nil:
		a.internal(w)
		return
	}
	v := onView(on)
	a.writeShown(w, c, http.StatusCreated, &v, "registerOn")
}

// reportToAsker is the same on for a turn token's turn into a session its
// own session did not open: whoever asks hears, whoever made the session
// (his rule, with gap b26f4f7 of 2026-12-12: turns asked into sessions made
// by another hand ended unheard). A turn may ask into any session that belongs to its
// agent's key (sendRefusal), one that hears this one's results among them: that ask is
// a circle, and makes no on (reportBack). It hears with report
// done, the default of POST /api/v0/sessions. The opener's on was made at the
// open, with the report it chose (none too), so its own later turns there add
// nothing; nor does a turn into its own session. Its key names the session
// and the asker, so one asker's many turns make one on, and once the asker
// removes that on it is not made again. A live on the asker made itself,
// reporting every, is kept as it is and binds no key, so after the asker
// removes it, its next ask makes this one.
func (a *API) reportToAsker(session string, c *caller) error {
	if c.step != nil {
		return nil // a step's result is its run's, not the session's whose turn started the run
	}
	asker := c.origin()
	if asker == nil || asker.Session == session {
		return nil
	}
	by, _, err := a.cfg.Store.SessionOpening(session)
	if err != nil || by.Kind != event.OriginOn && cmp.Or(by.Session, by.MadeIn) == asker.Session {
		return err
	}
	err = a.reportBack(session, queue.OnReportDone, "asked/"+session+"/"+asker.Session, c, asker)
	if errors.Is(err, queue.ErrOtherReport) {
		return nil
	}
	return err
}

// reportBack registers the on over session that delivers its turns' ends to
// asker's session, made by asker's turn, under key.
func (a *API) reportBack(session, report, key string, c *caller, asker *event.Origin) error {
	if a.cfg.Queue == nil {
		return nil
	}
	o := a.reportBackOn(session, report, key, c, asker)
	_, err := a.cfg.Queue.RegisterWatchOn(queue.DefaultTeam, o.Event, o.Filter, o.To, o.Report, o.Key, o.Maker, o.From)
	if errors.Is(err, queue.ErrKeyConflict) {
		// The session's on is already there with another report: one made
		// before 0.6.11, which reports every turn. A retry keeps it.
		return nil
	}
	if errors.Is(err, queue.ErrCycle) {
		// Ons already make the asker's results reach this session (for a
		// session just opened, only on a retry): an on back would deliver in
		// a circle, and the record keeps none.
		return nil
	}
	return err
}

// reportBackOn is an on of reportBack, as the queue writes it: by RegisterWatchOn, or,
// for a session's opener, in the write of the session (openSession, queue.Opening).
//
// The opener's is the on over a session a turn opened that delivers
// each of its turns' ends to the opening turn's session: the one rule for who
// hears a session's turns end (his call, 2026-11-30). It is a process's
// parent, set at fork: whatever later starts a turn there (an ask, a follow-up
// POST /api/v0/turns, a result AgentBus delivers into it), the opener hears
// each end, once, and nothing else registers it. A session an API key
// opens reports nowhere new: the person watches it. The on is the opening
// turn's, as POST /api/v0/ons would make it: its maker is that turn, its
// delivered turns are work that turn asked for, and that turn may remove it.
// Its key is the session's, so a retried POST /api/v0/sessions makes no second
// on, and does not make again one the opener removed.
//
// report is the opener's choice of when it hears (SessionRequest.Report):
// done, the default, once the session's work is done; every, each turn; none,
// never, so no on is made and the opener reads the record or registers its own.
//
// Prior art (_references/): Temporal records a child's parent when the child
// starts, and its close reports to that parent (service/history,
// transfer_queue_active_task_executor.go, RecordChildExecutionCompleted).
// Linux sets a process's parent at fork, and its exit sends SIGCHLD there for
// wait (kernel/exit.c, do_notify_parent). Kubernetes' Job controller hears its
// pods end through their ownerReferences, set when it makes them.
func (a *API) reportBackOn(session, report, key string, c *caller, asker *event.Origin) queue.WatchOnRequest {
	return queue.WatchOnRequest{Event: queue.OnTurnCompleted, Filter: queue.OnFilter{Session: session}, To: asker.Session, Report: report,
		Key: key, Maker: queue.MakerOf(c.cause(), asker.Session, asker.Turn, ""), From: a.cfg.Store.Last()}
}

// onSeen is on as r's caller is shown it, seen false when it is told of none: one
// that refers to what the caller may not read (OnView's tags).
func (r *eventReader) onSeen(on queue.On) (v OnView, seen bool) {
	v = onView(on)
	return v, r.c.keepsIn("listOns", on.Session) && r.shows(&v, "listOns")
}

// GET /api/v0/ons: the ons still waiting to react, oldest first, those
// that refer to nothing the caller's key may not read. Control's own ons over the record (the
// put-away) are not listed: no caller registers or removes them.
func (a *API) listOns(w http.ResponseWriter, r *http.Request) {
	if !noBody(w, r) {
		return
	}
	session, sent, ok := sessionQuery(w, r)
	if !ok {
		return
	}
	out := OnList{Ons: []OnView{}}
	if a.cfg.Queue == nil {
		a.writeShown(w, callerOf(r), http.StatusOK, &out, "listOns")
		return
	}
	ons, err := a.cfg.Queue.ListOns(queue.DefaultTeam)
	if err != nil {
		a.internal(w)
		return
	}
	see := a.seenBy(callerOf(r))
	for _, on := range ons {
		if !queue.Listed(on.Event) || sent && on.Session != session {
			continue
		}
		// Each on is asked of the caller's policy, by all it refers to
		// (OnView's tags): each must be readable.
		// An on over one turn (Turn, no Filter) is asked by the session it
		// delivers to only, and that is enough: nothing makes one now
		// (queue.RegisterOn and a create's Delivery have no caller but tests;
		// one left in a database was recorded with the turn its asker
		// started), and neither its view nor its removal holds the watched
		// turn's result: the view names the turn's id, and the reply lands
		// only in the session it delivers to, asked here.
		if v, seen := see.onSeen(on); seen {
			out.Ons = append(out.Ons, v)
		}
	}
	a.writeShown(w, callerOf(r), http.StatusOK, &out, "listOns")
}

// DELETE /api/v0/ons/{id}
func (a *API) removeOn(w http.ResponseWriter, r *http.Request, id string) {
	if a.cfg.Queue == nil {
		writeError(w, http.StatusNotFound, noOn)
		return
	}
	c := callerOf(r)
	// Removing an on changes what is delivered to its session: the caller's
	// policy decides removeOn on the session it delivers to and the one it
	// watches. One it cannot find is the queue's 404 below.
	if on, err := a.cfg.Queue.GetOn(queue.DefaultTeam, id); err == nil {
		if !queue.Listed(on.Event) {
			// Control's own, over the record: no caller's to remove (listOns).
			writeError(w, http.StatusNotFound, noOn)
			return
		}
		// One that starts an automation is not there for who may not read what it
		// refers to. Any other is refused by its session, as it always was.
		if _, seen := a.seenBy(c).onSeen(on); !seen && on.Action.Automation != "" {
			writeError(w, http.StatusNotFound, noOn)
			return
		}
		if !c.decideIn(a, w, "removeOn", on.Session) ||
			on.Filter.Session != "" && !c.decideIn(a, w, "removeOn", on.Filter.Session) {
			return
		}
	} else if !errors.Is(err, queue.ErrNotFound) {
		a.internal(w)
		return
	}
	switch err := a.cfg.Queue.RemoveOnBy(queue.DefaultTeam, id, c.actor()); {
	case a.writeKeyEnded(w, r, err):
	case a.notAbove(w, r, policy.Ask{Action: "removeOn"}, err):
	case errors.Is(err, queue.ErrNotFound):
		writeError(w, http.StatusNotFound, noOn)
	case err != nil:
		a.internal(w)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

const noOn = "no such on"
