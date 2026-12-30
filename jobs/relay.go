package jobs

// Control's gateway for runners' model calls. A runner holds no secret: its
// agent's model calls carry the turn's stand-in as their credential
// (AttemptStarted.StandIn, tokens.go), the runner's own gateway sends them
// here, and the relay sends each with the real credential in the stand-in's
// place: a model key, the secret model/<name> of control's secret store
// (Upstream.Key). The relay never reads it: the store sends the call with it
// (credentials.Call). A plan turn's calls never come here since 0.6.11: they go to
// the vendor on the tool's own login on the runner's machine (own.go). The vendor's reply goes back as it came.
//
// Which credential, by one rule: that of the agent the stand-in's job names,
// as control read it from its saved agents when the turn was asked for. The
// runner's engine starts the turn with the same agent, so the two never
// disagree. A saved agent's access and key variable come from control's
// saved agents, never from a runner or the record a runner writes.
//
// The relay records every call it carries, in control's record, with the
// session and turn of the job the stand-in names: the request, then the reply
// as it streams (model.requested, model.responded, tool events, usage and
// cost), through a gateway of control's own for the vendor (Upstream.Gateways)
// that does what a gateway on the agent's machine does. One rule: control
// records every call it carries, and a runner that holds no secret sends
// none of its calls (runner/record.go). A call the relay refuses, or whose
// vendor it cannot reach, is recorded too, with why. A call that never
// reached control reached no vendor: it stays in the runner's own record. A
// call without a running turn's stand-in is refused and recorded nowhere: it
// names no session. The turn token is not a stand-in: an agent that
// sends it as its credential is refused as any other caller. A credential goes only on a call the vendor's adapter
// records (gateway/recorded.go): any other is refused and recorded as
// call.refused.

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/staysup/agentbus/credentials"
	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/queue"
)

// RelayPrefix is the path the relay answers under: /relay/<name>/<the
// vendor's path>.
const RelayPrefix = "/relay/"

// Upstream is one vendor control relays runners' model calls to, and the
// access whose calls go there. A subscription goes only to its own vendor:
// Harness names the one harness whose subscription a call there gets.
type Upstream struct {
	URL     *url.URL
	Access  string // subscription, openrouter, api or a provider's name (xai)
	Harness string // for a subscription or api: the harness whose vendor this is
	// Under, when set, is how every vendor path relayed here starts, such
	// as "v1internal:" for agy's Code Assist methods. Any other path gets
	// no credential.
	Under string
	// Key is the model key its calls get, or nil: none (a plan's vendor,
	// whose calls the relay refuses since 0.6.11).
	Key *ModelKey
	// Via sends its calls with their key (credentials.Call). Nil: a sender
	// with the settings a gateway's own transport has (vendorTransport).
	Via *credentials.Sender
	// Gateways record the calls relayed here, each forwarding to URL: the
	// first whose adapter records a call takes it, and the first takes any
	// other, which it refuses with no credential (gateway/recorded.go). One
	// gateway per API format of the host, as OpenRouter's two. At least
	// one.
	Gateways []*gateway.Gateway
}

// ModelKey is the key an Upstream's calls get: the secret, the header that
// carries it, and its name for the person.
type ModelKey struct {
	// Secret is model/<name> (credentials.ModelKey).
	Secret credentials.Name
	// Header carries it, such as X-Api-Key. Empty: Authorization, as
	// Bearer <key>.
	Header string
	// Label is its name for the person, such as Anthropic API key.
	Label string
}

// via is the sender of up's keyed calls.
func (up Upstream) via() *credentials.Sender {
	if up.Via != nil {
		return up.Via
	}
	return defaultVia
}

// defaultVia sends keyed calls as a gateway's own transport sends any other:
// Go's default settings (credentials.NewSender), with no compression asked
// for, so the agent gets the vendor's reply as the vendor sent it
// (gateway.New).
var defaultVia = credentials.NewSender(credentials.SenderOptions{DisableCompression: true})

// gatewayFor is the gateway of gs that takes a call of method on path: the
// first whose adapter records it, or the first, which refuses it.
func gatewayFor(gs []*gateway.Gateway, method, path string) *gateway.Gateway {
	for _, g := range gs {
		if g.Records(method, path) {
			return g
		}
	}
	return gs[0]
}

