//go:build integration

package main

// agentbus up runs a plan turn on its tool's own login, as a runner of a
// server does (0.6.11): its gateway sends the call to the vendor with the
// tool's own token and records it, and the session runs in the person's
// real home. A turn on a key gets control's stand-in, and the relay or up's
// gateway puts the key on its recorded calls only. Every credential here is
// fake.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"net/url"
	"time"

	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
)

func TestUpPlanTurnOnItsOwnLogin(t *testing.T) {
	t.Parallel()
	vendor := newFakeVendor(t)
	home := t.TempDir()
	svc := runServiceWith(t, home, nil, 0, vendor.URL, true)
	tok := readToken(t, home)
	ownEnv(t).Setenv("ABTEST_FAKE_EXIT", "0")
	report := filepath.Join(t.TempDir(), "report")
	ownEnv(t).Setenv("ABTEST_FAKE_OUT", report)
	ownEnv(t).Setenv("ABTEST_FAKE_CALL", "1")

	// The vendor gets the tool's own token, the agent no stand-in, and the
	// session the real home (the personal runner).
	code, out, raw := postRun(t, svc, tok, map[string]any{"agent": "claude", "folder": t.TempDir(), "prompt": "hi"})
	if code != http.StatusAccepted {
		t.Fatalf("turn: %d %s", code, raw)
	}
	session := out["session"].(string)
	waitClosed(t, svc.store, session)
	if got := vendor.seen(); len(got) != 1 || got[0] != "/v1/messages Bearer "+fakeSubscription {
		t.Fatalf("the vendor saw %v", got)
	}
	b, _ := os.ReadFile(report)
	if strings.Contains(string(b), jobs.StandInPrefix) {
		t.Fatal("the agent of a plan turn got a stand-in")
	}
	env := settingsEnvOf(t, report)
	if want := ownEnv(t).Getenv("HOME"); env["HOME"] != want {
		t.Fatalf("the agent's HOME %q, want the real home %q", env["HOME"], want)
	}

	// One record: the call is stored once, by up's runner's gateway.
	var requested, responded int
	for _, e := range storedEvents(t, svc.store) {
		if e.Session != session {
			continue
		}
		switch e.Kind {
		case "model.requested":
			requested++
		case "model.responded":
			responded++
		}
	}
	if requested != 1 || responded != 1 {
		t.Fatalf("stored %d model.requested and %d model.responded, want one each", requested, responded)
	}
}

