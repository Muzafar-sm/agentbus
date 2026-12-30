package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/testwait"
)

// toolsAgainEnv is saveEnv whose service lists get_me as says holds ("": no
// tool; "401": refuses the token), counting each tools/list in lists, with the
// clock the test moves.
func toolsAgainEnv(t *testing.T, says *atomic.Value, lists *atomic.Int64, clock *testClock) (*env, *fakeService) {
	t.Helper()
	var f *fakeService
	front := listing(&f, says, func() { lists.Add(1) })
	e, f := saveEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if says.Load() == "401" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		front.ServeHTTP(w, r)
	}), "")
	e.api.cfg.Now = clock.now
	return e, f
}

// getGH is GET /api/v0/integrations/gh as tok reads it.
func getGH(t *testing.T, e *env, tok string) IntegrationView {
	t.Helper()
	code, raw := with(t, e, tok, "GET", "/api/v0/integrations/gh", "")
	var v IntegrationView
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &v) != nil || strings.Contains(raw, intMarked) {
		t.Fatalf("get: %d %s", code, raw)
	}
	return v
}

// callGetMe calls gh_get_me through the tool server as tok, and answers the
// call's result.
func callGetMe(t *testing.T, e *env, tok string) map[string]any {
	t.Helper()
	_, v := rpc(t, e, tok, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"gh_get_me","arguments":{}}}`)
	res, ok := dig(v, "result").(map[string]any)
	if !ok {
		t.Fatalf("no result: %v", v)
	}
	return res
}

// A tool the service lists only after the token was saved, because the token
// was given more rights there, is called without saving the token again: the
// call reads the list once more before it would refuse (#826). Until then the
// integration's answer says its package offers the tool and its list lacks it.
func TestAToolListedAfterTheSaveIsCalledWithoutSavingAgain(t *testing.T) {
	var says atomic.Value
	var lists atomic.Int64
	clock := &testClock{at: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
	says.Store("")
	e, f := toolsAgainEnv(t, &says, &lists, clock)
	if s := saveSecret(t, e, token, intMarked).Integration; s == nil || !slices.Equal(s.Unlisted, []string{"get_me"}) {
		t.Fatalf("saved: %+v", s)
	}
	if v := getGH(t, e, token); !slices.Equal(v.Unserved, []string{"get_me"}) {
		t.Fatalf("unserved before: %v", v.Unserved)
	}
	says.Store("Who I am.")
	if res := callGetMe(t, e, mcpWriteTok); res["isError"] == true {
		t.Fatalf("the call of a tool listed since the save: %v", res)
	}
	if f.toolCalls != 1 || lists.Load() != 2 {
		t.Fatalf("%d calls reached the service, %d reads of its tools", f.toolCalls, lists.Load())
	}
	if v := getGH(t, e, token); len(v.Unserved) != 0 {
		t.Fatalf("unserved once listed: %v", v.Unserved)
	}
	if _, ok := e.api.servedByName("gh_get_me"); !ok {
		t.Fatal("not served to the next turn")
	}
}

// Many calls of a tool the package offers and the service does not list ask
// the service once in toolsAgainEvery, by the clock the test hands in; each
// is refused as before, and the list stays as it was.
func TestCallsOfAToolTheServiceLacksAskItOnce(t *testing.T) {
	var says atomic.Value
	var lists atomic.Int64
	clock := &testClock{at: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
	says.Store("")
	e, f := toolsAgainEnv(t, &says, &lists, clock)
	saveSecret(t, e, token, intMarked)
	calls := func(n int) {
		t.Helper()
		for range n {
			res := callGetMe(t, e, mcpWriteTok)
			if b, _ := json.Marshal(res); res["isError"] != true || !strings.Contains(string(b), "does not offer this tool now") {
				t.Fatalf("a call of a tool not listed: %s", b)
			}
		}
	}
	calls(5)
	if lists.Load() != 2 {
		t.Fatalf("5 calls read the tools %d times after the save", lists.Load()-1)
	}
	clock.pass(toolsAgainEvery - time.Second)
	calls(3)
	if lists.Load() != 2 {
		t.Fatalf("within the bound: %d reads", lists.Load())
	}
	clock.pass(time.Second)
	calls(3)
	if lists.Load() != 3 || f.toolCalls != 0 {
		t.Fatalf("past the bound: %d reads, %d calls sent", lists.Load(), f.toolCalls)
	}
	// One that fails keeps the list: here none, and it says nothing of a
	// token or Go's error.
	clock.pass(toolsAgainEvery)
	says.Store("401")
	res := callGetMe(t, e, mcpWriteTok)
	if b, _ := json.Marshal(res); res["isError"] != true || strings.Contains(string(b), intMarked) {
		t.Fatalf("a call whose read was refused: %s", b)
	}
	if v := getGH(t, e, token); !slices.Equal(v.Unserved, []string{"get_me"}) {
		t.Fatalf("unserved after a failed read: %v", v.Unserved)
	}
}

// POST /api/v0/integrations/{id}/tools reads the tools again with the token
// kept, decided as setting the token is, at permissions on the integration. A
// read that fails keeps the list there was, and says why in fixed words.
func TestReadAnIntegrationsToolsAgain(t *testing.T) {
	var says atomic.Value
	var lists atomic.Int64
	clock := &testClock{at: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
	says.Store("")
	e, f := toolsAgainEnv(t, &says, &lists, clock)
	saveSecret(t, e, token, intMarked)
	says.Store("Who I am.")
	ok := keyWith(t, e, token, "reads gh", `"policy":{"allow":[{"action":"refreshIntegration","on":"Integration::gh"}]}`).Key
	other := keyWith(t, e, token, "reads linear", `"policy":{"allow":[{"action":"refreshIntegration","on":"Integration::linear"}]}`).Key
	for _, tok := range []string{mcpWriteTok, other} {
		if code, raw := with(t, e, tok, "POST", "/api/v0/integrations/gh/tools", ""); code != http.StatusForbidden || !strings.Contains(raw, `"action":"refreshIntegration"`) {
			t.Fatalf("without the right: %d %s", code, raw)
		}
	}
	if lists.Load() != 1 {
		t.Fatalf("a refused read asked the service: %d reads", lists.Load())
	}
	code, raw := with(t, e, ok, "POST", "/api/v0/integrations/gh/tools", "")
	var v IntegrationView
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &v) != nil || !v.Ready || len(v.Unserved) != 0 || len(v.Unlisted) != 0 || strings.Contains(raw, intMarked) {
		t.Fatalf("read again: %d %s", code, raw)
	}
	if st, ok := e.api.servedByName("gh_get_me"); !ok || !strings.Contains(st.def.Description, "Who I am.") || lists.Load() != 2 {
		t.Fatalf("served: %v %+v, %d reads", ok, st.def, lists.Load())
	}
	says.Store("401")
	code, raw = with(t, e, token, "POST", "/api/v0/integrations/gh/tools", "")
	if code != http.StatusOK || !strings.Contains(raw, `"ready":false`) || !strings.Contains(raw, "401") || strings.Contains(raw, intMarked) {
		t.Fatalf("a read refused: %d %s", code, raw)
	}
	if _, ok := e.api.servedByName("gh_get_me"); !ok {
		t.Fatal("a failed read dropped the list there was")
	}
	if code, raw := with(t, e, token, "POST", "/api/v0/integrations/nope/tools", ""); code != http.StatusNotFound {
		t.Fatalf("no such integration: %d %s", code, raw)
	}
	if f.toolCalls != 0 {
		t.Fatalf("%d tool calls sent", f.toolCalls)
	}
}

// The tools of one integration are read by one reader at a time. A second call
// of a tool that is not listed yet, made while the first reads, waits for it and
// uses what it read; and the caller of the first going away does not cut the
// read short, so the record never says the service failed when it did not.
func TestOneReaderOfAnIntegrationsToolsAtATime(t *testing.T) {
	var says atomic.Value
	var lists atomic.Int64
	says.Store("")
	var f *fakeService
	asked, answer := make(chan struct{}), make(chan struct{})
	var hold atomic.Bool
	front := listing(&f, &says, func() {
		lists.Add(1)
		if hold.CompareAndSwap(true, false) {
			asked <- struct{}{}
			<-answer
		}
	})
	e, f := saveEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { front.ServeHTTP(w, r) }), "")
	saveSecret(t, e, token, intMarked)
	says.Store("Who I am.")
	hold.Store(true)
	call := func(ctx context.Context) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", e.srv.URL+"/api/v0/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"gh_get_me","arguments":{}}}`)).WithContext(ctx)
		req.Header.Set("Authorization", "Bearer "+mcpWriteTok)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		w := httptest.NewRecorder()
		e.api.ServeHTTP(w, req)
		return w
	}
	ctx, away := context.WithCancel(context.Background())
	first, second := make(chan struct{}), make(chan string, 1)
	go func() { defer close(first); call(ctx) }()
	testwait.Recv(t, "the first call's read", asked)
	go func() { second <- call(context.Background()).Body.String() }()
	away()
	answer <- struct{}{}
	testwait.Recv2(t, "the first call's end", first)
	if got := testwait.Recv(t, "the second call's answer", second); strings.Contains(got, `"isError":true`) || !strings.Contains(got, `"result"`) {
		t.Fatalf("the call that waited: %s", got)
	}
	if lists.Load() != 2 {
		t.Fatalf("two calls at once read the tools %d times", lists.Load()-1)
	}
	if v := getGH(t, e, token); !v.Ready || len(v.Unserved) != 0 {
		t.Fatalf("after a caller went away: %+v", v.IntegrationState)
	}
}

