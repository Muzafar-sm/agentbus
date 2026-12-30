//go:build integration

package main

// Scopes slice 1 across real processes (his call, 2026-12-10): every actor
// has a key and every key a policy; both of a turn's limits, the wall its
// runner builds and what its token may do on control, come from its policy
// through one function; revoking a key stops its tree; and ask_agent
// continues a session of its key's with one message, the person's path.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/queue"
)

// saveAgentOf saves an agent on control and answers its id: as how says, "direct"
// with no box, as the upgrade leaves a Direct agent, or "boxed", in the box and
// on a key that forbids permissions and applies.
func saveAgentOf(t *testing.T, x *xproc, name, how string) string {
	t.Helper()
	body := map[string]any{"mode": "direct", "name": name, "harness": "claude", "access": "subscription"}
	if how == "boxed" {
		body["policy"] = map[string]any{"forbid": []map[string]string{{"action": "permissions"}, {"action": "applyWorkspace"}}}
	} else {
		body["box"] = "none"
	}
	code, raw := x.post("/api/v0/agents", body)
	var a struct{ ID string }
	if code != 201 || json.Unmarshal(raw, &a) != nil || a.ID == "" {
		t.Fatalf("save agent %s: %d %s", name, code, raw)
	}
	return a.ID
}

// boxedAgent saves body as an agent that works in the box, and answers its id.
func boxedAgent(t *testing.T, x *xproc, body map[string]any) string {
	t.Helper()
	body["mode"] = "direct"
	code, raw := x.post("/api/v0/agents", body)
	var a struct{ ID string }
	if code != 201 || json.Unmarshal(raw, &a) != nil || a.ID == "" {
		t.Fatalf("save agent %v: %d %s", body, code, raw)
	}
	return a.ID
}

// doAs sends method path with body (nil for none) and bearer tok.
func doAs(t *testing.T, x *xproc, tok, method, path string, body any) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, x.base+path, rd)
	req.Header.Set("Authorization", "Bearer "+tok)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

// sessionIn makes a workspace on folder f and a session in it, with the main
// token, and answers the session and the workspace.
func sessionIn(t *testing.T, x *xproc, f xFolder) (session, workspace string) {
	t.Helper()
	var ws struct {
		Workspace string `json:"workspace"`
	}
	ws.Workspace = x.directWorkspace(f)
	code, sb := x.post("/api/v0/sessions", map[string]any{"workspace": ws.Workspace})
	var sc struct {
		Session string `json:"session"`
	}
	if code != 201 || json.Unmarshal(sb, &sc) != nil {
		t.Fatalf("a session: %d %s", code, sb)
	}
	return sc.Session, ws.Workspace
}

// startAs starts a turn of agent in session with bearer tok.
func startAs(t *testing.T, x *xproc, tok, session, agent, prompt string) turnStart {
	t.Helper()
	code, raw := doAs(t, x, tok, "POST", "/api/v0/turns", map[string]any{"session": session, "agent": agent, "prompt": prompt})
	var st turnStart
	if code/100 != 2 || json.Unmarshal(raw, &st) != nil || st.Turn == "" {
		t.Fatalf("turn %s: %d %s", prompt, code, raw)
	}
	return st
}

