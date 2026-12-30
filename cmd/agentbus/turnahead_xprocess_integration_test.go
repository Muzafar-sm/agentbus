//go:build integration

package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/staysup/agentbus/queue"
)

// A finished agent can still hold its workspace while its runner's finish is
// travelling to control. Ahead is that workspace lane until the job ends on
// control, the same jobs Take waits for there, even after run.ended has
// reached the record.
//
// The proxy holds every finish, not only the first. The runner posts finish
// and retries when that call runs out or its connection fails; a retry has to stay
// held too, or the lane opens while the test is still reading ahead.
func TestXProcAheadCountsUntilFinishAccepted(t *testing.T) {
	t.Parallel()
	x := startServer(t, "claude")
	x.setAgentEnv("ABTEST_FAKE_STDOUT=done")
	p := newFinishHoldProxy(t, x.base)
	x.addRunnerVia(p.srv.URL, "far", t.TempDir())
	fs := x.folders()
	code, first := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": fs[0].Ref,
		"machine": fs[0].Machine, "prompt": "first"})
	if code != http.StatusAccepted || first.Turn == "" {
		t.Fatalf("first: %d %+v", code, first)
	}
	waitFor(t, "run.ended reaches control before finish", func() bool {
		return hasKind(x.recordKinds(first.Session), "run.ended")
	})
	if p.finished() {
		t.Fatal("a finish reached control while it was held")
	}

	type view struct {
		ID      string `json:"id"`
		State   string `json:"state"`
		Error   string `json:"error"`
		Ahead   int    `json:"ahead"`
		Session string `json:"session"`
	}
	read := func(id string) view {
		t.Helper()
		code, raw := x.get("/api/v0/turns/" + id)
		var one struct {
			Turn view `json:"turn"`
		}
		if code != http.StatusOK || json.Unmarshal(raw, &one) != nil {
			t.Fatalf("read: %d %s", code, raw)
		}
		return one.Turn
	}
	if got := read(first.Turn); got.State != "working" {
		t.Fatalf("finish not accepted: %+v, want running", got)
	}
	code, raw := x.get("/api/v0/sessions/" + first.Session)
	var session struct {
		Session struct {
			Workspace string `json:"workspace"`
		} `json:"session"`
	}
	if code != http.StatusOK || json.Unmarshal(raw, &session) != nil || session.Session.Workspace == "" {
		t.Fatalf("session workspace: %d %s", code, raw)
	}
	ws := session.Session.Workspace
	code, raw = x.post("/api/v0/sessions", map[string]any{"workspace": ws})
	var sibling struct {
		Session string `json:"session"`
	}
	if code != http.StatusCreated || json.Unmarshal(raw, &sibling) != nil || sibling.Session == "" {
		t.Fatalf("sibling session: %d %s", code, raw)
	}
	post := func(sessionID, prompt string, want int) string {
		t.Helper()
		code, raw := x.post("/api/v0/turns", map[string]any{"session": sessionID, "agent": "claude", "prompt": prompt})
		var out struct {
			Turn  string `json:"turn"`
			State string `json:"state"`
			Ahead int    `json:"ahead"`
		}
		if code != http.StatusAccepted || json.Unmarshal(raw, &out) != nil || out.Turn == "" ||
			out.State != "submitted" || out.Ahead != want {
			t.Fatalf("post %q: %d %s, want 202 queued ahead %d", prompt, code, raw, want)
		}
		if got := read(out.Turn); got.State != "submitted" || got.Ahead != want {
			t.Fatalf("detail %s: %+v, want queued ahead %d", out.Turn, got, want)
		}
		code, raw = x.get("/api/v0/turns?session=" + sessionID)
		var page struct {
			Turns []view `json:"turns"`
		}
		if code != http.StatusOK || json.Unmarshal(raw, &page) != nil {
			t.Fatalf("list: %d %s", code, raw)
		}
		found := false
		for _, got := range page.Turns {
			if got.ID == out.Turn {
				found = true
				if got.State != "submitted" || got.Ahead != want {
					t.Fatalf("list %s: %+v, want queued ahead %d", out.Turn, got, want)
				}
			}
		}
		if !found {
			t.Fatal("queued turn missing from list")
		}
		return out.Turn
	}
	// Over the note limit, so this stays a submitted turn. A short prompt would
	// be offered to the working turn as a note and would not enter the lane.
	same := post(first.Session, strings.Repeat("n", queue.MaxNote+1), 1)
	other := post(sibling.Session, "another session, same workspace", 2)
	// The sibling session already has a turn waiting, so a short prompt would be
	// a note. Over the limit, it is another submitted turn in the lane.
	last := post(sibling.Session, strings.Repeat("a", queue.MaxNote+1), 3)
	for _, id := range []string{same, other, last} {
		if got := read(id); got.State != "submitted" {
			t.Fatalf("turn left the queue while finish was held: %+v", got)
		}
	}

	// Another workspace on the same runner can start while this finish is
	// held. Its own finish is held too, so it stays running until letGo.
	code, independent := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": fs[0].Ref,
		"machine": fs[0].Machine, "prompt": "independent"})
	if code != http.StatusAccepted || independent.Turn == "" {
		t.Fatalf("independent: %d %+v", code, independent)
	}
	waitFor(t, "independent workspace starts while the first finish is held", func() bool {
		got := read(independent.Turn)
		if got.State == "failed" || got.State == "canceled" {
			t.Fatalf("independent turn ended %s: %s", got.State, got.Error)
		}
		return got.State == "working"
	})
	if p.finished() {
		t.Fatal("a finish reached control while the other workspace was starting")
	}
	for _, id := range []string{same, other, last} {
		if got := read(id); got.State != "submitted" {
			t.Fatalf("same workspace passed the held finish: %+v", got)
		}
	}
	p.letGo()
	for _, id := range []string{first.Turn, same, other, last, independent.Turn} {
		waitFor(t, "workspace work finishes after release", func() bool {
			got := read(id)
			if got.State == "failed" || got.State == "canceled" {
				t.Fatalf("turn %s ended %s: %s", id, got.State, got.Error)
			}
			return got.State == "completed"
		})
		if got := read(id); got.Ahead != 0 {
			t.Fatalf("finished turn still has work ahead: %+v", got)
		}
	}
}