// upKeyTurn starts agentbus up with claude's Anthropic API key set in
// Settings and its vendor at vendor, and a turn of a claude agent on that
// key that waits until release is written. It answers the service, the
// turn's session and turn, the agent's stand-in, and the release file.
func upKeyTurn(t *testing.T, vendor *fakeVendor) (svc *service, session, turn, standIn, release string) {
	t.Helper()
	home := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ownEnv(t).Setenv("ABTEST_FAKE_AGENT", "1")
	ownEnv(t).Setenv("CODEX_HOME", t.TempDir())
	ownEnv(t).Setenv("ANTHROPIC_BASE_URL", "")
	loginFake(t)
	svc, err = startT(t, config{listen: "127.0.0.1:0", home: home, upstream: mustURL("http://127.0.0.1:1"),
		chatgpt: mustURL("http://127.0.0.1:1"), apiKeys: map[string]*url.URL{"claude": mustURL(vendor.URL)}, logf: t.Logf,
		lookPath: func(string) (string, error) { return self, nil }, noReplay: true,
		heartbeat: 100 * time.Millisecond, turnWait: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.stop)
	tok := readToken(t, home)
	if code, _ := putSecret(t, svc, tok, "model/anthropic", upKey); code != http.StatusOK {
		t.Fatalf("set the key: %d", code)
	}
	code, ag := sendAPI(t, svc, tok, "POST", "/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "claude on its key", "harness": "claude", "access": "api"})
	if code != http.StatusCreated {
		t.Fatalf("agent: %d %v", code, ag)
	}
	report := filepath.Join(t.TempDir(), "report")
	release = filepath.Join(t.TempDir(), "release")
	ownEnv(t).Setenv("ABTEST_FAKE_OUT", report)
	ownEnv(t).Setenv("ABTEST_FAKE_WAIT", release)
	ownEnv(t).Setenv("ABTEST_FAKE_EXIT", "0")
	code, out, raw := postRun(t, svc, tok, map[string]any{"agent": ag["id"], "folder": t.TempDir(), "prompt": "hi"})
	if code != http.StatusAccepted {
		t.Fatalf("turn: %d %s", code, raw)
	}
	session, turn = out["session"].(string), out["turn"].(string)
	waitFor(t, "the running turn's report", func() bool { _, err := os.Stat(report); return err == nil })
	standIn = settingsEnvOf(t, report)["ANTHROPIC_AUTH_TOKEN"]
	if !strings.HasPrefix(standIn, jobs.StandInPrefix) {
		t.Fatalf("the agent's stand-in: %q", standIn)
	}
	return svc, session, turn, standIn, release
}

// upKey is upKeyTurn's Anthropic API key. Fake.
const upKey = "sk-ant-api03-fake-signin-key-0000111122223333"

// keyed is how the fake vendor sees a call that carried upKey.
const keyed = "/v1/messages " + upKey + "|"

// agentbus up is control for other runners too: a plan turn's calls on
// another runner go from that runner's gateway to the vendor on its own
// login and reach up's record once, and so do the calls of up's own runner.
func TestUpRecordsEveryRunnersCallsOnce(t *testing.T) {
	t.Parallel()
	vendor := newFakeVendor(t)
	home := t.TempDir()
	up := runServiceWith(t, home, nil, 0, vendor.URL, true)
	tok := readToken(t, home)
	ownEnv(t).Setenv("ABTEST_FAKE_EXIT", "0")
	ownEnv(t).Setenv("ABTEST_FAKE_OUT", filepath.Join(t.TempDir(), "report"))
	ownEnv(t).Setenv("ABTEST_FAKE_CALL", "1")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	folder, runnerHome := t.TempDir(), t.TempDir()
	fr, err := runnerFolders(runnerHome)
	if err != nil {
		t.Fatal(err)
	}
	ref, machine := folders.Ref(folder), fr.Machine()
	// The machine joins up's control the one way there is: signed in and
	// approved.
	signInRunner(t, "http://"+up.addr, tok, runnerHome, "far")
	// Its plan turn goes from its own gateway to the vendor, on its own
	// login, so its machine is pointed at the fake vendor too.
	far, err := startT(t, config{mode: modeRunner, listen: "127.0.0.1:0", home: stateOf(runnerHome), work: workOf(runnerHome), upstream: mustURL(vendor.URL),
		chatgpt: mustURL("http://127.0.0.1:1"), openrouter: mustURL("http://127.0.0.1:1"), logf: t.Logf, noReplay: true,
		lookPath: func(string) (string, error) { return self, nil }, getenv: ownEnv(t).Getenv,
		server: "http://" + up.addr, runnerName: "far", folders: []string{folder}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(far.stop)

	calls := func(session string) (requested int) {
		for _, e := range storedEvents(t, up.store) {
			if e.Session == session && e.Kind == "model.requested" {
				requested++
			}
		}
		return requested
	}
	// The other runner's turn.
	j := waitJob(t, up, tok, queueTurn(t, up, tok, map[string]any{"agent": "claude", "folder_ref": ref, "machine": machine, "prompt": "hello"}).ID)
	if j.State != queue.Finished {
		t.Fatalf("the far runner's job %s %s", j.State, j.Result)
	}
	waitFor(t, "the far runner's call in up's record", func() bool { return calls(j.Session) >= 1 })
	// up's own runner's turn. Two machines are online, so a typed folder
	// names its machine: up's, the one that is not far's. up has no machine
	// of its own on control; its built-in runner reports one, like far.
	var list struct {
		Runners []struct {
			Machine string `json:"machine"`
		} `json:"runners"`
	}
	if code, raw := getAPI(t, up, tok, "/api/v0/runners"); code != http.StatusOK || json.Unmarshal([]byte(raw), &list) != nil {
		t.Fatalf("GET /api/v0/runners: %d %s", code, raw)
	}
	own := ""
	for _, r := range list.Runners {
		if r.Machine != "" && r.Machine != machine {
			own = r.Machine
		}
	}
	if own == "" {
		t.Fatalf("no machine of up's own runner in %+v", list)
	}
	code, out, raw := postRun(t, up, tok, map[string]any{"agent": "claude", "folder": t.TempDir(), "machine": own, "prompt": "hi"})
	if code != http.StatusAccepted {
		t.Fatalf("turn: %d %s", code, raw)
	}
	ownSession := out["session"].(string)
	waitClosed(t, up.store, ownSession)
	if got := vendor.seen(); len(got) != 2 || got[0] != "/v1/messages Bearer "+fakeSubscription || got[1] != got[0] {
		t.Fatalf("the vendor saw %v", got)
	}
	if far, mine := calls(j.Session), calls(ownSession); far != 1 || mine != 1 {
		t.Fatalf("up's record holds %d of the far runner's calls and %d of its own runner's, want one each", far, mine)
	}
}

// Every turn names its agent, read as it is when the turn is asked for,
// and the tool and its credential both come from that one answer (his rule,
// 2026-11-12):
//   - a next turn that names a removed agent is refused, and says so, for a
//     subscription agent and an OpenRouter one alike (rounds 2 and 3);
//   - a next turn that names an agent edited since runs on it as it is now,
//     its tool and its credential agreeing (round 3: an edit from claude to
//     codex left the old claude session's call refused, 403).
func TestUpEveryTurnNamesItsAgent(t *testing.T) {
	t.Parallel()
	vendor := newFakeVendor(t)
	chat := newFakeVendor(t)
	home := t.TempDir()
	svc := runServiceVendors(t, home, ownEnv(t).Getenv, 0, vendor.URL, chat.URL, true)
	tok := readToken(t, home)
	// A fake OpenRouter key; no turn here calls OpenRouter.
	if code, _ := putSecret(t, svc, tok, "model/openrouter", "sk-or-v1-FAKEupsignin0000111122"); code != http.StatusOK {
		t.Fatalf("set the key: %d", code)
	}
	ownEnv(t).Setenv("ABTEST_FAKE_OUT", filepath.Join(t.TempDir(), "report"))
	save := func(fields map[string]any) string {
		code, ag := sendAPI(t, svc, tok, "POST", "/api/v0/agents", fields)
		if code != http.StatusCreated {
			t.Fatalf("agent: %d %v", code, ag)
		}
		return ag["id"].(string)
	}
	claudeResult := `{"type":"result","subtype":"success","result":"one","session_id":"fake-resume-1"}` + "\n"

	for _, fields := range []map[string]any{
		{"mode": "direct", "name": "Mine", "harness": "claude", "access": "subscription"},
		{"mode": "direct", "name": "Routed", "harness": "claude", "access": "openrouter", "model": "deepseek/deepseek-v4.1-flash", "key_env": "OPENROUTER_API_KEY"},
	} {
		id := save(fields)
		session, _ := startRun(t, svc, tok, id, claudeResult)
		if code, _ := sendAPI(t, svc, tok, "DELETE", "/api/v0/agents/"+id, nil); code != http.StatusNoContent {
			t.Fatalf("remove: %d", code)
		}
		code, _, raw := postMessage(t, svc, tok, session, map[string]any{"agent": id, "prompt": "two"})
		if code != http.StatusForbidden || !strings.Contains(raw, `To go on, start a new session and ask its agent to continue from session `+session+`.`) {
			t.Fatalf("%s, removed: %d %s", fields["access"], code, raw)
		}
		// A next turn that names no agent runs on the session's, which was
		// removed: it is refused too.
		code, _, raw = postAPI(t, svc, tok, "/api/v0/turns", []byte(`{"session":"`+session+`","prompt":"three"}`))
		if code != http.StatusForbidden || !strings.Contains(raw, `To go on, start a new session and ask its agent to continue from session `+session+`.`) {
			t.Fatalf("%s, no agent: %d %s", fields["access"], code, raw)
		}
	}

	// Edited from claude to codex: the session's next turn runs codex, and
	// control adds codex's sign-in to its call.
	id := save(map[string]any{"mode": "direct", "name": "Edited", "harness": "claude", "access": "subscription"})
	session, _ := startRun(t, svc, tok, id, claudeResult)
	if code, ag := sendAPI(t, svc, tok, "PUT", "/api/v0/agents/"+id, map[string]any{"name": "Edited", "harness": "codex", "access": "subscription"}); code != http.StatusOK {
		t.Fatalf("edit: %d %v", code, ag)
	}
	ownEnv(t).Setenv("ABTEST_FAKE_CODEX_BODY", `{"model":"x","input":[]}`)
	code, out, raw := postMessage(t, svc, tok, session, map[string]any{"agent": id, "prompt": "two"})
	if code != http.StatusAccepted {
		t.Fatalf("edited, next turn: %d %s", code, raw)
	}
	closed := waitClosedN(t, svc, session, 2)
	if c := closed[len(closed)-1]; c.ExitCode == nil || *c.ExitCode != 0 {
		t.Fatalf("the edited agent's turn closed %+v", c)
	}
	if got := chat.seen(); len(got) != 1 || got[0] != "/backend-api/codex/responses Bearer "+fakeSubscription {
		t.Fatalf("chatgpt saw %v", got)
	}
	_ = out
}

// A model the vendor refuses fails the turn with the vendor's own words,
// not the agent's last line of stderr. Seen 2026-11-12 on a 0.5.0 record:
// chatgpt.com answered 400, and model.responded's error held "The
// 'gpt-5.5' model is not supported when using Codex with a ChatGPT
// account." while codex's stderr ended on a WebSocket line.
func TestUpTurnShowsTheVendorsRefusal(t *testing.T) {
	t.Parallel()
	const refusal = "The 'gpt-5.5' model is not supported when using Codex with a ChatGPT account."
	chat := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":{"message":"`+refusal+`"}}`)
	}))
	t.Cleanup(chat.Close)
	home := t.TempDir()
	svc := runServiceVendors(t, home, nil, 0, "http://127.0.0.1:1", chat.URL, true)
	tok := readToken(t, home)
	ownEnv(t).Setenv("ABTEST_FAKE_OUT", filepath.Join(t.TempDir(), "report"))
	ownEnv(t).Setenv("ABTEST_FAKE_CODEX_BODY", `{"model":"gpt-5.5","tools":[{"type":"function","name":"exec","parameters":{"type":"object"}}],"input":[]}`)
	ownEnv(t).Setenv("ABTEST_FAKE_EXIT", "1")
	ownEnv(t).Setenv("ABTEST_FAKE_STDERR", "ERROR codex_api::endpoint: something else went wrong")
	code, ag := sendAPI(t, svc, tok, "POST", "/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "Codex 5.5", "harness": "codex",
		"access": "subscription", "model": "gpt-5.5"})
	if code != http.StatusCreated {
		t.Fatalf("agent: %d %v", code, ag)
	}
	code, out, raw := postRun(t, svc, tok, map[string]any{"agent": ag["id"], "folder": t.TempDir(), "prompt": "hi"})
	if code != http.StatusAccepted {
		t.Fatalf("turn: %d %s", code, raw)
	}
	waitClosed(t, svc.store, out["session"].(string))
	var got struct {
		Turn struct {
			State string
			Error string
		}
	}
	waitFor(t, "the failed turn", func() bool {
		callAPI(t, svc, tok, "GET", "/api/v0/turns/"+out["turn"].(string), nil, &got)
		return got.Turn.State == "failed"
	})
	turn := got.Turn
	if turn.Error != refusal {
		t.Fatalf("the turn's error is %q, want the vendor's %q", turn.Error, refusal)
	}
}

