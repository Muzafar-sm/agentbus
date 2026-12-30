package gateway

// A model call relayed by control for a runner's turn (jobs/relay.go). The
// runner's own gateway sends the call on to control's relay; control's
// gateway for that vendor records it, as a gateway on the agent's own machine
// does, and sends it to the vendor with the credential control adds. So
// control's record holds every relayed call from control's own copy, and the
// runner never has to send it.
//
// The runner's gateway names each call's exchange in ExchangeHeader, and
// control's gateway records the call under that name, so what only the
// runner sees of a call (a refused tool call, a replay that failed) names the
// same exchange in control's record. The header never reaches a vendor.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/staysup/agentbus/adapter"
	"github.com/staysup/agentbus/event"
)

// ExchangeHeader carries the runner's exchange id of a model call to
// control's relay.
const ExchangeHeader = "X-Agentbus-Exchange"

// EditedHeader carries to control's relay what the runner's gateway changed
// in a call's request (Rewrite's Edited), so control's record of the call
// says it. Its value is read only as words of a fixed list (EditedOf) and as
// counts under words of a fixed list (ChangedOf), never as text, and a vendor
// never gets it.
const EditedHeader = "X-Agentbus-Edited"

// LineHeader carries to control's relay the runner's gateway's word that a
// call offers tools off its turn's line (offLine), so control's record marks
// it side. The runner's gateway knows the line, since it reads the turn's
// prompt; control's relay keeps none. Its value is read only as the one word
// LineOff (OffLineOf), never as text, and a vendor never gets it.
const LineHeader = "X-Agentbus-Line"

// ReplyHeader, set to ReplyControl, says that control itself wrote a reply: every
// one of the runner protocol (jobs.FromControl), and an answer the relay gives in
// the vendor's place, which its runner's gateway else reads as the vendor's
// (finish). It is read only as that one word.
const (
	ReplyHeader  = "X-Agentbus-Reply"
	ReplyControl = "control"
)

// LineOff is LineHeader's one word.
const LineOff = "off"

// OffLineOf reads LineHeader's value: true only for the word LineOff.
func OffLineOf(v string) bool { return strings.TrimSpace(v) == LineOff }

// The words of Rewrite's Edited.
const (
	EditedNotes   = "notes"   // the turn's notes were put in
	EditedHistory = "history" // the earlier turn's history was put in front
)

// EditedOf reads EditedHeader's value: the words of the fixed list it
// names, each once, in the list's order. Anything else in it is dropped.
func EditedOf(v string) []string {
	var out []string
	parts := strings.Split(v, ",")
	for _, w := range []string{EditedNotes, EditedHistory} {
		for _, p := range parts {
			if strings.TrimSpace(p) == w {
				out = append(out, w)
				break
			}
		}
	}
	return out
}

// editedValue is EditedHeader's value: the words of edited, then each count
// of changed that is not zero as word=n.
func editedValue(edited []string, changed *event.ReplayChanged) string {
	out := slices.Clone(edited)
	if changed != nil {
		for _, c := range changed.Counts() {
			if *c.N > 0 {
				out = append(out, c.Word+"="+strconv.Itoa(*c.N))
			}
		}
	}
	return strings.Join(out, ",")
}

// maxChanged bounds a count read from EditedHeader.
const maxChanged = 1_000_000

// ChangedOf reads the counts in EditedHeader's value: the words of
// event.ReplayChanged, each with a number from 1 to maxChanged. Anything else
// in it is dropped; nil when no count is left.
func ChangedOf(v string) *event.ReplayChanged {
	var out event.ReplayChanged
	for _, p := range strings.Split(v, ",") {
		word, num, _ := strings.Cut(strings.TrimSpace(p), "=")
		n, err := strconv.Atoi(num)
		if err != nil || n < 1 || n > maxChanged {
			continue
		}
		for _, c := range out.Counts() {
			if c.Word == word {
				*c.N = n
			}
		}
	}
	if out == (event.ReplayChanged{}) {
		return nil
	}
	return &out
}

