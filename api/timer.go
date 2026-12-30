package api

// A timer: POST /api/v0/ons with every, cron or at, and the turn control starts
// for it when it is due (queue/timer.go says when, StartTimer here says how).
//
// A due turn goes the way of POST /api/v0/turns sent with the timer's key: the
// same checks, read then, and the same job write. So the timer's key decides
// what it may start each time, and not only when it was made.
//
// A timer a turn made reaches no further than that turn's own asks do: its
// session is one the turn may send to, and it works on a folder only when
// the turn did (checkTimerTurn). Without that a turn in scratch could have work
// done outside it by asking for it a minute later.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
)

// OnTurn is the turn a timer starts: the fields of POST /api/v0/turns a saved
// request needs.
type OnTurn struct {
	Agent          ids.AgentID `json:"agent,omitempty" doc:"The saved agent, by its id or its name, as POST /api/v0/turns takes it. Required without session. Never shell."`
	Prompt         string      `json:"prompt" doc:"The prompt of every turn the timer starts: from 1 byte to 256 KiB, no NUL byte."`
	Model          string      `json:"model,omitempty" doc:"The model, as POST /api/v0/turns takes it. Absent: the agent's."`
	TimeoutMinutes int         `json:"timeout_minutes,omitempty" doc:"The most minutes each turn may run, from 1 to 240. Absent: 180."`
	Session        string      `json:"session,omitempty" doc:"The session every turn runs in, one after the other. Absent: each turn opens a new session."`
	Folder         string      `json:"folder,omitempty" doc:"In place of session: the folder each new session works on, by its name, as POST /api/v0/turns takes it. Absent too: each works in scratch."`
	FolderRef      string      `json:"folder_ref,omitempty" doc:"In place of folder: its reference (fld_ and 16 hex digits)."`
	On             string      `json:"on,omitempty" doc:"With folder or folder_ref: the machine that holds it, by its name or id."`
}

// request is t as POST /api/v0/turns takes it.
func (t OnTurn) request() TurnRequest {
	return TurnRequest{Session: t.Session, Agent: t.Agent, Prompt: t.Prompt, Model: t.Model, TimeoutMinutes: t.TimeoutMinutes,
		Folder: t.Folder, FolderRef: t.FolderRef, On: t.On}
}

// OnSkip is the latest start a timer, or an on that starts an automation, skipped,
// as the API shows it.
type OnSkip struct {
	Due    *time.Time `json:"due,omitempty" doc:"The due time that was skipped, in UTC. Absent for an on over an event."`
	Turn   string     `json:"turn,omitempty" names:"turn,leave" doc:"For an on over an event: the turn whose end started nothing. Absent when your key may not read it."`
	Reason string     `json:"reason" doc:"missed: control was away, or could not start the turn, for a minute or more after it. overlap: the turn or the run it started before had not ended. refused: the turn or the run could not be asked for. circle: the automation is on the way to the turn that ended, so it does not start for it."`
	Error  string     `json:"error,omitempty" names:"reason" doc:"For refused: why, as POST /api/v0/turns, or for a run POST /api/v0/automations/{id}/runs, would have answered. It is AgentBus's own reason: whole when your key may read the automation and the key the start asks with, or is that key, and else a fixed sentence."`
	Kept   kept       `json:"-"`
	Times  int        `json:"times" doc:"How many times in a row a due time was skipped for this reason. Being away past several due times (missed) counts once."`
}

// Refusals of a timer. Fixed wording.
const (
	timerOneOf    = "send exactly one of every, cron, at and event"
	timerNotEvent = "every, cron, at, timezone, key and turn make a timer: an on over an event takes none of them"
	timerNeedsKey = "key is required: who asks for each turn. It must be your own key or one it made, by its id or its name (GET /api/v0/keys lists them)"
	timerBadKey   = "key must be your own key or one it made, by its id or its name (GET /api/v0/keys lists them)"
	timerTwoKeys  = "two keys have that name: send the key's id (GET /api/v0/keys lists them)"
	timerBadTurn  = "turn is required: an object with prompt, and with agent or session, as POST /api/v0/turns takes them"
	timerNoShell  = "a timer starts a saved agent's turn, never a command line"
	timerNoAgent  = "a timer's turn needs agent, or session to continue one"
)