// SettleWait bounds how long control waits, before it stores a turn's
// run.ended, for the relay to finish recording the turn's calls: their
// events are written off the reply's path, and can land after the runner
// sent the end. Under the runner's own wait for the answer.
const SettleWait = 5 * time.Second

// Settle waits until every call of (session, turn) the relay carried is
// recorded. agentbus up's built-in runner shares this relay, so the end of
// its turn waits on it, as control's record handler does for a runner on
// another machine (jobs/record.go).
func (s *Server) Settle(session, turn string) bool { return s.settle(session, turn) }

// settle waits until every call of (session, turn) the relay carried is
// recorded, at most SettleWait; false when it could not confirm that.
func (s *Server) settle(session, turn string) bool {
	ok := true
	for _, up := range s.cfg.Relay {
		for _, g := range up.Gateways {
			ok = g.Settle(session, turn, SettleWait) && ok
		}
	}
	return ok
}

// exchangeID is the shape of a gateway's exchange id.
var exchangeID = regexp.MustCompile(`^x-[0-9a-f]{8}-[0-9]{1,20}$`)

// exchangeOf is the runner's name for the call r carries
// (gateway.ExchangeHeader), when control may record the call under it: the
// shape of a gateway's id, none of control's own gateways', and no call of
// another session or of another turn of this one. Otherwise empty, and
// control's gateway names the call.
func (s *Server) exchangeOf(r *http.Request, session, turn string) string {
	x := r.Header.Get(gateway.ExchangeHeader)
	if !exchangeID.MatchString(x) {
		return ""
	}
	for _, up := range s.cfg.Relay {
		for _, g := range up.Gateways {
			if g.Names(x) {
				return ""
			}
		}
	}
	if s.cfg.Record != nil {
		if sess, found, err := s.cfg.Record.CallSession(x); err != nil || (found && sess != session) {
			return ""
		}
		if other, err := s.cfg.Record.OtherTurns(x, session, turn); err != nil || other {
			return ""
		}
	}
	return x
}

// Relay answers RelayPrefix. It is nil without Config.Relay.
func (s *Server) Relay() http.Handler {
	if len(s.cfg.Relay) == 0 {
		return nil
	}
	return http.HandlerFunc(s.relay)
}

func (s *Server) relay(w http.ResponseWriter, r *http.Request) {
	name, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, RelayPrefix), "/")
	up, ok := s.cfg.Relay[name]
	if !ok || !strings.HasPrefix(rest, up.Under) {
		w.Header().Set(ReplyHeader, ReplyControl)
		fail(w, http.StatusNotFound, noRelay)
		return
	}
	j, ok := s.standInJob(callToken(r))
	if !ok {
		w.Header().Set(ReplyHeader, ReplyControl)
		fail(w, http.StatusUnauthorized, noTurn)
		return
	}
	session := assignedSession(j)
	rl := gateway.Relayed{Session: session, Turn: j.Turn, Path: "/" + rest,
		Edited: gateway.EditedOf(r.Header.Get(gateway.EditedHeader)), Changed: gateway.ChangedOf(r.Header.Get(gateway.EditedHeader)), OffLine: gateway.OffLineOf(r.Header.Get(gateway.LineHeader)),
		Live: func() *gateway.Refusal { return s.mayStillSend(j) }}
	g := gatewayFor(up.Gateways, r.Method, rl.Path)
	// Read once the call holds its turn open: the record and a renewal can
	// take a while. A call that goes with no credential reads none.
	rl.Prepare = func(rl *gateway.Relayed) {
		rl.Exchange = s.exchangeOf(r, session, j.Turn)
		if g.Credentialed(r.Method, rl.Path) {
			var secret credentials.Name
			rl.Send, secret, rl.Refuse = s.turnCredential(j, up)
			if rl.Send != nil {
				rl.Secret = secret.String()
			}
		}
	}
	g.ServeRelayed(w, r, rl)
}

