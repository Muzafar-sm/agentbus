package jobs

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/adapter/anthropic"
	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/credentials"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// calls is a record that knows some calls: their session and turn.
type calls map[string][2]string

func (c calls) OpenHoldsOfTurn(string) ([]store.OpenHold, error)  { return nil, nil }
func (c calls) Last() int64                                       { return 0 }
func (c calls) RunsStartedBetween(int64, int64) ([]string, error) { return nil, nil }
func (c calls) Made(string) (bool, error)                         { return false, nil }
func (c calls) AppendOnce(event.Event) (bool, error)              { return true, nil }
func (c calls) ApprovalEvents() ([]event.Event, error)            { return nil, nil }
func (c calls) KeepReply(body.Reply) error                        { return nil }
func (c calls) Continuation(string) (store.Continuation, error)   { return store.Continuation{}, nil }
func (c calls) CallSession(x string) (string, bool, error)        { v, ok := c[x]; return v[0], ok, nil }
func (c calls) Workspace(ids.WorkspaceID) (store.Workspace, bool, error) {
	return store.Workspace{}, false, nil
}
func (c calls) TurnText(string, string) (string, string, bool, error) {
	return "", "", false, nil
}
func (c calls) TurnClosed(string, string) (bool, error)       { return false, nil }
func (c calls) Turns(store.TurnQuery) (store.TurnList, error) { return store.TurnList{}, nil }
func (c calls) OtherTurns(x, session, turn string) (bool, error) {
	v, ok := c[x]
	return ok && v[0] == session && v[1] != turn, nil
}