// endedKeys is a key store that says why the turn ref may send nothing more,
// once end is called.
type endedKeys struct {
	KeyStore
	ref string
	why atomic.Pointer[error]
}

func (k *endedKeys) end(why error) { k.why.Store(&why) }

func (k *endedKeys) Live(team, ref string) error {
	if why := k.why.Load(); why != nil && ref == k.ref {
		return *why
	}
	return k.KeyStore.Live(team, ref)
}

// A caller that has ended reads no tools, and what its end cut short says nothing
// of the service: the integration stays ready for everyone else, and the one read
// in toolsAgainEvery is still there for the next caller (review P1, 2026-12-28).
func TestACallerThatEndedSaysNothingOfTheService(t *testing.T) {
	for name, why := range map[string]error{"its turn stopped": queue.ErrTurnStopped, "its key revoked": queue.ErrTreeRevoked, "its run stopped": queue.ErrRunEnded} {
		t.Run(name, func(t *testing.T) {
			var says atomic.Value
			var lists atomic.Int64
			says.Store("")
			e, f := toolsAgainEnv(t, &says, &lists, &testClock{at: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)})
			saveSecret(t, e, token, intMarked)
			says.Store("Who I am.")
			keys := &endedKeys{KeyStore: e.api.cfg.Keys, ref: "t_direct"}
			e.api.cfg.Keys = keys
			keys.end(why)
			if res := callGetMe(t, e, intDirectTok); res["isError"] != true {
				t.Fatalf("a call after its end: %v", res)
			}
			if code, raw := with(t, e, intDirectTok, "POST", "/api/v0/integrations/gh/tools", ""); code == http.StatusOK {
				t.Fatalf("a read after its end: %d %s", code, raw)
			}
			if v := getGH(t, e, token); !v.Ready || lists.Load() != 1 {
				t.Fatalf("after them: %+v, %d reads", v.IntegrationState, lists.Load())
			}
			if res := callGetMe(t, e, mcpWriteTok); res["isError"] == true || f.toolCalls != 1 {
				t.Fatalf("the next caller: %v", res)
			}
		})
	}
	t.Run("in the middle of a read", func(t *testing.T) {
		var says atomic.Value
		says.Store("")
		var f *fakeService
		var keys *endedKeys
		front := listing(&f, &says, nil)
		var began atomic.Bool
		e, f := saveEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if began.CompareAndSwap(true, false) { // its first request is here
				keys.end(queue.ErrTurnStopped)
			}
			front.ServeHTTP(w, r)
		}), "")
		saveSecret(t, e, token, intMarked)
		keys = &endedKeys{KeyStore: e.api.cfg.Keys, ref: "t_direct"}
		e.api.cfg.Keys = keys
		began.Store(true)
		if res := callGetMe(t, e, intDirectTok); res["isError"] != true {
			t.Fatalf("a call whose turn was stopped as it read: %v", res)
		}
		done := kindEvents(t, e, event.IntegrationCompleted)
		if last := done[len(done)-1]; last.ErrorOf == nil || last.ErrorOf.Kind != event.WhyStopped || !strings.Contains(last.Error, "nothing more was sent") {
			t.Fatalf("recorded: %+v", last)
		}
		if v := getGH(t, e, token); !v.Ready {
			t.Fatalf("after it: %+v", v.IntegrationState)
		}
	})
}