// In agentbus up the agent's gateway gets a key turn's credential in
// control's own process, so no call of up's own runner goes over /relay.
// A turn's stand-in sent straight to /relay while the turn runs is not lost
// from the record: the relay records every call it carries, in up as on a
// server, under the turn the stand-in names (chosen over refusing it: /relay
// serves the runners of other machines in up too).
func TestUpRelayRecordsADirectCall(t *testing.T) {
	t.Parallel()
	vendor := newFakeVendor(t)
	svc, session, _, standIn, release := upKeyTurn(t, vendor)
	req, _ := http.NewRequest("POST", "http://"+svc.addr+jobs.RelayPrefix+"key-claude/v1/messages",
		strings.NewReader(`{"model":"claude-x","messages":[{"role":"user","content":"straight to the relay"}]}`))
	req.Header.Set("Authorization", "Bearer "+standIn)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the direct call: %d", resp.StatusCode)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, svc.store, session)
	if got := vendor.keysSeen(); len(got) != 1 || got[0] != keyed {
		t.Fatalf("the vendor saw %v", got)
	}
	var requested int
	for _, e := range storedEvents(t, svc.store) {
		if e.Session == session && e.Kind == "model.requested" {
			requested++
		}
	}
	if requested != 1 {
		t.Fatalf("up's record holds %d model.requested of the direct call, want 1", requested)
	}
}