// unknownField is the first name data's object holds that v, a struct, has no
// field for, quoted; "" for none.
func unknownField(data []byte, v any) string {
	var m map[string]json.RawMessage
	if json.Unmarshal(data, &m) != nil {
		return ""
	}
	t := reflect.TypeOf(v)
	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		delete(m, name)
	}
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	if len(names) == 0 {
		return ""
	}
	slices.Sort(names)
	if len(names[0]) > 64 {
		return "that name"
	}
	return strconv.Quote(names[0])
}

// isTimer says a POST /api/v0/ons body asks for a timer: it holds a field only
// a timer has. A turn that is no object is the form removed in 0.6.8.
func isTimer(data []byte) bool {
	var m map[string]json.RawMessage
	if json.Unmarshal(data, &m) != nil {
		return false
	}
	for _, f := range []string{"every", "cron", "at", "timezone", "key"} {
		if _, ok := m[f]; ok {
			return true
		}
	}
	return bytes.HasPrefix(m["turn"], []byte("{"))
}

// registerTimer is registerOn for a timer.
func (a *API) registerTimer(w http.ResponseWriter, r *http.Request, data []byte) {
	invalid := func(msg string) { writeError(w, http.StatusBadRequest, msg) }
	sent := func(names ...string) (n int, first string) {
		for _, name := range names {
			if sentField(data, name) {
				if n++; first == "" {
					first = name
				}
			}
		}
		return n, first
	}
	n, which := sent("every", "cron", "at", "event")
	if n != 1 {
		invalid(timerOneOf)
		return
	}
	if which == "event" {
		invalid(timerNotEvent)
		return
	}
	if name := unknownField(data, OnRequest{}); name != "" {
		invalid("an on has no field " + name)
		return
	}
	if _, name := sent("filter", "report", "session"); name != "" {
		invalid(name + " does not go with every, cron or at: it is of an on over an event")
		return
	}
	var parts struct {
		Turn json.RawMessage `json:"turn"`
	}
	if json.Unmarshal(data, &parts) != nil || !bytes.HasPrefix(parts.Turn, []byte("{")) {
		invalid(timerBadTurn)
		return
	}
	if name := unknownField(parts.Turn, OnTurn{}); name != "" {
		invalid("a timer's turn does not take " + name)
		return
	}
	var body OnRequest
	if !decodeObjectBytes(data, &body) || body.Turn == nil {
		invalid("the body must be a JSON object with every, cron or at, key and turn")
		return
	}
	if which == "at" {
		if err := queue.CheckAt(body.At, body.Timezone); err != nil {
			invalid(err.Error())
			return
		}
	}
	if msg := checkIdempotencyKey(body.IdempotencyKey); msg != "" {
		invalid(msg)
		return
	}
	if msg := timerTurnShape(*body.Turn); msg != "" {
		invalid(msg)
		return
	}
	c := callerOf(r)
	key, msg, err := a.timerKey(c, body.Key)
	if err != nil {
		a.internal(w)
		return
	}
	if msg != "" {
		invalid(msg)
		return
	}
	maker := c.maker()
	// Each turn is work in its session, or in one not made yet: the caller's
	// policy decides registerOn there, as for the other on.
	if body.Turn.Session != "" {
		if !c.decideIn(a, w, "registerOn", body.Turn.Session) {
			return
		}
	} else if !c.decide(a, w, "registerOn", policy.New(policy.Session)) {
		return
	}
	// The turn is checked as it will be when it is due, now, so a timer that
	// could start nothing is refused to its maker's face.
	as, _, ok := a.timerCaller(w, key, maker)
	if !ok {
		return
	}
	if _, ok := a.checkTimerTurn(w, as, body.Turn.request()); !ok {
		return
	}
	if t := body.Turn; t.Folder != "" || t.FolderRef != "" {
		_, _, status, msg, err := a.namedFolder(withCaller(r.Context(), as), t.Folder, t.FolderRef, t.On)
		if err != nil {
			a.internal(w)
			return
		}
		if msg != "" {
			writeError(w, status, msg)
			return
		}
	}
	turn, err := json.Marshal(body.Turn)
	if err != nil {
		a.internal(w)
		return
	}
	on, err := a.cfg.Queue.RegisterTimer(queue.DefaultTeam, queue.Timer{Every: body.Every, Cron: body.Cron, Timezone: body.Timezone, At: body.At, Key: key, Turn: turn},
		body.Turn.Session, body.IdempotencyKey, maker)
	var bad *queue.ScheduleError
	switch {
	case errors.As(err, &bad):
		invalid(bad.Error())
	case a.writeKeyEnded(w, r, err):
	case errors.Is(err, queue.ErrKeyConflict):
		writeError(w, http.StatusConflict, onKeyUsed)
	case err != nil:
		a.internal(w)
	default:
		v := onView(on)
		a.writeShown(w, c, http.StatusCreated, &v, "registerOn")
	}
}

