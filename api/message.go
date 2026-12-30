package api

import (
	"errors"
	"net/http"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
)

// Message is where a message sent to a session is (queue.MessageState).
type Message struct {
	ID          ids.MessageID `json:"id" doc:"The message's id (m_ and 16 hex digits)."`
	Session     string        `json:"session"`
	State       string        `json:"state" doc:"turn, delivered, pending or withdrawn. turn: it is, or was, a turn of its own, turn. delivered: a working turn of the session was given it as a note, delivered_to. pending: offered as a note to the session's working turn, not taken yet, or held behind an archive's removal in the workspace, to run after it as a turn of its own (steer). withdrawn: it ended neither given nor run: the person withdrew it (DELETE on it, or a stop of its turn id), or its session ended first. No turn of it shows."`
	Turn        string        `json:"turn,omitempty" doc:"With state turn: the message's own turn, as GET /api/v0/turns/{id} shows it."`
	DeliveredTo string        `json:"delivered_to,omitempty" doc:"With state delivered: the turn that was given the message as a note. Its record holds the note as a context.added piece whose message is this id."`
	Steer       string        `json:"steer,omitempty" doc:"As POST /api/v0/turns answered it: what became of the message's note when the session was busy. Absent when the session was idle."`
}

// GET /api/v0/sessions/{id}/messages/{message}
func (a *API) getMessage(w http.ResponseWriter, r *http.Request, session string) {
	if a.cfg.Queue == nil {
		writeError(w, http.StatusNotFound, noMessage)
		return
	}
	id := ids.MessageID(r.PathValue("message"))
	j, err := a.cfg.Queue.JobByMessage(queue.DefaultTeam, id)
	if errors.Is(err, queue.ErrNotFound) || (err == nil && turnSession(j) != session) {
		writeError(w, http.StatusNotFound, noMessage)
		return
	}
	if err != nil {
		a.internal(w)
		return
	}
	writeJSON(w, http.StatusOK, messageOf(j))
}

// DELETE /api/v0/sessions/{id}/messages/{message}: withdraw a pending
// message, so it is neither given nor run.
func (a *API) withdrawMessage(w http.ResponseWriter, r *http.Request, session string) {
	if a.cfg.Queue == nil {
		writeError(w, http.StatusNotFound, noMessage)
		return
	}
	id := ids.MessageID(r.PathValue("message"))
	j, err := a.cfg.Queue.JobByMessage(queue.DefaultTeam, id)
	if errors.Is(err, queue.ErrNotFound) || (err == nil && turnSession(j) != session) {
		writeError(w, http.StatusNotFound, noMessage)
		return
	}
	if err != nil {
		a.internal(w)
		return
	}
	if state, _ := queue.MessageState(j); state != queue.MessagePending {
		writeError(w, http.StatusConflict, notPending)
		return
	}
	switch j, err = a.cfg.Queue.CancelBy(queue.DefaultTeam, j.ID, askedBy(r)); {
	case a.writeKeyEnded(w, r, err):
		return
	case errors.Is(err, queue.ErrClaimed):
		writeError(w, http.StatusConflict, noteHeld)
		return
	case err != nil:
		a.internal(w)
		return
	}
	// A runner took it between the read and the cancel: it is a turn now,
	// which stops as a turn does.
	writeJSON(w, http.StatusOK, messageOf(j))
}

// messageOf is the message turn job j carries.
func messageOf(j queue.Job) Message {
	m := Message{ID: j.Links.Message, Session: turnSession(j), Steer: j.Links.Steer}
	m.State, m.DeliveredTo = queue.MessageState(j)
	if m.State == queue.MessageTurn {
		m.Turn = j.Turn
	}
	return m
}

const (
	noMessage  = "no such message in this session"
	notPending = "this message is not pending: it was delivered, withdrawn, or is a turn of its own (stop that turn instead)"
	noteHeld   = "the working turn is giving this message to its model now; read it again: it becomes delivered, or runs as a turn you can stop"
)
