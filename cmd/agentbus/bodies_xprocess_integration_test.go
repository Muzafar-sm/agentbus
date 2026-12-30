//go:build integration

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// A plan turn's calls go from the runner's gateway to the vendor on the
// tool's own login, so only the runner keeps their bodies. They reach
// control with the turn's events (protocol 10, runner/bodies.go), so GET
// /api/v0/turns/{id}/calls/{exchange} on control shows the request and its
// reply. The tool's own token, which the runner's gateway learned from the
// call's header and control never saw, is hidden in a body that quotes it:
// control could not hide it itself.
func TestXProcPlanTurnBodiesReachControl(t *testing.T) {
	t.Parallel()
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, claudeReply)
	}))
	defer vendor.Close()
	folder := t.TempDir()
	x := startServerUpstream(t, vendor.URL, "claude")
	x.setAgentEnv(`ABTEST_FAKE_BODY={"model":"claude-x","messages":[{"role":"user","content":"the login is ` + fakeSubscription + ` here"}]}`)
	x.addRunner("far", folder)
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": fs[0].Ref,
		"machine": fs[0].Machine, "prompt": "hi"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("turn: %d %+v", code, st)
	}
	var exchange string
	waitFor(t, "the call's model.requested on control", func() bool {
		for _, e := range x.events(st.Session) {
			if e.Kind == "model.requested" && e.Exchange != "" {
				exchange = e.Exchange
				return true
			}
		}
		return false
	})
	var body []byte
	waitFor(t, "the call's body on control", func() bool {
		var c int
		c, body = x.get("/api/v0/turns/" + st.Turn + "/calls/" + exchange)
		return c == 200
	})
	if strings.Contains(string(body), fakeSubscription) {
		t.Fatalf("control's copy of the call holds the tool's own token: %s", body)
	}
	if !strings.Contains(string(body), "the login is [hidden] here") {
		t.Fatalf("control's copy of the call: %s", body)
	}
	var c struct {
		Reply *struct {
			JSON json.RawMessage `json:"json"`
		} `json:"reply"`
	}
	waitFor(t, "the call's reply on control", func() bool {
		_, body = x.get("/api/v0/turns/" + st.Turn + "/calls/" + exchange)
		return json.Unmarshal(body, &c) == nil && c.Reply != nil && strings.Contains(string(c.Reply.JSON), `"hi"`)
	})
}

// A plan call too big for one record batch, whose text is full of <, & and >,
// reaches control whole and byte for byte (Codex t_640640cb3ee6ed63, two P2s):
// its pieces go base64, so encoding/json neither escapes them (six times the
// size, past the protocol's body limit) nor changes their hashes, and the call
// goes in parts, its pieces ahead of it, then the call naming them by hash.
func TestXProcLargePlanCallReachesControl(t *testing.T) {
	t.Parallel()
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, claudeReply)
	}))
	defer vendor.Close()
	const fill = 700 << 10 // each message; together past MaxRecordBatch in base64
	folder := t.TempDir()
	x := startServerUpstream(t, vendor.URL, "claude")
	x.setAgentEnv("ABTEST_FAKE_FILL="+strconv.Itoa(fill),
		`ABTEST_FAKE_BODY={"model":"claude-x","messages":[{"role":"user","content":"one @FILL@"},{"role":"assistant","content":"two @FILL@"},{"role":"user","content":"three"}]}`)
	x.addRunner("far", folder)
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": fs[0].Ref,
		"machine": fs[0].Machine, "prompt": "hi"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("turn: %d %+v", code, st)
	}
	var exchange string
	waitFor(t, "the call's model.requested on control", func() bool {
		for _, e := range x.events(st.Session) {
			if e.Kind == "model.requested" && e.Exchange != "" {
				exchange = e.Exchange
				return true
			}
		}
		return false
	})
	var call struct {
		Pieces []struct {
			Hash string `json:"hash"`
		} `json:"pieces"`
	}
	waitFor(t, "the large call's body on control", func() bool {
		c, b := x.get("/api/v0/turns/" + st.Turn + "/calls/" + exchange)
		return c == 200 && json.Unmarshal(b, &call) == nil
	})
	want := map[string]bool{}
	for _, m := range []string{`{"role":"user","content":"one ` + strings.Repeat("<&> ", fill/4) + `"}`,
		`{"role":"assistant","content":"two ` + strings.Repeat("<&> ", fill/4) + `"}`} {
		h := sha256.Sum256([]byte(m))
		want[hex.EncodeToString(h[:])] = true
	}
	got := map[string]bool{}
	for _, p := range call.Pieces {
		if want[p.Hash] {
			got[p.Hash] = true
		}
	}
	if len(got) != 2 {
		t.Fatalf("control's copy holds %d of the two large pieces byte for byte: %+v", len(got), call.Pieces)
	}
}