// timerTurnShape is why t can be no turn, whatever the record holds, "" when it
// can. The words are POST /api/v0/turns'.
func timerTurnShape(t OnTurn) string {
	folder := t.Folder != "" || t.FolderRef != ""
	switch {
	case t.Session != "" && !sessionID.MatchString(t.Session):
		return "session must match " + sessionID.String()
	case t.Session != "" && folder:
		return turnFolderAndSession
	case t.Folder != "" && t.FolderRef != "":
		return turnFolderBoth
	case t.Session == "" && t.Agent == "":
		return timerNoAgent
	case t.On != "" && !folder:
		return turnOnAlone
	case t.FolderRef != "" && !queue.FolderRefShape.MatchString(t.FolderRef):
		return "folder_ref must be " + queue.FolderRefShape.String()
	case len(t.Folder) > maxNamedFolder || strings.ContainsAny(t.Folder, "/\x00") || !utf8.ValidString(t.Folder):
		return badTurnFolder
	case len(t.On) > maxNamedMachine || !utf8.ValidString(t.On):
		return badTurnOn
	case t.TimeoutMinutes < 0 || t.TimeoutMinutes > MaxCommandMinutes:
		return commandBadTimeout
	}
	return run.CheckPrompt(t.Prompt, t.Model)
}

// timerKey is the id of the key c names: its own, or one it made. msg says why
// it may not.
func (a *API) timerKey(c *caller, name string) (id, msg string, err error) {
	if name == "" {
		return "", timerNeedsKey, nil
	}
	if a.cfg.Keys == nil {
		return "", timerBadKey, nil
	}
	own := ownKey(c)
	all, err := a.cfg.Keys.Keys(queue.DefaultTeam)
	if err != nil {
		return "", "", err
	}
	var named []string
	for _, k := range all {
		if own == "" || k.ID != own && k.MadeBy != own {
			continue
		}
		at := k.ID
		if k.ID == name {
			return at, "", nil
		}
		if k.Name == name {
			named = append(named, at)
		}
	}
	switch len(named) {
	case 0:
		return "", timerBadKey, nil
	case 1:
		return named[0], "", nil
	}
	return "", timerTwoKeys, nil
}

// timerLimits are what a timer a turn made is held to: the machines and the
// workspaces of that turn. It is no agentLimits, so what a due turn makes is
// not that turn's ask: it hears no result, and its request tree is a new one.
type timerLimits struct {
	agentLimits
	fired queue.Fired // the firing, once it is due
}

// home is none: a due turn is no ask of the turn that made its timer, so what it
// opens with no folder has a scratch of its own.
func (timerLimits) home(*API, http.ResponseWriter) (ids.WorkspaceID, bool) { return "", true }

// origin is what the session.created of a session a due turn opens says of it:
// the timer, and the session whose turn made it, which store.UnderCopy follows,
// so nothing below a timer made in a copy runs with no box.
func (l timerLimits) origin() *event.Origin {
	return &event.Origin{Kind: event.OriginOn, On: l.fired.On, Due: &l.fired.Due, MadeIn: l.g.Session}
}