// mayStillSend refuses a model call of j's turn once the turn was stopped, or a key it
// belongs to has ended (queue.Live), or is nil. The runner may not have ended the agent yet.
func (s *Server) mayStillSend(j queue.Job) *gateway.Refusal {
	switch err := s.cfg.Queue.Live(j.Team, j.Turn); {
	case err == nil:
		return nil
	case errors.Is(err, queue.ErrTurnStopped):
		return refusal(http.StatusForbidden, turnStopped)
	case errors.Is(err, queue.ErrTreeRevoked):
		return refusal(http.StatusForbidden, turnKeyEnded)
	}
	return refusal(http.StatusInternalServerError, "control could not read whether this turn goes on, so the call was not sent")
}

// callToken is the stand-in a model call carries as its credential: as
// "Authorization: Bearer", or, for agy on the Gemini API, which sends its
// key only there, in X-Goog-Api-Key (harness/agy.go WireAPI).
func callToken(r *http.Request) string {
	if tok, ok := bearer(r); ok {
		return tok
	}
	return r.Header.Get("X-Goog-Api-Key")
}

// Why the relay, or a gateway of agentbus up, adds no credential to a call.
const (
	noRelay = "control relays no model calls on this path"
	noTurn  = "the call carries no stand-in of a turn running now; control adds credentials only to a running turn's calls"
	// turnStopped: the vendor got nothing.
	turnStopped = "this turn was stopped, so its model call was not sent"
	// turnKeyEnded: the same, and it names no key.
	turnKeyEnded = "a key this needs has ended, so its model call was not sent"
	// otherTurn: a gateway of agentbus up took a call on another turn's
	// path than its stand-in's.
	otherTurn = "the call's stand-in is another turn's than its path names; control adds a credential only to a turn's own calls"
)

// turnCredential is how one call of j's turn on up is sent with its key:
// the store puts it on the request it sends to the vendor (credentials.Call);
// or the refusal answered in the vendor's place. Control holds no personal
// login since 0.6.11, so no relayed call is on a plan. The one answer,
// whether the call came over the relay from a runner or from a gateway of
// agentbus up in this process (Local).
func (s *Server) turnCredential(j queue.Job, up Upstream) (gateway.Send, credentials.Name, *gateway.Refusal) {
	key, status, why := s.credential(j, up)
	if why != "" {
		return nil, credentials.Name{}, refusal(status, why)
	}
	return s.sendWith(j, key, up.URL.Host, up.via()), key.Secret, nil
}

// sendWith sends a call of j's to host with key's secret on it, through the
// store: the relay never holds the key. A key removed since the call's
// check is answered in the vendor's place with where to set it.
func (s *Server) sendWith(j queue.Job, key ModelKey, host string, via *credentials.Sender) gateway.Send {
	return func(req *http.Request) (*http.Response, error) {
		var resp *http.Response
		err := s.cfg.Secrets.Use(key.Secret, credentials.Call{Req: req, Host: host, Header: key.Header, Via: via, Reply: &resp})
		var missing *credentials.Missing
		if errors.As(err, &missing) {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if s.Logf != nil {
				s.Logf("relay.key_refused session=%s turn=%s secret=%s", assignedSession(j), j.Turn, key.Secret)
			}
			return refusal(http.StatusForbidden, keyMissing(key)).Reply(req), nil
		}
		return resp, err
	}
}

// keyMissing says that key is not set, and where to set it.
func keyMissing(key ModelKey) string {
	return "no " + key.Label + " is set on control: set it as the secret " + key.Secret.String() +
		" (PUT /api/v0/secrets/" + key.Secret.String() + ` with {"value": "..."}, or the cockpit's secrets page)`
}

func refusal(status int, why string) *gateway.Refusal {
	b, _ := json.Marshal(JobError{Error: why})
	return &gateway.Refusal{Status: status, ContentType: "application/json", Body: b}
}