// The relay records a call under the runner's exchange name only when that
// name cannot reach another call: the shape of a gateway's id, none of
// control's own gateways' names, no call of another session or of another
// turn of this one.
func TestExchangeOfRunner(t *testing.T) {
	u, _ := url.Parse("http://127.0.0.1:1")
	mem := &event.Memory{}
	g := gateway.New(u, anthropic.Adapter{}, mem)
	defer g.Close()
	rec := calls{"x-0000000a-1": {"other", "t_9"}, "x-0000000a-2": {"s1", "t_0"}, "x-0000000a-3": {"s1", "t_1"}}
	s := &Server{cfg: Config{Relay: map[string]Upstream{"anthropic": {URL: u, Gateways: []*gateway.Gateway{g}}}, Record: rec}}
	// A name control's own gateway gave: its call's events say it.
	req := httptest.NewRequest("POST", "/relay/anthropic/v1/messages", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	g.ServeRelayed(httptest.NewRecorder(), req, gateway.Relayed{Session: "s0", Turn: "t_0", Path: "/v1/messages",
		Refuse: &gateway.Refusal{Status: 403, Body: []byte(`{}`)}})
	g.Settle("s0", "t_0", time.Second)
	own := mem.Events()[0].Exchange
	if !exchangeID.MatchString(own) {
		t.Fatalf("control's own name %q", own)
	}
	for x, want := range map[string]string{
		"x-0123abcd-7":  "x-0123abcd-7", // new
		"x-0000000a-3":  "x-0000000a-3", // this turn's own call
		"x-0000000a-1":  "",             // another session's
		"x-0000000a-2":  "",             // another turn's
		"anything else": "",
		own:             "",
	} {
		r, _ := http.NewRequest("POST", "/", nil)
		r.Header.Set(gateway.ExchangeHeader, x)
		if got := s.exchangeOf(r, "s1", "t_1"); got != want {
			t.Errorf("%q: %q, want %q", x, got, want)
		}
	}
}

// A turn that runs when its key is revoked finishes, and its model calls keep
// their key until it ends (DESIGN_policy.md section 5): the relay reads no key
// of the tree.
func TestARevokedKeysRunningTurnKeepsItsModelKey(t *testing.T) {
	src := keyStore(t, map[string]string{"anthropic": fakeAnthKey})
	q, err := openQueue(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	s := &Server{cfg: Config{Secrets: src, Queue: q}}
	now := time.Unix(1_800_000_000, 0)
	k, err := q.CreateKey(queue.DefaultTeam, "leaked", policy.Spec{}, nil, "h-leaked", now)
	if err != nil {
		t.Fatal(err)
	}
	spec := queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Access: "api", Folder: "/x", Prompt: "hi"}
	j, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", spec, queue.Links{KeyID: k.ID, KeyName: k.Name})
	if err != nil {
		t.Fatal(err)
	}
	up := keyUpstream(t, "https://api.anthropic.com", "claude", "anthropic", "X-Api-Key")
	if _, _, refused := s.turnCredential(j, up); refused != nil {
		t.Fatalf("before the revoke: refused %s", refused.Body)
	}
	if _, err := q.RevokeKey(queue.DefaultTeam, k.ID); err != nil {
		t.Fatal(err)
	}
	if send, _, refused := s.turnCredential(j, up); refused != nil || send == nil {
		t.Fatalf("after the revoke: refusal %+v, a key sent %v; want the key", refused, send != nil)
	}
}

// A vendor's API key goes to its own harness's calls only, and in the header
// that vendor reads: the agent's placeholder, in whichever header, goes. The
// key is the secret model/<name> of control's store, sent by the store: the
// request the relay holds never carries it.
func TestAPIKeyToItsOwnVendor(t *testing.T) {
	src := keyStore(t, map[string]string{"anthropic": fakeAnthKey, "openai": fakeOAIKey})
	q, err := openQueue(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	s := &Server{cfg: Config{Secrets: src, Queue: q}}
	claudeJob := queue.Job{Spec: queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Access: "api"}}
	vendor := newSentTo(t)
	anth := keyUpstream(t, vendor.url, "claude", "anthropic", "X-Api-Key")
	oai := keyUpstream(t, vendor.url, "codex", "openai", "")
	anth.Via, oai.Via = vendor.via, vendor.via
	send, _, refused := s.turnCredential(claudeJob, anth)
	if refused != nil {
		t.Fatalf("refused: %s", refused.Body)
	}
	req, _ := http.NewRequest("POST", vendor.url+"/v1/messages", nil)
	req.Header = http.Header{"Authorization": {"Bearer abr_placeholder"}, "X-Goog-Api-Key": {"abr_placeholder"}}
	resp, err := send(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	h := vendor.got()
	if h.Get("X-Api-Key") != fakeAnthKey || h.Get("Authorization") != "" || h.Get("X-Goog-Api-Key") != "" {
		t.Fatalf("headers sent: %d", len(h))
	}
	if req.Header.Get("X-Api-Key") != "" {
		t.Fatal("the relay's own request holds the key")
	}
	if _, _, refused := s.turnCredential(claudeJob, oai); refused == nil || refused.Status != http.StatusForbidden {
		t.Fatal("claude's key went to OpenAI's path")
	}
	// An API-key agent's call on a subscription's path gets nothing either.
	if _, _, refused := s.turnCredential(claudeJob, Upstream{URL: anth.URL, Access: credentials.AccessSubscription, Harness: "claude"}); refused == nil {
		t.Fatal("an API-key agent got the subscription")
	}
	send, _, _ = s.turnCredential(queue.Job{Spec: queue.Spec{Harness: "codex", AgentID: "codex", AgentBox: "asker", Access: "api"}}, oai)
	req, _ = http.NewRequest("POST", vendor.url+"/v1/responses", nil)
	req.Header.Set("Authorization", "Bearer abr_placeholder")
	resp, err = send(req)
	if err != nil || vendor.got().Get("Authorization") != "Bearer "+fakeOAIKey {
		t.Fatalf("codex: %v", err)
	}
	resp.Body.Close()
}

// With no key set, a turn is refused before it starts and each call in the
// vendor's place, with the secret to set and where; a key removed between a
// call's check and its send is answered in the vendor's place too, and
// nothing is sent.
func TestAPIKeyNotSetSaysWhere(t *testing.T) {
	src := keyStore(t, nil)
	vendor := newSentTo(t)
	up := keyUpstream(t, vendor.url, "claude", "anthropic", "X-Api-Key")
	up.Via = vendor.via
	q, err := openQueue(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	s := &Server{cfg: Config{Secrets: src, Queue: q, Relay: map[string]Upstream{"key-claude": up}}}
	j := queue.Job{Kind: queue.KindTurn, Spec: queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Access: "api"}}
	const where = "PUT /api/v0/secrets/model/anthropic"
	if why := s.signin(j); !strings.Contains(why, where) {
		t.Fatalf("before start: %q", why)
	}
	if _, _, refused := s.turnCredential(j, up); refused == nil || !strings.Contains(string(refused.Body), where) {
		t.Fatalf("a call: %+v", refused)
	}
	n, _ := credentials.ModelKey("anthropic")
	v, _ := credentials.NewValue([]byte(fakeAnthKey))
	st, err := src.Set(n, v, credentials.Write{Expect: credentials.Expect{None: true}})
	if err != nil {
		t.Fatal(err)
	}
	if why := s.signin(j); why != "" {
		t.Fatalf("set, still refused: %q", why)
	}
	send, _, refused := s.turnCredential(j, up)
	if refused != nil {
		t.Fatal(string(refused.Body))
	}
	if err := src.Remove(n, credentials.Write{Expect: credentials.Expect{Version: st.Version}}); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", vendor.url+"/v1/messages", nil)
	resp, err := send(req)
	if err != nil || resp.StatusCode != http.StatusForbidden || vendor.got() != nil {
		t.Fatalf("removed: %v %v sent %v", resp, err, vendor.got() != nil)
	}
	b, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(b), where) || strings.Contains(string(b), fakeAnthKey) {
		t.Fatalf("reply: %s", b)
	}
}

// Fake keys: no one's credentials.
const (
	fakeAnthKey = "sk-ant-FAKErelayKey0123456789abcdef"
	fakeOAIKey  = "sk-FAKErelayOpenAIKey0123456789abcdef"
)

// keyStore is a secret store in a temporary folder holding keys, by name.
func keyStore(t *testing.T, keys map[string]string) *credentials.Files {
	t.Helper()
	f := &credentials.Files{Dir: filepath.Join(t.TempDir(), "secrets"), Record: func(credentials.Change) error { return nil }}
	for name, k := range keys {
		n, err := credentials.ModelKey(name)
		if err != nil {
			t.Fatal(err)
		}
		v, err := credentials.NewValue([]byte(k))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Set(n, v, credentials.Write{Expect: credentials.Expect{Any: true}}); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// keyUpstream is the API-key upstream of harness at base, with its key.
func keyUpstream(t *testing.T, base, harness, key, header string) Upstream {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	n, err := credentials.ModelKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return Upstream{URL: u, Access: credentials.AccessAPI, Harness: harness, Key: &ModelKey{Secret: n, Header: header, Label: key + " API key"}}
}

// sentTo is a fake vendor at its own URL, reached by a Sender of default
// options. It keeps the headers of the last call it got.
type sentTo struct {
	mu   sync.Mutex
	last http.Header
	via  *credentials.Sender
	url  string
}

func (s *sentTo) got() http.Header {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

func newSentTo(t *testing.T) *sentTo {
	t.Helper()
	s := &sentTo{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.last = r.Header.Clone()
		s.mu.Unlock()
		w.WriteHeader(200)
	}))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	s.via = credentials.NewSender(credentials.SenderOptions{})
	return s
}

func (c calls) InTurn(string, string, string) (bool, error) { return false, nil }
func (c calls) KeepCall(body.Call) error                    { return nil }
func (c calls) PieceBytes(string) ([]byte, bool, error)     { return nil, false, nil }

func (c calls) ExchangeElsewhere(string, string, string) (bool, error) { return false, nil }
func (c calls) KeepPiece(string, []byte) (bool, error)                 { return false, nil }
func (c calls) ForgetSent([]string) error                              { return nil }
func (c calls) AppendOnceAll(evs []event.Event) ([]bool, error)        { return make([]bool, len(evs)), nil }