// timerCaller is the caller a timer's turn is asked for as: its key, as it is
// now, held to what the turn that made the timer could reach. id is the key's.
func (a *API) timerCaller(w http.ResponseWriter, id string, maker queue.Maker) (c *caller, keyID string, ok bool) {
	if a.cfg.Keys == nil {
		writeError(w, http.StatusBadRequest, timerBadKey)
		return nil, "", false
	}
	k, err := a.cfg.Keys.Key(queue.DefaultTeam, id)
	switch {
	case errors.Is(err, queue.ErrTreeRevoked), errors.Is(err, queue.ErrNotFound):
		writeError(w, http.StatusForbidden, "the timer's key has ended")
		return nil, "", false
	case err != nil:
		a.internal(w)
		return nil, "", false
	}
	c = &caller{Grant: run.KeyGrant(a.grantOwner(), k.ID, k.Name, k.Chain), limits: noLimits{}}
	if maker.Turn != "" {
		j, err := a.cfg.Queue.JobByTurn(queue.DefaultTeam, maker.Turn)
		if err != nil {
			a.internal(w)
			return nil, "", false
		}
		c.limits = timerLimits{agentLimits: agentLimits{a: a, g: jobs.TurnGrant(j)}}
	}
	return c, k.ID, true
}

// checkTimerTurn says c may ask for body now, and gives the agent it runs on.
// It has answered when it says no. A refusal by the key's policy is told in the
// record, as any request's is (refuse): of a due turn that is where the key and the
// line are, since the timer's skip (queue/timer.go) names neither.
func (a *API) checkTimerTurn(w http.ResponseWriter, c *caller, body TurnRequest) (ag agents.Agent, ok bool) {
	no := func(status int, msg string) (agents.Agent, bool) {
		writeError(w, status, msg)
		return agents.Agent{}, false
	}
	id, msg := a.namedAgentID(body.Agent)
	if msg != "" {
		return no(http.StatusBadRequest, msg)
	}
	if body.Session != "" {
		bound, found, err := a.cfg.Store.SessionAgent(ids.SessionID(body.Session))
		switch {
		case err != nil:
			a.internal(w)
			return agents.Agent{}, false
		case !found && id == "":
			return no(http.StatusBadRequest, noSessionAgent)
		case found && !a.isAgentID(bound):
			return no(http.StatusConflict, sessionAgentGone)
		case found && id != "" && id != bound:
			return no(http.StatusConflict, otherAgent(bound, id))
		case found:
			id = bound
		}
	}
	if ag, ok = a.turnAgent(w, id, ids.SessionID(body.Session), queue.Asked{}); !ok {
		return ag, false
	}
	if h, known := harness.Get(ag.Harness); known && h.Info().NoModel {
		return no(http.StatusBadRequest, timerNoShell)
	}
	ask := policy.Ask{Action: "startTurn", On: agentNamed(ag)}
	if d := c.Decide(ask); !d.Allow {
		a.refuse(w, c, ask, d)
		return ag, false
	}
	var scratch ids.SessionID
	if body.Session != "" {
		ws, found, err := a.workspaceOf(body.Session)
		if err == nil && found {
			_, scratch, _, _, found, err = a.place(ws)
		}
		if err != nil {
			a.internal(w)
			return ag, false
		}
		if !found {
			return no(http.StatusNotFound, "no such session")
		}
	}
	made, held := c.limits.(timerLimits)
	if !held {
		return ag, true
	}
	switch {
	case body.Session != "":
		why, err := a.toldRefusal(c.Grant, made.g, body.Session)
		if err != nil {
			a.internal(w)
			return ag, false
		}
		if why != "" {
			writeError(w, http.StatusForbidden, why)
			return ag, false
		}
	case body.Folder == "" && body.FolderRef == "":
		scratch = ids.SessionID(made.g.Session) // some scratch: which one is nothing to the check
	case !made.g.InFolder && ag.Mode != policy.Copy:
		writeError(w, http.StatusForbidden, turnSendFolder)
		return ag, false
	}
	return ag, a.mayAskUnboxed(w, &caller{Grant: made.g, limits: made.agentLimits}, scratch, ag)
}