// Whether the caller may act cannot be read: nothing is sent, and it says so.
func TestAReadWhoseCallerCannotBeCheckedSendsNothing(t *testing.T) {
	var says atomic.Value
	var lists atomic.Int64
	says.Store("")
	e, _ := toolsAgainEnv(t, &says, &lists, &testClock{at: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)})
	saveSecret(t, e, token, intMarked)
	e.api.cfg.Keys = &failingWithLive{KeyStore: e.api.cfg.Keys, err: errors.New("database is locked")}
	for _, tok := range []string{token, intDirectTok} {
		if code, raw := with(t, e, tok, "POST", "/api/v0/integrations/gh/tools", ""); code != http.StatusInternalServerError || strings.Contains(raw, "locked") {
			t.Errorf("%d %s", code, raw)
		}
	}
	if lists.Load() != 1 {
		t.Fatalf("%d reads", lists.Load()-1)
	}
}

// An integration removed, or whose secret was, while a read of its tools waits
// for another is not asked, and the record holds no call of it.
func TestAnIntegrationRemovedWhileAReadWaits(t *testing.T) {
	for _, path := range []string{"/api/v0/integrations/gh", "/api/v0/secrets/integration/gh"} {
		t.Run(path, func(t *testing.T) {
			var says atomic.Value
			var lists atomic.Int64
			says.Store("")
			e, _ := toolsAgainEnv(t, &says, &lists, &testClock{at: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)})
			saveSecret(t, e, token, intMarked)
			rec, _ := e.api.cfg.Integrations.Get("gh")
			release, ok := e.api.toolsAgain.reading(context.Background(), rec)
			if !ok {
				t.Fatal("not the reader")
			}
			was := len(kindEvents(t, e, event.IntegrationRequested))
			ended := make(chan struct{}, 2)
			go func() { with(t, e, token, "POST", "/api/v0/integrations/gh/tools", ""); ended <- struct{}{} }()
			go func() {
				rpc(t, e, mcpWriteTok, `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"gh_get_me","arguments":{}}}`)
				ended <- struct{}{}
			}()
			testwait.Until(t, "both wait", func() bool {
				e.api.toolsAgain.mu.Lock()
				defer e.api.toolsAgain.mu.Unlock()
				return e.api.toolsAgain.busy[toolsRead{rec.Name, rec.SecretVersion}].n == 3
			})
			r := e.req(t, "DELETE", path, nil)
			r.Header.Set("If-Match", "*")
			if resp, raw := do(t, r); resp.StatusCode >= 300 {
				t.Fatalf("remove: %d %s", resp.StatusCode, raw)
			}
			release()
			testwait.Recv(t, "one's end", ended)
			testwait.Recv(t, "the other's end", ended)
			if n := len(kindEvents(t, e, event.IntegrationRequested)); n != was || lists.Load() != 1 {
				t.Fatalf("%d calls recorded, %d reads", n-was, lists.Load()-1)
			}
			if len(e.api.toolsAgain.busy) != 0 || len(e.api.toolsAgain.at) != 0 {
				t.Fatalf("left behind: %v %v", e.api.toolsAgain.busy, e.api.toolsAgain.at)
			}
		})
	}
}

