//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// A turn's end always reaches the session that opened its session, across
// processes (control and a separate runner). Twice in two days (2026-11-29 and
// 2026-11-30) a builder finished and nobody heard: its session had been opened
// with POST /api/v0/sessions by a coordinator's turn, its turn started with
// POST /api/v0/turns, and no on was registered, so its end, and a review result
// later delivered into it, went nowhere. Opening a session with a turn token
// now registers that on (api/on.go, reportBackOn).

// hearTurn is a turn as GET /api/v0/turns lists it, with its origin.
type hearTurn struct {
	ID     string `json:"id"`
	State  string `json:"state"`
	Origin *struct {
		Kind    string `json:"kind"`
		Session string `json:"session"`
		Turn    string `json:"turn"`
	} `json:"origin"`
}

// turnsIn is session's turns, newest first.
func (x *xproc) turnsIn(session string) []hearTurn {
	x.t.Helper()
	code, b := x.get("/api/v0/turns?session=" + session)
	if code != 200 {
		x.t.Fatalf("GET /api/v0/turns?session=%s: %d %s", session, code, b)
	}
	var page struct {
		Turns []hearTurn `json:"turns"`
	}
	if err := json.Unmarshal(b, &page); err != nil {
		x.t.Fatalf("turns: %v: %s", err, b)
	}
	return page.Turns
}

// heard is the turns of session that carry the result of turn work.
func (x *xproc) heard(session, work string) []hearTurn {
	var out []hearTurn
	for _, t := range x.turnsIn(session) {
		if t.Origin != nil && t.Origin.Kind == "result" && t.Origin.Turn == work {
			out = append(out, t)
		}
	}
	return out
}

// onsOver is the ons that watch session.
func (x *xproc) onsOver(session string) []map[string]any {
	x.t.Helper()
	code, b := x.get("/api/v0/ons")
	if code != 200 {
		x.t.Fatalf("GET /api/v0/ons: %d %s", code, b)
	}
	var page struct {
		Ons []map[string]any `json:"ons"`
	}
	if err := json.Unmarshal(b, &page); err != nil {
		x.t.Fatalf("ons: %v: %s", err, b)
	}
	var out []map[string]any
	for _, o := range page.Ons {
		if f, ok := o["filter"].(map[string]any); ok && f["session"] == session {
			out = append(out, o)
		}
	}
	return out
}

// askedSession is the session an ask opened, read from ABTEST_FAKE_ASKED.
func askedSession(t *testing.T, asked string) (session, turn string) {
	t.Helper()
	b, err := os.ReadFile(asked)
	if err != nil || !strings.HasPrefix(string(b), "202 ") {
		t.Fatalf("the ask through control's API: %v %s", err, b)
	}
	var st struct {
		Session string `json:"session"`
		Turn    string `json:"turn"`
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(string(b), "202 ")), &st); err != nil || st.Session == "" {
		t.Fatalf("the ask's reply: %v %s", err, b)
	}
	return st.Session, st.Turn
}

// startAsker starts the person's turn "ask someone" in a direct workspace of
// folder, on a separate runner, and returns its session.
func startAsker(t *testing.T, x *xproc, folder string) string {
	t.Helper()
	x.addRunner("far", folder)
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": fs[0].Ref,
		"machine": fs[0].Machine, "prompt": "ask someone"})
	if code/100 != 2 || st.Session == "" {
		t.Fatalf("POST /api/v0/turns: %d %+v", code, st)
	}
	return st.Session
}

// Case 1 (t_0acdebf5edec6093): a turn opens a session with POST
// /api/v0/sessions and starts a turn in it with POST /api/v0/turns, and
// registers no on. The asked turn's end reaches the asking session.
func TestXProcHandAskedTurnReachesTheAsker(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	asked := filepath.Join(t.TempDir(), "asked")
	x := startServer(t, "claude")
	x.setAgentEnv(
		`ABTEST_FAKE_ASK={"agent":"claude","prompt":"do the work"}`,
		"ABTEST_FAKE_ASK_BARE=1",
		"ABTEST_FAKE_ASKED="+asked,
		`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`,
	)
	asker := startAsker(t, x, folder)
	waitFor(t, "the ask", func() bool { _, err := os.Stat(asked); return err == nil })
	_, work := askedSession(t, asked)

	waitFor(t, "the asked turn's result in the asking session", func() bool {
		return len(x.heard(asker, work)) == 1
	})
}