// TurnGate is agentbus up's gateway entrance check. It refuses a call whose
// path names another turn than its stand-in's, or whose stand-in is no running
// turn's, before the gateway processes or records it — so a stand-in used on
// another turn's path leaves no record and gets no credential, and the turn
// token, which is not a stand-in, is refused on a model route like any other
// caller. It adds no credential of its own: the agent's stand-in passes through
// to control's relay over loopback, which swaps it for the real one on the
// calls that pass (the relay above). It keeps the turn check of the in-process
// Local credential retired in 0.5.10, without Local's in-process injection,
// which would have recorded each call a second time beside the relay. The path
// check runs only here, on up, where the turn is in this process's own queue; a
// runner on another machine binds a call to its stand-in's turn at the relay.
func (s *Server) TurnGate() gateway.Credential {
	return gateway.Credential{
		// A path that names another turn than the stand-in's, or no running
		// turn's stand-in, is refused here, before the gateway records anything.
		Turn: func(r *http.Request, session, turn string) *gateway.Refusal {
			j, found := s.standInJob(callToken(r))
			switch {
			case !found:
				return refusal(http.StatusUnauthorized, noTurn)
			case session != assignedSession(j) || turn != j.Turn:
				return refusal(http.StatusForbidden, otherTurn)
			}
			return nil
		},
		// No credential and no refusal: the call passes through to the relay,
		// which checks the path prefix, swaps the stand-in for the real
		// credential, and refuses or records as it does for a runner on
		// another machine.
		Read: func(*http.Request) (func(http.Header), gateway.Signin, *gateway.Refusal) {
			return nil, gateway.Signin{}, nil
		},
	}
}

// credential is the key control adds to the calls of j's turn on up, or the
// status and words of the refusal.
func (s *Server) credential(j queue.Job, up Upstream) (ModelKey, int, string) {
	sp, why := s.agentOf(j)
	if why != "" {
		return ModelKey{}, http.StatusForbidden, why
	}
	access := sp.Access
	if access == "" {
		access = credentials.AccessSubscription
	}
	if access != up.Access {
		return ModelKey{}, http.StatusForbidden, "this turn's agent reaches its model by " + access + ", so control adds no credential to a call on this path"
	}
	// A subscription, or a vendor's API key, goes to its own vendor only.
	if access == credentials.AccessSubscription || access == credentials.AccessAPI {
		if sp.Harness != up.Harness {
			what := "subscription"
			if access == credentials.AccessAPI {
				what = "API key"
			}
			return ModelKey{}, http.StatusForbidden, "this turn's agent runs " + sp.Harness + ", so control adds its " + what + " to no call on this path"
		}
	}
	key, status, why := s.keyOf(sp, &up)
	if why != "" && status == http.StatusInternalServerError && s.Logf != nil {
		s.Logf("relay.credential_failed session=%s turn=%s access=%s", assignedSession(j), j.Turn, access)
	}
	return key, status, why
}

// upstreamOf is the upstream a call of access and harness goes to: for api,
// its harness's vendor; for any other, the one of that access. Nil: none.
func (s *Server) upstreamOf(access, harness string) *Upstream {
	for _, up := range s.cfg.Relay {
		if up.Access == access && (access != credentials.AccessAPI || up.Harness == harness) {
			return &up
		}
	}
	return nil
}

// keyOf is the key up's calls get for sp's turn, read for its status only,
// or the status and words of the refusal: no key for up, or none set.
func (s *Server) keyOf(sp queue.Spec, up *Upstream) (ModelKey, int, string) {
	access := sp.Access
	if access == "" {
		access = credentials.AccessSubscription
	}
	if up == nil || up.Key == nil {
		return ModelKey{}, http.StatusForbidden, "control adds no credential for access " + access
	}
	if s.cfg.Secrets == nil {
		return ModelKey{}, http.StatusForbidden, "control keeps no credentials for runners"
	}
	key := *up.Key
	st, err := s.cfg.Secrets.Status(key.Secret)
	switch {
	case err != nil:
		return ModelKey{}, http.StatusInternalServerError, "control could not read its credentials"
	case st.Unusable:
		return ModelKey{}, http.StatusForbidden, "the " + key.Label + " kept on control (the secret " + key.Secret.String() +
			") cannot be used: set it again with PUT /api/v0/secrets/" + key.Secret.String()
	case !st.Set:
		return ModelKey{}, http.StatusForbidden, keyMissing(key)
	}
	return key, 0, ""
}

// agentOf is the agent whose credential j's calls get: the agent j names,
// as control read it when the turn was asked for (api, queue.Deliver), the
// one the runner's engine starts the turn with too. Every turn names its
// agent; one stored before that rule names none and gets no credential.
func (s *Server) agentOf(j queue.Job) (queue.Spec, string) {
	if j.Spec.Harness == "" {
		return j.Spec, "this turn names no agent, so control adds no credential to its calls; send it again naming its agent"
	}
	return j.Spec, ""
}