// Relayed is a model call control's relay took from a runner's gateway: the
// turn its token names, and what control adds to it.
type Relayed struct {
	// Session and Turn are the job's, from the token: every event of the
	// call carries them, whatever the request says.
	Session, Turn string
	// Exchange is the runner's id for the call (ExchangeHeader), checked by
	// the relay; empty: the gateway names the call itself.
	Exchange string
	// Edited is what the runner's gateway changed in the request
	// (EditedHeader, read by EditedOf).
	Edited []string
	// Changed is what its own replay left out of the request, as counts
	// (EditedHeader, read by ChangedOf).
	Changed *event.ReplayChanged
	// OffLine is the runner's gateway's word that the call offers tools off
	// its turn's line (LineHeader, read by OffLineOf): it is a side call.
	OffLine bool
	// Path is the vendor path, decoded, such as /v1/messages.
	Path string
	// Header edits the request that goes to the vendor: it adds the
	// credential. It never reads a value into an event or a log.
	Header func(http.Header)
	// Send, when set, sends the call to the vendor in place of the
	// gateway's own transport: it puts the credential on a request it sends
	// itself (credentials.Call), so no request the gateway holds ever
	// carries it. The agent's stand-in is taken off before, and vendorGuard
	// reads the call first, without it. A call that goes with no credential
	// (adapter.Call NoCredential) never reaches it.
	Send Send
	// Secret is the name of the secret Send puts on the call, such as
	// model/anthropic: its model.requested names it (never its value).
	Secret string
	// Signin is the subscription Header adds, or zero for any other
	// credential: the reply's plan usage is stored under it (plan.go).
	Signin Signin
	// Refuse, when set, is the answer in the vendor's place: nothing goes to
	// the vendor, and the call is recorded with this as its reply.
	Refuse *Refusal
	// Live, when set, is asked just before the call leaves for the vendor
	// (relaySend), whatever credential it goes with: a Refusal is the answer in
	// the vendor's place, and nothing goes.
	Live func() *Refusal
	// Prepare, when set, fills Exchange, Header, Send or Refuse once the call
	// holds its turn open (Settle waits for it): reading the record or a
	// credential can take a while.
	Prepare func(*Relayed)
}

// Send sends one relayed call with its credential: one hop, no redirect.
type Send func(req *http.Request) (*http.Response, error)

// relaySend is the sender under vendorGuard, the last step before a call leaves:
// it asks Live, and a relayed call with a Send goes
// through it, any other straight on to next. The guard reads the call
// before, without its credential (vendorRefused).
type relaySend struct{ next http.RoundTripper }

func (t relaySend) RoundTrip(req *http.Request) (*http.Response, error) {
	rl := relayedOf(req.Context())
	if rl != nil && rl.Live != nil {
		if f := rl.Live(); f != nil {
			return f.Reply(req), nil
		}
	}
	if rl == nil || rl.Send == nil {
		return t.next.RoundTrip(req)
	}
	if ex, ok := req.Context().Value(exchangeKey{}).(*exchange); ok && ex.call.NoCredential {
		return t.next.RoundTrip(req)
	}
	return rl.Send(req)
}

// relayed is a Relayed call on its way, with the writer that answers the
// runner.
type relayed struct {
	Relayed
	w http.ResponseWriter
}

type relayedKey struct{}

func relayedOf(ctx context.Context) *relayed {
	rl, _ := ctx.Value(relayedKey{}).(*relayed)
	return rl
}

// Records says whether the gateway's adapter records calls of method on
// path (adapter.Call), so a relay with several gateways for one vendor host
// can pick one.
func (g *Gateway) Records(method, path string) bool {
	_, ok := adapter.Find(g.adapter, method, path)
	return ok
}

// Credentialed says whether a call of method on path, one the adapter
// records, gets a credential of control's: every one but a call that goes
// with none (adapter.Call NoCredential).
func (g *Gateway) Credentialed(method, path string) bool {
	c, ok := adapter.Find(g.adapter, method, path)
	return ok && !c.NoCredential
}

// Names says whether exchange is an id this gateway gave, so a relay never
// lets a runner name a call with an id of control's own.
func (g *Gateway) Names(exchange string) bool { return strings.HasPrefix(exchange, "x-"+g.run+"-") }

// SendExchange makes the gateway name each model call's exchange to its
// upstream in ExchangeHeader: for a runner whose upstream is control's relay.
// Call it before serving.
func (g *Gateway) SendExchange() { g.sendExchange = true }

