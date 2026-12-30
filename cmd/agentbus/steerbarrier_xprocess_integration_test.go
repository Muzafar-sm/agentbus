//go:build integration

package main

// Helpers for a message sent to a turn that works, across real processes.

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/staysup/agentbus/queue"
)

// barrierMessage is POST /api/v0/turns' answer to a message to a busy
// session.
type barrierMessage struct {
	Turn    string `json:"turn"`
	State   string `json:"state"`
	Message string `json:"message"`
	Steer   string `json:"steer"`
}

func sendBarrierMessage(t *testing.T, x *xproc, session, prompt string) barrierMessage {
	t.Helper()
	code, raw := x.post("/api/v0/turns", map[string]any{"session": session, "prompt": prompt})
	var m barrierMessage
	if code != http.StatusAccepted || json.Unmarshal(raw, &m) != nil || m.State != queue.MessagePending || m.Steer != queue.SteerOffered {
		t.Fatalf("the message %q: %d %s", prompt, code, raw)
	}
	return m
}

// barrierMessageState is GET /api/v0/sessions/{id}/messages/{message}.
func barrierMessageState(x *xproc, session, id string) (state, turn, deliveredTo string) {
	code, raw := x.get("/api/v0/sessions/" + session + "/messages/" + id)
	var m struct {
		State       string `json:"state"`
		Turn        string `json:"turn"`
		DeliveredTo string `json:"delivered_to"`
	}
	if code != 200 || json.Unmarshal(raw, &m) != nil {
		return "", "", ""
	}
	return m.State, m.Turn, m.DeliveredTo
}