func withCaller(ctx context.Context, c *caller) *http.Request {
	r, _ := http.NewRequestWithContext(context.WithValue(ctx, callerKey{}, c), http.MethodPost, "/api/v0/turns", nil)
	return r
}

// answer keeps what a handler answered, for a turn no request asked for.
type answer struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *answer) Header() http.Header { return w.header }
func (w *answer) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *answer) Write(b []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.body.Write(b)
}

// errTimerFault: a due turn could not be asked for by a fault, or as the queue
// was full: neither is the timer's, so it is tried again (queue.StartTimer).
var errTimerFault = errors.New("api: a timer's turn could not be asked for now")

// StartTimer is queue.StartTimer: it asks for timer on's turn, due as f says,
// with the timer's key.
func (a *API) StartTimer(on queue.On, f queue.Firing) (refused string, err error) {
	w := &answer{header: http.Header{}}
	a.startTimer(w, on, f)
	switch w.status {
	case http.StatusAccepted:
		return "", nil
	case http.StatusTooManyRequests:
		return "", errTimerFault
	}
	return w.refusal()
}

func (a *API) startTimer(w http.ResponseWriter, on queue.On, f queue.Firing) {
	var t OnTurn
	if json.Unmarshal(on.Timer.Turn, &t) != nil {
		writeError(w, http.StatusBadRequest, "the timer's turn cannot be read")
		return
	}
	c, key, ok := a.timerCaller(w, on.Timer.Key, on.Maker)
	if !ok {
		return
	}
	c.from, c.saved = timerCause(f), true
	body := t.request()
	ag, ok := a.checkTimerTurn(w, c, body)
	if !ok {
		return
	}
	if l, made := c.limits.(timerLimits); made {
		l.fired = queue.Fired{On: f.On, Due: f.Due}
		c.limits = l
	}
	r := withCaller(context.Background(), c)
	k := queue.Asked{Key: f.Key(), Sent: turnFingerprint(body), Fire: &f}
	a.noteKeyUse(key, "")
	if body.Session == "" {
		a.firstTurn(w, r, &body, k)
		return
	}
	a.timerSessionTurn(w, r, c, body, ag, k)
}

// timerSessionTurn asks for a due turn in the session it names: what run does
// for a key's turn in a session, once its checks (checkTimerTurn) passed.
func (a *API) timerSessionTurn(w http.ResponseWriter, r *http.Request, c *caller, body TurnRequest, ag agents.Agent, k queue.Asked) {
	session := ids.SessionID(body.Session)
	ws, found, err := a.cfg.Store.WorkspaceOf(session)
	if err != nil || !found {
		a.internal(w)
		return
	}
	wsp, scratch, awaits, _, found, err := a.place(ws)
	if err != nil || !found {
		a.internal(w)
		return
	}
	spec := queue.Spec{Prompt: body.Prompt, Model: body.Model, Session: session, Awaits: awaits, TimeLimit: int64(body.TimeoutMinutes) * 60}
	placeOn(&spec, wsp, scratch)
	if ag, found = a.sessionTurnAgent(w, r, session, ag.ID, ag, k, spec); !found {
		return
	}
	a.withAgent(&spec, ag)
	if spec.Model == "" {
		spec.AgentModel = ag.Model
	}
	// A turn open in the record that is no job of this queue cannot be waited
	// for (run).
	if foreign, err := a.foreignTurnOpen(body.Session); err != nil {
		a.internal(w)
		return
	} else if foreign {
		busy, err := a.cfg.Queue.SessionHasWork(queue.DefaultTeam, body.Session)
		if err != nil {
			a.internal(w)
			return
		}
		if !busy {
			writeError(w, http.StatusConflict, run.TurnRunning)
			return
		}
	}
	job, created, err := a.cfg.Queue.CreateAskedTurn(queue.DefaultTeam, k, spec, queue.Links{KeyID: c.KeyID, KeyName: c.KeyName})
	a.answerQueued(w, r, job, created, err)
}