// ServeRelayed records and forwards a call control's relay took (rl). It
// does what ServeHTTP does for a run's turn, except what the runner's own
// gateway did already: no history is put in front (own replay), no tool call
// is refused (the guard), and no earlier refusal is undone.
//
// Only a call the adapter records gets control's credential (recorded.go):
// any other is refused, with its credential never read, and recorded. A
// refused call holds its turn open first too, as every call does.
func (g *Gateway) ServeRelayed(w http.ResponseWriter, r *http.Request, rl Relayed) {
	r.URL.Path, r.URL.RawPath = rl.Path, ""
	var refused string
	defer g.holdThenRead(rl.Session, rl.Turn, func() {
		if refused = g.unrecorded(r); refused != "" {
			return
		}
		if rl.Prepare != nil {
			rl.Prepare(&rl)
		}
		rememberSet(r, rl.Header)
	})()
	if refused != "" {
		g.refuseCall(w, r, rl.Session, rl.Turn, true, refused)
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), relayedKey{}, &relayed{Relayed: rl, w: w}))
	g.serve(w, r, rl.Session, rl.Turn)
}

// RequestCut is the error of a relayed call whose request did not arrive
// whole: the runner's connection ended during it. No vendor got it.
const RequestCut = "the request did not reach control whole, so no vendor got it"

// cutRequest records a relayed call whose request did not arrive whole, so
// control's record holds every call it took, this one too.
func (g *Gateway) cutRequest(rl *relayed, r *http.Request) {
	id := rl.Exchange
	if id == "" {
		id = fmt.Sprintf("x-%s-%d", g.run, g.seq.Add(1))
	}
	ex := &exchange{id: id, session: rl.Session, client: clientName(r.UserAgent()), turn: rl.Turn, start: g.now(), relayed: true}
	g.track(ex, rl.Session, rl.Turn)
	g.emit(ex, []event.Event{{Kind: event.ModelRequested, Error: RequestCut}, {Kind: event.ModelResponded, Error: RequestCut}})
	g.flushed(ex.done)
}

// refuser answers a call that carries a Refusal in the vendor's place, a
// relayed one's or its credential's; any other goes on to next.
type refuser struct{ next http.RoundTripper }

func (t refuser) RoundTrip(req *http.Request) (*http.Response, error) {
	var f *Refusal
	if rl := relayedOf(req.Context()); rl != nil {
		f = rl.Refuse
	} else if c := credOf(req.Context()); c != nil {
		f = c.refuse
	}
	if f == nil {
		return t.next.RoundTrip(req)
	}
	return f.Reply(req), nil
}

// Reply is f as the vendor's reply to req: nothing is sent, and req's body
// is closed.
func (f *Refusal) Reply(req *http.Request) *http.Response {
	if req.Body != nil {
		_ = req.Body.Close()
	}
	h := http.Header{ReplyHeader: {ReplyControl}}
	if f.ContentType != "" {
		h.Set("Content-Type", f.ContentType)
	}
	h.Set("Content-Length", strconv.Itoa(len(f.Body)))
	return &http.Response{Status: strconv.Itoa(f.Status) + " " + http.StatusText(f.Status), StatusCode: f.Status,
		Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: h, Body: io.NopCloser(bytes.NewReader(f.Body)),
		ContentLength: int64(len(f.Body)), Request: req}
}

// relayFailed answers a relayed call whose vendor could not be reached or
// read, as control's relay answers: one JSON object whose error says what
// happened, in fixed words (msg) and one word for the cause (reason).
func relayFailed(w http.ResponseWriter, msg, reason string) {
	b, _ := json.Marshal(struct {
		Error string `json:"error"`
	}{"control could not reach the model's vendor: " + msg + "; cause: " + reason})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(ReplyHeader, ReplyControl)
	w.WriteHeader(http.StatusBadGateway)
	_, _ = w.Write(b)
}