// Case 2 (t_10c90a8d4a09c789): a builder's session was opened by hand, as in
// case 1, and the builder asks for a review through ask_agent. The review's
// result is delivered into the builder's session as a turn AgentBus starts
// (origin result), and that turn's end reaches the session that opened the
// builder's session too.
func TestXProcResultTurnReachesTheOpener(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	asked := filepath.Join(t.TempDir(), "asked")
	mcpOut := filepath.Join(t.TempDir(), "mcp-out")
	x := startServer(t, "claude")
	review, _ := json.Marshal(map[string]any{"name": "ask_agent", "arguments": map[string]any{"agent": "claude", "prompt": "reviewing"}})
	x.setAgentEnv(
		`ABTEST_FAKE_ASK={"agent":"claude","prompt":"build it"}`,
		"ABTEST_FAKE_ASK_BARE=1",
		"ABTEST_FAKE_ASKED="+asked,
		"ABTEST_FAKE_MCP_PROMPT=build it", "ABTEST_FAKE_MCP="+string(review), "ABTEST_FAKE_MCP_OUT="+mcpOut,
		`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`,
	)
	asker := startAsker(t, x, folder)
	waitFor(t, "the ask", func() bool { _, err := os.Stat(asked); return err == nil })
	builder, _ := askedSession(t, asked)

	// The review's result, delivered into the builder's session.
	var result string
	waitFor(t, "the review's result in the builder's session", func() bool {
		for _, tt := range x.turnsIn(builder) {
			if tt.Origin != nil && tt.Origin.Kind == "result" && tt.Origin.Session != asker {
				result = tt.ID
				return true
			}
		}
		return false
	})
	if b, _ := os.ReadFile(mcpOut); !strings.HasPrefix(string(b), "200 ") || strings.Contains(string(b), `"isError":true`) {
		t.Fatalf("the builder's ask_agent call: %s", b)
	}
	waitFor(t, "the result turn's end in the opener's session", func() bool {
		return len(x.heard(asker, result)) == 1
	})
}

// No duplicates: a turn asks as the ask_agent app did until 0.6.10 (a session,
// an on over it of its own, then the turn), and later follows up in that
// session with POST /api/v0/turns. The session has one on, and each of its two
// turns reaches the asker once.
func TestXProcFollowUpReachesTheAskerOnce(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	asked := filepath.Join(t.TempDir(), "asked")
	x := startServer(t, "claude")
	x.setAgentEnv(
		`ABTEST_FAKE_ASK={"agent":"claude","prompt":"do the work"}`,
		"ABTEST_FAKE_ASKED="+asked,
		`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`,
	)
	asker := startAsker(t, x, folder)
	waitFor(t, "the ask", func() bool { _, err := os.Stat(asked); return err == nil })
	session, first := askedSession(t, asked)
	waitFor(t, "the first result", func() bool { return len(x.heard(asker, first)) == 1 })

	// The asker's next turn follows up in the asked session with its own token.
	if code, st := x.startTurnX(map[string]any{"session": asker, "agent": "claude", "prompt": "follow up"}); code/100 != 2 {
		t.Fatalf("POST /api/v0/turns follow up: %d %+v", code, st)
	}
	var second string
	waitFor(t, "the follow-up turn", func() bool {
		b, err := os.ReadFile(asked + ".followup")
		if err != nil {
			return false
		}
		var st struct {
			Turn string `json:"turn"`
		}
		_, j, _ := strings.Cut(string(b), " ")
		json.Unmarshal([]byte(j), &st)
		second = st.Turn
		return strings.HasPrefix(string(b), "202 ") && second != ""
	})
	waitFor(t, "the follow-up's result", func() bool { return len(x.heard(asker, second)) == 1 })

	// Every turn has ended; give the control loop a few more ticks to make a
	// second delivery, were there one to make.
	time.Sleep(2 * time.Second)
	if n := len(x.heard(asker, first)); n != 1 {
		t.Fatalf("the first turn reached the asker %d times, want 1", n)
	}
	if n := len(x.heard(asker, second)); n != 1 {
		t.Fatalf("the follow-up reached the asker %d times, want 1", n)
	}
	if ons := x.onsOver(session); len(ons) != 1 {
		t.Fatalf("ons over the asked session: %v, want 1", ons)
	}
}