// A plan call whose one message is 2 MiB, past a whole record batch, reaches
// control byte for byte (Codex t_31cb3272acd1d7f6 P2: a single piece too big
// for a batch was left out, and control answered 404). It goes as every piece
// does: in parts, joined on control and checked against its hash.
func TestXProcSingle2MiBPieceReachesControl(t *testing.T) {
	t.Parallel()
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, claudeReply)
	}))
	defer vendor.Close()
	const fill = 2 << 20
	folder := t.TempDir()
	x := startServerUpstream(t, vendor.URL, "claude")
	x.setAgentEnv("ABTEST_FAKE_FILL="+strconv.Itoa(fill),
		`ABTEST_FAKE_BODY={"model":"claude-x","messages":[{"role":"user","content":"one @FILL@"}]}`)
	x.addRunner("far", folder)
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": fs[0].Ref,
		"machine": fs[0].Machine, "prompt": "hi"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("turn: %d %+v", code, st)
	}
	var exchange string
	waitFor(t, "the call's model.requested on control", func() bool {
		for _, e := range x.events(st.Session) {
			if e.Kind == "model.requested" && e.Exchange != "" {
				exchange = e.Exchange
				return true
			}
		}
		return false
	})
	var call struct {
		Pieces []struct {
			Hash string `json:"hash"`
		} `json:"pieces"`
	}
	waitFor(t, "the 2 MiB call's body on control", func() bool {
		c, b := x.get("/api/v0/turns/" + st.Turn + "/calls/" + exchange)
		return c == 200 && json.Unmarshal(b, &call) == nil
	})
	h := sha256.Sum256([]byte(`{"role":"user","content":"one ` + strings.Repeat("<&> ", fill/4) + `"}`))
	if len(call.Pieces) != 1 || call.Pieces[0].Hash != hex.EncodeToString(h[:]) {
		t.Fatalf("control's copy of the 2 MiB piece: %+v", call.Pieces)
	}
}

// A plan call of 20,000 short messages reaches control whole (Codex
// t_a95d6b80727ee643 P2: its pieces went, but the call listing them was one
// entry past a whole batch, so it never went, and control answered 404). The
// request is a piece like any other, its list of pieces with it.
func TestXProc20000MessageCallReachesControl(t *testing.T) {
	t.Parallel()
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, claudeReply)
	}))
	defer vendor.Close()
	const many = 20000
	folder := t.TempDir()
	x := startServerUpstream(t, vendor.URL, "claude")
	x.setAgentEnv("ABTEST_FAKE_MANY="+strconv.Itoa(many),
		`ABTEST_FAKE_BODY={"model":"claude-x","messages":[@MANY@]}`)
	x.addRunner("far", folder)
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": fs[0].Ref,
		"machine": fs[0].Machine, "prompt": "hi"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("turn: %d %+v", code, st)
	}
	var exchange string
	waitFor(t, "the call's model.requested on control", func() bool {
		for _, e := range x.events(st.Session) {
			if e.Kind == "model.requested" && e.Exchange != "" {
				exchange = e.Exchange
				return true
			}
		}
		return false
	})
	var call struct {
		Pieces []struct {
			Hash string `json:"hash"`
		} `json:"pieces"`
	}
	waitFor(t, "the 20,000-message call's body on control", func() bool {
		c, b := x.get("/api/v0/turns/" + st.Turn + "/calls/" + exchange)
		return c == 200 && json.Unmarshal(b, &call) == nil
	})
	if len(call.Pieces) != many {
		t.Fatalf("control's copy holds %d pieces, want %d", len(call.Pieces), many)
	}
}