// holdThenRead is the one way a call reads its credential, on every path
// (ServeRelayed, and serve with SetCredential), or is refused one
// (recorded.go): it holds the call's turn open first, then runs read, and returns what lets the turn go once the
// call is done. A turn's end stored while a credential is read, a slow
// renewal say, would be stored before the call's events.
func (g *Gateway) holdThenRead(session, turn string, read func()) (release func()) {
	release = g.hold(session, turn)
	g.reads.Add(1)
	read()
	return release
}

// Credential is where a gateway's calls get their credential when the
// gateway runs in control's own process (agentbus up): the same answer
// control's relay gives a runner's call, without a hop over HTTP. One rule:
// a call's session and turn come from its stand-in's job, never from its path.
// Neither func puts a value in an event or a log.
type Credential struct {
	// Turn says whether the call's placeholder (its turn's stand-in) is
	// the stand-in of a running turn, and that turn is the session and turn
	// the call's path names. When not (no such stand-in, or another turn's), it is
	// the refusal: the gateway answers it before anything is held, recorded
	// or rewritten, and the call is recorded nowhere.
	Turn func(r *http.Request, session, turn string) *Refusal
	// Read is the credential for a call Turn let through: what sets it on
	// the request to the vendor, the subscription that is (zero for any
	// other credential; plan.go), or the refusal answered in the
	// vendor's place, which is recorded with the call. It may be slow (a
	// renewal), so it is read with the turn held open (holdThenRead).
	Read func(r *http.Request) (header func(http.Header), signin Signin, refuse *Refusal)
	// Own says the session and turn a call's path names are a turn running
	// now on its tool's own login, and whose plan that is. Such a call is
	// sent to the vendor SetOwnLogin named, with the agent's own credential,
	// and recorded by this gateway; Turn and Read are not asked (own.go).
	// Nil: no call is.
	Own func(session, turn string) (Signin, bool)
}

// Signin is whose plan a call is on, for its reply's plan usage (plan.go):
// the tool's own login of a runner's turn (Credential.Own). The zero value
// is no plan: a key.
type Signin struct {
	// Subscription is the harness whose own login it is, such as claude.
	// Its registry entry lists the headers and the call read (harness.Plan).
	Subscription string
	// Account is the one-way key of the account of the tool's own login,
	// from the runner's probe (harness.AccountKey), or "".
	Account string
}

// SetCredential makes every call get its credential from c: the agent's
// own header is replaced, never passed on. Call it before serving.
func (g *Gateway) SetCredential(c Credential) { g.credential = c }

type credKey struct{}

// credCall is what a call's Credential gave.
type credCall struct {
	header func(http.Header)
	signin Signin
	refuse *Refusal
}

func credOf(ctx context.Context) *credCall {
	c, _ := ctx.Value(credKey{}).(*credCall)
	return c
}

// SetUpstreamWait holds a call whose next hop cannot be reached at all (the
// connection is refused, so nothing was sent) for up to d, trying again each
// second, before the error goes on. A runner's gateway sets it on the paths
// to control's relay: control restarting (an upgrade of agentbus up) is back
// in seconds, and the agent then sees a slow reply instead of a failed call.
// Call it before serving.
func (g *Gateway) SetUpstreamWait(d time.Duration) { g.upWait = d }

// waitUp is the transport under refuser that holds a call while its next hop
// refuses the connection (SetUpstreamWait). Only a failed dial is tried again:
// a call that reached the hop, whatever its answer, is never sent twice.
type waitUp struct {
	g    *Gateway
	next http.RoundTripper
}

func (t waitUp) RoundTrip(req *http.Request) (*http.Response, error) {
	if _, own := ownOf(req.Context()); t.g.upWait <= 0 || own {
		return t.next.RoundTrip(req)
	}
	// The gateway holds the whole body in memory already (ServeHTTP): each try
	// sends it from the start.
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err != nil {
			return nil, err
		}
	}
	until := time.Now().Add(t.g.upWait)
	for {
		try := req
		if req.Body != nil {
			try = req.Clone(req.Context())
			try.Body = io.NopCloser(bytes.NewReader(body))
		}
		resp, err := t.next.RoundTrip(try)
		var op *net.OpError
		if err == nil || !errors.As(err, &op) || op.Op != "dial" || !time.Now().Before(until) {
			return resp, err
		}
		select {
		case <-req.Context().Done():
			return nil, err
		case <-time.After(time.Second):
		}
	}
}