// Whoever asks hears (gap b26f4f7, 2026-12-12): a turn that posts a turn into
// a session another session opened hears that turn's end, across processes
// (control and a separate runner). The asker's turn A opens session B and asks
// there; B's turn opens session C with call_api, so B is C's opener, not A.
// A's next turn then asks into C with POST /api/v0/turns (C belongs to
// A's key too). Before, only C's opener, B, heard it, and A never did.
func TestXProcAskerHearsATurnInASessionItDidNotOpen(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	dir := t.TempDir()
	asked, opened, cFile, posted := filepath.Join(dir, "asked"), filepath.Join(dir, "opened"), filepath.Join(dir, "c"), filepath.Join(dir, "posted")
	x := startServer(t, "claude")
	open, _ := json.Marshal(map[string]any{"name": "call_api", "arguments": map[string]any{"method": "POST", "path": "/api/v0/sessions", "body": map[string]any{}}})
	x.setAgentEnv(
		`ABTEST_FAKE_ASK={"agent":"claude","prompt":"open one"}`,
		"ABTEST_FAKE_ASK_BARE=1",
		"ABTEST_FAKE_ASKED="+asked,
		"ABTEST_FAKE_MCP_PROMPT=open one", "ABTEST_FAKE_MCP="+string(open), "ABTEST_FAKE_MCP_OUT="+opened,
		"ABTEST_FAKE_POST_PROMPT=ask into c",
		`ABTEST_FAKE_POST=/api/v0/turns {"session":"@session@","agent":"claude","prompt":"work"}`,
		"ABTEST_FAKE_POST_SESSION="+cFile, "ABTEST_FAKE_POST_OUT="+posted,
		`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`,
	)
	a := startAsker(t, x, folder)
	waitFor(t, "the ask into B", func() bool { _, err := os.Stat(asked); return err == nil })
	b, _ := askedSession(t, asked)

	// B's turn opened C: its session id, out of call_api's text.
	var c string
	waitFor(t, "B opening C", func() bool {
		raw, err := os.ReadFile(opened)
		if err != nil {
			return false
		}
		m := regexp.MustCompile(`session\\?":\s*\\?"([^"\\]+)`).FindSubmatch(raw)
		if !strings.HasPrefix(string(raw), "200 ") || m == nil {
			t.Fatalf("B's call_api POST /api/v0/sessions: %s", raw)
		}
		c = string(m[1])
		return true
	})
	if c == b || c == a {
		t.Fatalf("C is %s, B %s, A %s", c, b, a)
	}
	if err := os.WriteFile(cFile, []byte(c), 0o600); err != nil {
		t.Fatal(err)
	}

	// A's next turn asks into C.
	if code, st := x.startTurnX(map[string]any{"session": a, "agent": "claude", "prompt": "ask into c"}); code/100 != 2 {
		t.Fatalf("A's next turn: %d %+v", code, st)
	}
	var work string
	waitFor(t, "A's ask into C", func() bool {
		raw, err := os.ReadFile(posted)
		if err != nil {
			return false
		}
		var st struct {
			Session string `json:"session"`
			Turn    string `json:"turn"`
		}
		_, j, _ := strings.Cut(string(raw), " ")
		if !strings.HasPrefix(string(raw), "202 ") || json.Unmarshal([]byte(j), &st) != nil || st.Session != c || st.Turn == "" {
			t.Fatalf("A's POST /api/v0/turns into C: %s", raw)
		}
		work = st.Turn
		return true
	})
	x.waitTurnEnd(work, "completed")
	waitFor(t, "C's turn's result in A's session", func() bool { return len(x.heard(a, work)) == 1 })
	waitFor(t, "C's turn's result in B's session, its opener's", func() bool { return len(x.heard(b, work)) == 1 })
}