// mcpTool calls tool with args over control's tool server with bearer tok,
// as an agent's tool server client does, and answers whether the tool
// refused and its text.
func mcpTool(t *testing.T, x *xproc, tok, tool string, args map[string]any) (bool, string) {
	t.Helper()
	code, raw := doAs(t, x, tok, "POST", "/api/v0/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args}})
	return mcpReply(t, code, raw)
}

func mcpReply(t *testing.T, code int, raw []byte) (bool, string) {
	t.Helper()
	var reply struct {
		Result struct {
			IsError bool                    `json:"isError"`
			Content []struct{ Text string } `json:"content"`
		} `json:"result"`
	}
	if code != 200 || json.Unmarshal(raw, &reply) != nil || len(reply.Result.Content) != 1 {
		t.Fatalf("tools/call: %d %s", code, raw)
	}
	return reply.Result.IsError, reply.Result.Content[0].Text
}

// askedTurn reads an ask_agent result.
func askedTurn(t *testing.T, text string) turnStart {
	t.Helper()
	var st turnStart
	if err := json.Unmarshal([]byte(text), &st); err != nil || st.Turn == "" || st.Session == "" {
		t.Fatalf("ask_agent's result: %s", text)
	}
	return st
}

// countSessions is how many sessions control lists.
func countSessions(t *testing.T, x *xproc) int {
	t.Helper()
	code, raw := x.get("/api/v0/sessions?limit=100")
	var l struct {
		Sessions []struct{ ID string } `json:"sessions"`
	}
	if code != 200 || json.Unmarshal(raw, &l) != nil {
		t.Fatalf("the sessions: %d %s", code, raw)
	}
	return len(l.Sessions)
}

// readOut waits for a fake step's out file ("<status> <body>") and splits it.
func readOut(t *testing.T, path string) (string, []byte) {
	t.Helper()
	var b []byte
	waitFor(t, "the step's out file "+filepath.Base(path), func() bool {
		var err error
		b, err = os.ReadFile(path)
		return err == nil && len(b) > 0
	})
	status, body, _ := strings.Cut(string(b), " ")
	return status, []byte(body)
}

// A Direct agent as the upgrade leaves it (box: none), and a Copy one. The Direct
// turn acts with its agent's key, which narrows nothing: it saves an agent and
// makes a key below its own, and runs with no wall. The boxed turn may do
// neither, since its key takes permissions away, and runs in the wall the runner, a process of
// its own, built.
func TestXProcPolicyGivesTheWallAndTheGrant(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out := func(n string) string { return filepath.Join(dir, n) }
	steps := map[string]any{}
	for _, m := range []string{"direct", "boxed"} {
		steps[m] = []map[string]any{
			{"post": `/api/v0/agents {"name":"made by ` + m + `","harness":"claude","access":"subscription","mode":"direct"}`, "out": out(m + ".agent")},
			{"post": `/api/v0/keys {"name":"made by ` + m + `"}`, "out": out(m + ".key")},
		}
	}
	raw, _ := json.Marshal(steps)
	x := startServerEnv(t, nil, "claude")
	x.setAgentEnv("ABTEST_FAKE_STEPS="+string(raw), `ABTEST_FAKE_STDOUT={"type":"result","session_id":"policy","result":"done"}`)
	x.addRunner("far", t.TempDir())
	f := x.folders()[0]
	agents := map[string]string{"direct": saveAgentOf(t, x, "Lead", "direct"), "boxed": saveAgentOf(t, x, "Builder", "boxed")}
	turns := map[string]string{}
	for _, mode := range []string{"direct", "boxed"} {
		session, _ := sessionIn(t, x, f)
		st := startAs(t, x, x.tok, session, agents[mode], mode)
		turns[mode] = st.Turn
		waitFor(t, "the "+mode+" turn ended", func() bool { return x.turnState(st.Turn) == queue.TurnCompleted })
		want := "201"
		if mode == "boxed" {
			want = "403"
		}
		for _, what := range []string{"agent", "key"} {
			if status, body := readOut(t, out(mode+"."+what)); status != want {
				t.Errorf("the %s turn's %s: %s %s, want %s", mode, what, status, body, want)
			}
		}
		code, ev := x.get("/api/v0/sessions/" + session + "/events")
		wall := `"wall":{"level":"direct"}`
		if mode == "boxed" {
			wall = `"wall":{"level":"copy","engine":"srt"`
		}
		if code != 200 || !strings.Contains(string(ev), wall) {
			t.Errorf("the %s turn's start does not record %s: %d %s", mode, wall, code, ev)
		}
	}
	code, kb := x.get("/api/v0/keys")
	var keys struct {
		Keys []queue.Key `json:"keys"`
	}
	if code != 200 || json.Unmarshal(kb, &keys) != nil {
		t.Fatalf("the keys: %d %s", code, kb)
	}
	found, agentKeys := false, map[string]bool{}
	for _, k := range keys.Keys {
		agentKeys[k.ID] = k.Agent != ""
	}
	for _, k := range keys.Keys {
		switch k.Name {
		case "made by direct":
			found = true
			if k.Policy == nil || k.ByTurn != turns["direct"] || !agentKeys[k.MadeBy] {
				t.Errorf("the Direct turn's key: %+v, want a policy, made by its agent's key for %s", k, turns["direct"])
			}
		case "made by boxed":
			t.Errorf("the boxed turn made a key: %+v", k)
		}
	}
	if !found {
		t.Errorf("no key made by the Direct turn: %s", kb)
	}
	if _, ab := x.get("/api/v0/agents"); !strings.Contains(string(ab), `"made by direct"`) || strings.Contains(string(ab), `"made by boxed"`) {
		t.Errorf("the saved agents: %s, want the Direct turn's alone", ab)
	}
}

// agentKeyOf is the id of agent's own key, as the list of keys names it.
func agentKeyOf(t *testing.T, x *xproc, agent string) string {
	t.Helper()
	_, raw := x.get("/api/v0/keys")
	var l struct{ Keys []queue.Key }
	if err := json.Unmarshal(raw, &l); err != nil {
		t.Fatal(err)
	}
	for _, k := range l.Keys {
		if string(k.Agent) == agent {
			return k.ID
		}
	}
	t.Fatalf("no key of agent %s in the list", agent)
	return ""
}

// A revoke marks a key and stops no running turn, with the
// turns run by a runner, a process of its own. The person's key K starts a
// Direct turn, and a second turn that waits behind it. K is revoked: K is
// refused from its next use. The running turn finishes, but makes no agent and asks for
// nothing after the revoke, and the waiting turn never starts, though both agents' keys
// work. The key the turn made before is
// below its agent's key, so it works until that agent is removed. That ends a
// waiting turn of the agent, and says why, naming no key, while its running one finishes.
func TestXProcRevokedKeysTurnsFinish(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out := func(n string) string { return filepath.Join(dir, n) }
	gate, gate2 := out("gate"), out("gate2")
	a, b := realTemp(t), realTemp(t)
	x := startServerEnv(t, nil, "claude")
	lead, second := saveAgentOf(t, x, "Lead", "direct"), saveAgentOf(t, x, "Second", "direct")
	ask, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "ask_agent", "arguments": map[string]any{"agent": second, "prompt": "asked", "report": "none"}}})
	steps := map[string]any{
		"root": []map[string]any{
			{"post": `/api/v0/keys {"name":"below"}`, "out": out("below")},
			{"wait": gate},
			{"post": `/api/v0/agents {"name":"made late","harness":"claude","access":"subscription","mode":"direct"}`, "out": out("own")},
			{"post": "/api/v0/mcp " + string(ask), "out": out("ask")},
		},
		"waits for root": []map[string]any{{"post": `/api/v0/keys {"name":"ran"}`, "out": out("ran")}},
		"by below": []map[string]any{
			{"wait": gate2},
			{"post": `/api/v0/agents {"name":"too late","harness":"claude","access":"subscription","mode":"direct"}`, "out": out("late")},
		},
		"waits for below": []map[string]any{{"post": `/api/v0/keys {"name":"never too"}`, "out": out("never2")}},
	}
	raw, _ := json.Marshal(steps)
	x.setAgentEnv("ABTEST_FAKE_STEPS="+string(raw), `ABTEST_FAKE_STDOUT={"type":"result","session_id":"tree","result":"done"}`)
	x.addRunner("far", a, b)
	x.waitFolders(2)
	by := map[string]xFolder{}
	for _, f := range x.folders() {
		by[f.Ref] = f
	}
	code, kb := x.post("/api/v0/keys", map[string]any{"name": "K"})
	var k struct{ ID, Key string }
	if code != 201 || json.Unmarshal(kb, &k) != nil {
		t.Fatalf("make K: %d", code)
	}
	// beside is another session of ws, so its turn waits in ws's lane.
	beside := func(ws string) string {
		t.Helper()
		code, raw := x.post("/api/v0/sessions", map[string]any{"workspace": ws})
		var s struct{ Session string }
		if code != 201 || json.Unmarshal(raw, &s) != nil || s.Session == "" {
			t.Fatalf("a session beside: %d %s", code, raw)
		}
		return s.Session
	}
	working := func(st turnStart) {
		t.Helper()
		waitFor(t, "turn "+st.Turn+" working", func() bool { return x.turnState(st.Turn) == queue.TurnWorking })
	}
	ended := func(name string, st turnStart, want string) {
		t.Helper()
		waitFor(t, "the "+name+" turn ended", func() bool {
			s := x.turnState(st.Turn)
			return s == queue.TurnCompleted || s == queue.TurnCanceled || s == queue.TurnFailed
		})
		if s := x.turnState(st.Turn); s != want {
			t.Errorf("the %s turn: %s, want %s", name, s, want)
		}
	}
	// saysWhy says turn st's record says that a key ended it, and not which.
	saysWhy := func(name string, st turnStart, key string) {
		t.Helper()
		waitFor(t, "the "+name+" turn's end in the record", func() bool {
			_, raw := x.get("/api/v0/turns/" + st.Turn)
			var v struct{ Turn struct{ Error string } }
			if json.Unmarshal(raw, &v) == nil && strings.Contains(v.Turn.Error, key) {
				t.Errorf("the %s turn's error names the key: %s", name, v.Turn.Error)
			}
			return strings.Contains(v.Turn.Error, "a key this needs has ended")
		})
	}

	rootSession, rootWS := sessionIn(t, x, by[folders.Ref(a)])
	root := startAs(t, x, k.Key, rootSession, lead, "root")
	status, below := readOut(t, out("below"))
	var k2 struct{ ID, Key string }
	if status != "201" || json.Unmarshal(below, &k2) != nil || k2.Key == "" {
		t.Fatalf("the key the root turn made: %s", status)
	}
	working(root)
	waiting := startAs(t, x, k.Key, beside(rootWS), second, "waits for root")

	if code, raw := x.do("DELETE", "/api/v0/keys/"+k.ID, nil); code != http.StatusNoContent {
		t.Fatalf("revoke K: %d %s", code, raw)
	}
	if code, _ := doAs(t, x, k.Key, "GET", "/api/v0/sessions", nil); code != http.StatusUnauthorized {
		t.Errorf("K after the revoke: %d, want 401", code)
	}
	if code, _ := doAs(t, x, k2.Key, "GET", "/api/v0/sessions", nil); code != http.StatusOK {
		t.Errorf("the key the turn made, below its agent's: %d, want 200", code)
	}
	if s := x.turnState(root.Turn); s != queue.TurnWorking {
		t.Errorf("the running turn after the revoke: %s, want still working", s)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if status, raw := readOut(t, out("own")); status != "403" {
		t.Errorf("an agent the running turn makes after the revoke: %s %s, want 403", status, raw)
	}
	status, askRaw := readOut(t, out("ask"))
	if refused, text := mcpReply(t, http.StatusOK, askRaw); status != "200" || !refused {
		t.Errorf("the running turn's ask after the revoke: %s %s, want it refused", status, text)
	}
	ended("running", root, queue.TurnCompleted)
	ended("waiting", waiting, queue.TurnCanceled)
	saysWhy("waiting", waiting, k.ID)
	if _, err := os.Stat(out("ran")); err == nil {
		t.Error("the waiting turn ran")
	}

	// The same for the end of an agent's own key, by its removal.
	belowSession, belowWS := sessionIn(t, x, by[folders.Ref(b)])
	byBelow := startAs(t, x, x.tok, belowSession, lead, "by below")
	working(byBelow)
	queued := startAs(t, x, x.tok, beside(belowWS), lead, "waits for below")
	leadKey := agentKeyOf(t, x, lead)
	if code, raw := x.do("DELETE", "/api/v0/agents/"+lead, nil); code != http.StatusNoContent {
		t.Fatalf("remove the agent: %d %s", code, raw)
	}
	if code, _ := doAs(t, x, k2.Key, "GET", "/api/v0/sessions", nil); code != http.StatusUnauthorized {
		t.Errorf("the key the agent's turn made, after its removal: %d, want 401", code)
	}
	if code, raw := doAs(t, x, x.tok, "POST", "/api/v0/turns", map[string]any{"session": belowSession, "prompt": "more"}); code != http.StatusForbidden {
		t.Errorf("a new turn of the removed agent: %d %s, want 403", code, raw)
	}
	if err := os.WriteFile(gate2, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// It runs on, and makes no agent below a key that ended.
	if status, raw := readOut(t, out("late")); status != "403" {
		t.Errorf("an agent made by the removed agent's running turn: %s %s, want 403", status, raw)
	}
	ended("removed agent's running", byBelow, queue.TurnCompleted)
	ended("removed agent's waiting", queued, queue.TurnCanceled)
	saysWhy("removed agent's waiting", queued, leadKey)
	if _, err := os.Stat(out("never2")); err == nil {
		t.Error("the removed agent's waiting turn ran")
	}
}

// ask_agent continues a session that belongs to the asker's key with one message (his
// call, 2026-12-10), the path of the person's messages and steers. To an
// idle child it is the next turn, in the same copy with the first turn's
// files. To a busy child it steers into the running turn, and no second
// turn runs. One that does not, here the person's own other
// session, is refused.
func TestXProcAskAgentContinuesASession(t *testing.T) {
	t.Parallel()
	c := noteXCases()[0] // anthropic: the busy child's model calls claim the steer
	dir := t.TempDir()
	report, gate, stop, files := filepath.Join(dir, "report"), filepath.Join(dir, "gate"), filepath.Join(dir, "stop"), filepath.Join(dir, "files")
	var mu sync.Mutex
	var calls []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || len(b) == 0 {
			return
		}
		mu.Lock()
		calls = append(calls, string(b))
		mu.Unlock()
		if strings.Contains(string(b), steerX) {
			os.WriteFile(stop, []byte("seen"), 0o600)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, c.reply)
	}))
	t.Cleanup(upstream.Close)
	inLoop := func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, b := range calls {
			if strings.Contains(b, `"tool_use_id":"t1"`) {
				return true
			}
		}
		return false
	}
	steps, _ := json.Marshal(map[string]any{
		"first":  []map[string]any{{"write": "one.txt=from the first turn"}},
		"second": []map[string]any{{"files": files}},
	})
	x := startServerEnv(t, []string{c.upstreamVar + "=" + upstream.URL}, c.harness)
	x.setAgentEnv("ABTEST_FAKE_OUT="+report, "ABTEST_FAKE_WAIT="+gate, "ABTEST_FAKE_WAIT_PROMPT=root",
		c.firstVar+"="+c.first, c.afterVar+"=["+c.step1+","+c.step2+"]",
		"ABTEST_FAKE_AFTER_UNTIL="+stop, "ABTEST_FAKE_AFTER_PROMPT=one", "ABTEST_FAKE_STEPS="+string(steps))
	x.addRunner("far", t.TempDir())
	f := x.folders()[0]
	lead, builder := saveAgentOf(t, x, "Lead", "direct"), saveAgentOf(t, x, "Builder", "boxed")
	rootSession, rootWorkspace := sessionIn(t, x, f)
	startAs(t, x, x.tok, rootSession, lead, "root")
	var rep fakeReport
	waitFor(t, "the root turn's token", func() bool {
		raw, err := os.ReadFile(report)
		return err == nil && json.Unmarshal(raw, &rep) == nil && rep.ToolsToken != ""
	})
	rootTok := rep.ToolsToken
	lastText := ""
	ask := func(args map[string]any) turnStart {
		t.Helper()
		refused, text := mcpTool(t, x, rootTok, "ask_agent", args)
		lastText = text
		if refused {
			t.Fatalf("ask_agent %v: %s", args, text)
		}
		return askedTurn(t, text)
	}

	// An idle child: the second ask is its next turn, in its copy.
	first := ask(map[string]any{"agent": builder, "prompt": "first", "report": "none"})
	waitFor(t, "the first turn ended", func() bool { return x.turnState(first.Turn) == queue.TurnCompleted })
	before := countSessions(t, x)
	second := ask(map[string]any{"agent": builder, "prompt": "second", "session": first.Session})
	if n := countSessions(t, x); n != before {
		t.Fatalf("the continued ask opened %d sessions, want none", n-before)
	}
	if second.Session != first.Session {
		t.Fatalf("the continued ask ran in session %s, want %s", second.Session, first.Session)
	}
	waitFor(t, "the second turn ended", func() bool { return x.turnState(second.Turn) == queue.TurnCompleted })
	var seen map[string]string
	if raw, err := os.ReadFile(files); err != nil || json.Unmarshal(raw, &seen) != nil || seen["one.txt"] != "from the first turn" {
		t.Fatalf("the second turn's folder: %s (%v), want the first turn's one.txt", raw, err)
	}

	// A busy child: the message steers into its running turn.
	busy := ask(map[string]any{"agent": builder, "prompt": "one", "report": "none"})
	waitFor(t, "the busy turn's tool loop", inLoop)
	// The busy child may not send work to its sibling's session: the first
	// child's, which the root opened, does not belong to its agent's key.
	waitFor(t, "the busy turn's token", func() bool {
		raw, err := os.ReadFile(report)
		return err == nil && json.Unmarshal(raw, &rep) == nil && len(rep.Args) > 0 && rep.Args[len(rep.Args)-1] == "one"
	})
	if refused, text := mcpTool(t, x, rep.ToolsToken, "ask_agent", map[string]any{"agent": builder, "prompt": "x", "session": first.Session}); !refused ||
		!strings.Contains(text, "sessions that belong to its agent's key") {
		t.Fatalf("an ask into a sibling's session: refused %v, %s", refused, text)
	}
	steer := ask(map[string]any{"agent": builder, "prompt": steerX, "session": busy.Session})
	if !strings.Contains(lastText, `"steer":"offered"`) || !strings.Contains(lastText, `"state":"pending"`) {
		t.Fatalf("the continued ask to a busy session: %s, want steer offered, state pending", lastText)
	}
	waitFor(t, "the busy turn ended", func() bool { return x.turnState(busy.Turn) == queue.TurnCompleted })
	var m struct {
		State       string `json:"state"`
		DeliveredTo string `json:"delivered_to"`
	}
	waitFor(t, "the steer delivered", func() bool {
		code, raw := x.get("/api/v0/sessions/" + busy.Session + "/messages/" + steer.Message)
		return code == 200 && json.Unmarshal(raw, &m) == nil && m.State != queue.MessagePending
	})
	if m.State != queue.MessageDelivered || m.DeliveredTo != busy.Turn {
		t.Fatalf("the steer: %+v, want delivered to %s", m, busy.Turn)
	}
	code, raw := x.get("/api/v0/turns?session=" + busy.Session)
	var list struct {
		Turns []struct {
			ID string `json:"id"`
		} `json:"turns"`
	}
	if code != 200 || json.Unmarshal(raw, &list) != nil || len(list.Turns) != 1 || list.Turns[0].ID != busy.Turn {
		t.Fatalf("the busy session's turns: %d %s, want the one", code, raw)
	}

	// Not its key's: the person's own other session.
	code, sb := x.post("/api/v0/sessions", map[string]any{"workspace": rootWorkspace})
	var other struct {
		Session string `json:"session"`
	}
	if code != 201 || json.Unmarshal(sb, &other) != nil {
		t.Fatalf("the person's other session: %d %s", code, sb)
	}
	if refused, text := mcpTool(t, x, rootTok, "ask_agent", map[string]any{"agent": lead, "prompt": "x", "session": other.Session}); !refused ||
		!strings.Contains(text, "sessions that belong to its agent's key") {
		t.Fatalf("an ask into the person's session: refused %v, %s", refused, text)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}