// A step of an automation calls a tool that the service lists only since, as a
// turn does.
func TestAStepCallsAToolListedSince(t *testing.T) {
	t.Parallel()
	x, s := newSideEnv(t)
	lists := func(is bool) { s.mu.Lock(); s.lists = is; s.mu.Unlock() }
	lists(false)
	if code, raw := with(t, x.env, token, "POST", "/api/v0/integrations/gh/tools", ""); code != http.StatusOK || !strings.Contains(raw, `"unserved":["list_pull_requests"]`) {
		t.Fatalf("with no tool listed: %d %s", code, raw)
	}
	lists(true)
	x.add(t, dailyFile)
	to := x.session(t, "Writer")
	x.r.stopAt = func(point, _ string) bool { return point == pointStarted }
	st, err := x.api.runState(x.begin(t, token, "daily_prs_mail", `{"inputs":{"session":"`+to.Session+`"}}`))
	if err != nil {
		t.Fatal(err)
	}
	who, err := x.api.stepCaller(st, st.steps[0].def)
	c, bad := x.api.callOf(st, st.steps[0].def)
	if err != nil || bad != "" {
		t.Fatal(err, bad)
	}
	if text, why := x.api.serveTool(context.Background(), who, c); why.text != "" || text == "" || s.calls() != 1 {
		t.Fatalf("%q %+v, %d calls", text, why, s.calls())
	}
}
