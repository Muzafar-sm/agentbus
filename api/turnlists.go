package api

// The paged lists of one turn: its model calls (GET /api/v0/turns/{id}/calls) and
// its tool calls (.../tools). None is cut: each pages with before and limit.

import (
	"net/http"

	"github.com/staysup/agentbus/store"
)

// TurnCallsPage is the answer to GET /api/v0/turns/{id}/calls.
type TurnCallsPage struct {
	Store      string      `json:"store" doc:"The store id."`
	Seq        int64       `json:"seq" doc:"The seq the page was read at."`
	Count      int         `json:"count" doc:"The turn's model calls in all; calls holds one page."`
	Calls      []ModelCall `json:"calls" doc:"A page of the turn's model calls, oldest first."`
	NextBefore *int64      `json:"next_before" doc:"The before for the next, earlier page, or null when the page reaches the first call."`
}

// TurnToolsPage is the answer to GET /api/v0/turns/{id}/tools.
type TurnToolsPage struct {
	Store      string     `json:"store" doc:"The store id."`
	Seq        int64      `json:"seq" doc:"The seq the page was read at."`
	Count      int        `json:"count" doc:"The turn's tool calls in all; calls holds one page."`
	Calls      []ToolCall `json:"calls" doc:"A page of the turn's tool calls, oldest first, each with the commands it ran."`
	NextBefore *int64     `json:"next_before" doc:"The before for the next, earlier page, or null when the page reaches the first tool call."`
}

// turnByID finds the turn id (and an optional ?session=) as
// GET /api/v0/turns/{id} does, writing the 404 or 400 when it cannot. A turn
// that has not started (queued, or ended before it started) is the turn its
// job describes: it has no started time, no calls and no changes, so the
// routes under it answer it with empty lists. Its state is the one
// GET /api/v0/turns/{id} shows.
func (a *API) turnByID(w http.ResponseWriter, r *http.Request, id string) (store.Turn, bool) {
	rec, j, ok := a.findTurn(w, r, id)
	if !ok {
		return store.Turn{}, false
	}
	if rec == nil {
		return a.waiting(*j).Turn, true
	}
	return a.view(*rec, j).Turn, true
}

// GET /api/v0/turns/{id}/calls: a page of the turn's model calls.
func (a *API) turnCalls(w http.ResponseWriter, r *http.Request, id string) {
	t, ok := a.turnByID(w, r, id)
	if !ok {
		return
	}
	before, limit, ok := pageParams(w, r)
	if !ok {
		return
	}
	act, err := a.buildActivity(t.ID, t.Session)
	if err != nil {
		a.internal(w)
		return
	}
	window, next := pageBefore(act.Calls, before, limit)
	if window == nil {
		window = []ModelCall{}
	}
	writeJSON(w, http.StatusOK, TurnCallsPage{Store: a.cfg.Store.ID(), Seq: a.cfg.Store.Last(),
		Count: len(act.Calls), Calls: window, NextBefore: next})
}

// GET /api/v0/turns/{id}/tools: a page of the turn's tool calls.
func (a *API) turnTools(w http.ResponseWriter, r *http.Request, id string) {
	t, ok := a.turnByID(w, r, id)
	if !ok {
		return
	}
	before, limit, ok := pageParams(w, r)
	if !ok {
		return
	}
	act, err := a.buildActivity(t.ID, t.Session)
	if err != nil {
		a.internal(w)
		return
	}
	window, next := pageBefore(act.Tools, before, limit)
	if window == nil {
		window = []ToolCall{}
	}
	writeJSON(w, http.StatusOK, TurnToolsPage{Store: a.cfg.Store.ID(), Seq: a.cfg.Store.Last(),
		Count: len(act.Tools), Calls: window, NextBefore: next})
}