// A default agent the person removed is removed: a turn naming its harness
// is refused too, with no way past the saved agents.
func TestUpRemovedDefaultAgentIsRefused(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	keepDefaults(t, home)
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	if code, _ := sendAPI(t, svc, tok, "DELETE", "/api/v0/agents/codex", nil); code != http.StatusNoContent {
		t.Fatalf("remove: %d", code)
	}
	code, _, raw := postRun(t, svc, tok, map[string]any{"agent": "codex", "folder": t.TempDir(), "prompt": "hi"})
	if code != http.StatusForbidden || !strings.Contains(raw, `agent \"codex\" was removed; pick another`) {
		t.Fatalf("a turn naming a removed default: %d %s", code, raw)
	}
}

// In agentbus up a call's session and turn come from its token's job,
// never from its path: a token sent on another session's or turn's path is
// refused before anything is held or recorded, the vendor sees nothing, and
// no event of it is stored anywhere (review rounds 1 and 3, 2026-11-12).
func TestUpTokenGetsNoCredentialOnAnotherTurnsPath(t *testing.T) {
	t.Parallel()
	vendor := newFakeVendor(t)
	svc, session, turn, placeholder, release := upKeyTurn(t, vendor)
	for _, path := range []string{"/s/othersession/t/t_other/key/claude/v1/messages", "/s/" + session + "/t/t_other/key/claude/v1/messages", "/key/claude/v1/messages"} {
		req, _ := http.NewRequest("POST", "http://"+svc.inRunner.addr+path, strings.NewReader(`{"model":"claude-x","messages":[{"role":"user","content":"x"}]}`))
		req.Header.Set("Authorization", "Bearer "+placeholder)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(b), "another turn's") {
			t.Errorf("%s: %d %s", path, resp.StatusCode, b)
		}
	}
	// Nothing of the refused calls is in the record: not in another session,
	// not in the default one, not in the token's own.
	for _, e := range storedEvents(t, svc.store) {
		if e.Session == "othersession" || e.Session == "default" || e.Session == session && e.Kind == "model.requested" {
			t.Errorf("a refused call was recorded: %+v", e)
		}
	}
	// Its own turn's path still gets the sign-in.
	req, _ := http.NewRequest("POST", turnBase(t, svc, session, turn)+"/key/claude/v1/messages",
		strings.NewReader(`{"model":"claude-x","messages":[{"role":"user","content":"own"}]}`))
	req.Header.Set("Authorization", "Bearer "+placeholder)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	os.WriteFile(release, nil, 0o600)
	waitClosed(t, svc.store, session)
	if got := vendor.keysSeen(); resp.StatusCode != http.StatusOK || len(got) != 1 || got[0] != keyed {
		t.Fatalf("own path: %d; the vendor saw %v", resp.StatusCode, got)
	}
}

// A key goes only on the calls the vendor's adapter records, through up's
// own gateway and through /relay alike: any other path, method or query gets
// 403, the vendor sees nothing of it, and the record holds a call.refused for
// it under the stand-in's turn (0.5.3, "sign-ins only on recorded calls";
// since 0.6.11 control adds keys only).
func TestUpSignInOnlyOnRecordedCalls(t *testing.T) {
	t.Parallel()
	vendor := newFakeVendor(t)
	svc, session, turn, placeholder, release := upKeyTurn(t, vendor)
	own := "/s/" + session + "/t/" + turn + "/key/claude"
	send := func(method, path string) (int, string) {
		// up's gateway is its built-in runner's; the relay is control's.
		addr := svc.inRunner.addr
		if strings.HasPrefix(path, jobs.RelayPrefix) {
			addr = svc.addr
		}
		req, _ := http.NewRequest(method, "http://"+addr+path, strings.NewReader(`{"model":"claude-x","messages":[{"role":"user","content":"x"}]}`))
		req.Header.Set("Authorization", "Bearer "+placeholder)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, string(b)
	}
	refused := map[string]string{
		own + "/v1/messages/count_tokens":            "POST /v1/messages/count_tokens",
		own + "/v1/models":                           "GET /v1/models",
		own + "/v1/messages?beta=true&x=1":           "POST /v1/messages",
		jobs.RelayPrefix + "key-claude/v1/files":     "POST /v1/files",
		jobs.RelayPrefix + "key-claude/v1/messages":  "DELETE /v1/messages",
		jobs.RelayPrefix + "key-claude/v1/responses": "POST /v1/responses",
	}
	for path, call := range refused {
		method, _, _ := strings.Cut(call, " ")
		if code, b := send(method, path); code != http.StatusForbidden || !strings.Contains(b, "control adds a credential only to the calls") {
			t.Errorf("%s %s: %d %s", method, path, code, b)
		}
	}
	if code, b := send("POST", own+"/v1/messages?beta=true"); code != http.StatusOK {
		t.Fatalf("the turn's own model call: %d %s", code, b)
	}
	os.WriteFile(release, nil, 0o600)
	waitClosed(t, svc.store, session)
	if got := vendor.keysSeen(); len(got) != 1 || got[0] != keyed {
		t.Fatalf("the vendor saw %v", got)
	}
	recorded := map[string]int{}
	for _, e := range storedEvents(t, svc.store) {
		if e.Kind == "call.refused" {
			if e.Session != session || e.Error == "" {
				t.Errorf("call.refused %+v", e)
			}
			recorded[e.Call]++
		}
	}
	want := map[string]int{}
	for _, call := range refused {
		want[call]++
	}
	for call, n := range want {
		if recorded[call] != n {
			t.Errorf("%s: %d call.refused, want %d (all: %v)", call, recorded[call], n, recorded)
		}
	}
}
