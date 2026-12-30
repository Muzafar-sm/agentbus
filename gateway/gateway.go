// Package gateway is the local base-URL gateway.
//
// An agent is pointed at it instead of at its vendor. Every request goes on to
// the vendor unchanged, headers included, so the agent's own sign-in is used.
// Two exceptions: Accept-Encoding is dropped so the vendor replies in a form
// the gateway can read, and a Rewriter, when set, may change the body of a
// run's model request (own replay: the earlier turn's history in front). What
// else differs on the wire (header names' case, their order, Host, hop-by-hop
// headers), each with its reason, is wireDiffs in wire_test.go, which fails
// on any other difference for every harness. Every reply comes back unchanged and streams
// as it arrives. A copy of each
// model call is read by the vendor's adapter and turned into events, after the
// reply has been handed on, so events never slow the agent down.
//
// Of a request's anthropic-beta header the gateway reads two facts, whether it
// carries the inline-tools beta and whether the per-turn-control one (Betas),
// and only those two yes or no go on, to the Rewriter.
//
// No header value reaches an event, an error message or a log, with two
// exceptions: the User-Agent's first token, and only when it has the shape
// name/version, which names the harness; and the vendor's plan usage, read
// only from the reply header names the call's harness's registry entry lists
// (harness.Plan) into numbers, times and one word (plan.go). Error messages use fixed wording,
// because Go's own error text can quote the header that caused it.
//
// net/http also writes some messages to Go's global logger, and those can quote
// a vendor reply's headers. A program that embeds the gateway should send that
// logger nowhere, as cmd/abgateway does.
package gateway

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/staysup/agentbus/tokenshape"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/staysup/agentbus/adapter"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/redact"
)

type Gateway struct {
	adapter adapter.Adapter
	proxy   *httputil.ReverseProxy
	run     string
	seq     atomic.Uint64
	now     func() time.Time
	queue   *queue
	bodies  *bodyQueue // nil unless KeepBodies was called
	rewrite Rewriter   // nil unless SetRewriter was called
	guard   Guard      // nil unless SetGuard was called
	refused refusals   // the refusal text of each refused call (guard.go)
	plans   planSeen   // the plan usage last stored (plan.go)
	// prompts, when set, reads a run turn's prompt (SetPrompts): the request
	// that carries it fixes the turn's line (offLine). Nil: no line is known,
	// so no call is off it.
	prompts func(session, turn string) (prompt string, found bool)
	prefix  string // cut from the vendor path before anything reads it (SetPrefix)
	// upWait: how long a call whose next hop refuses the connection is held
	// and tried again (SetUpstreamWait, waitUp); zero sends the error on.
	upWait time.Duration
	// sendExchange: each call's exchange goes upstream in ExchangeHeader
	// (SendExchange).
	sendExchange bool
	// credential, when set, is where each call gets its credential
	// (SetCredential); nil passes the agent's own on.
	credential Credential
	// own, when set, is the vendor a call of a turn on its tool's own login
	// goes to (SetOwnLogin, own.go), in place of upstream.
	own *url.URL
	// reads counts the credential reads made through holdThenRead, for the
	// test that every path reads one that way.
	reads atomic.Int64

	// logf is the service log, for why an upstream call failed; nil unless
	// SetLog was called.
	logf func(format string, args ...any)

	// open counts each run turn's exchanges not yet fully written: their
	// events delivered to the sink and their reply handed to the keeper.
	// Settle waits on it.
	openMu      sync.Mutex
	open        map[turnKey]int
	unconfirmed map[turnKey]bool // turns with an exchange whose writes were not confirmed
	opened      *sync.Cond
	// lines holds each run turn's line (offLine): the hash of the first
	// request of the turn that offered tools, and when the turn last called
	// (lineSeq).
	// Guarded by openMu.
	lines   map[turnKey]turnLine
	lineSeq uint64

	// finishing counts replies still being turned into events, so Close can
	// wait for them.
	mu        sync.Mutex
	closed    bool
	finishing sync.WaitGroup
}

// queueLimit bounds the event data waiting for a blocked output.
const queueLimit = 64 << 20

// forwarded are the headers ReverseProxy removes before Rewrite. The agent sent
// them, so they go on.
var forwarded = []string{"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"}

// credentialHeaders are the headers a credential, or an agent's placeholder
// for one, travels in. A call that goes with no credential
// (adapter.Call NoCredential) goes without them.
var credentialHeaders = []string{"Authorization", "X-Api-Key", "X-Goog-Api-Key"}

// secretName says a header or query parameter's name carries a credential:
// one of credentialHeaders, or a name redact.SecretName says carries one.
func secretName(name string) bool {
	return slices.Contains(credentialHeaders, name) || redact.SecretName(name)
}

// rememberCredentials adds each credential h and rawQuery carry
// (credentialValues), and each token of AgentBus inside one, to this
// process's known values (redact.Known), in memory only, so what it records
// has them hidden. Every credential a call carries is remembered before
// anything of the call is kept or recorded: serve does what the agent sent
// first, rememberSet what control's credential puts in its place as soon
// as it is read, Rewrite what goes on to the vendor, and rememberReply
// what the vendor's reply headers return (such as Set-Cookie).
// It reads the same list vendorGuard does, so a call the guard refuses never
// has a token kept that redaction did not learn first.
func rememberCredentials(h http.Header, rawQuery string) {
	vals, _ := credentialValues(h, rawQuery)
	for _, v := range vals {
		// The credential after a scheme ("Bearer sk-..."); a value with no
		// space is remembered whole.
		redact.Known.RememberHeader(v)
		redact.Known.Remember(tokenshape.Tokens(v)...)
	}
	// A value under redact.MinCredential is remembered with its name only,
	// so it is hidden beside that name and never as a bare word.
	for _, p := range credentialPairs(h, rawQuery) {
		redact.Known.RememberPair(p.name, p.sep, p.value)
	}
}

// rememberSet remembers the credential set puts on a call (control's, in the
// agent's placeholder's place), on a copy of the call's headers, so it is
// known before the call is kept or recorded.
func rememberSet(r *http.Request, set func(http.Header)) {
	if set == nil {
		return
	}
	h := r.Header.Clone()
	set(h)
	rememberCredentials(h, "")
}

// New returns a gateway that forwards to upstream, such as https://api.anthropic.com.
func New(upstream *url.URL, a adapter.Adapter, sink event.Sink) *Gateway {
	g := &Gateway{adapter: a, run: runID(), now: time.Now, open: map[turnKey]int{},
		unconfirmed: map[turnKey]bool{}, lines: map[turnKey]turnLine{}}
	g.opened = sync.NewCond(&g.openMu)
	g.queue = newQueue(sink, queueLimit, g.dropped)
	// The upstream's own query is part of every call it sends: its
	// credentials are learned now, before any call is kept (review r5).
	if upstream != nil {
		rememberCredentials(nil, upstream.RawQuery)
	}

	// The default transport asks for gzip when the agent did not, and then
	// decompresses the reply, so the agent would get different bytes.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	// HTTP/1.1, the version every harness speaks to the gateway: Go's
	// transport would speak HTTP/2 to an https vendor, so the vendor got
	// another protocol than the harness sent (wire_test.go). Claude Code
	// speaks HTTP/1.1 to api.anthropic.com itself.
	transport.Protocols = new(http.Protocols)
	transport.Protocols.SetHTTP1(true)
	// The clone brings the default transport's TLS offer of h2 along, and
	// Protocols does not take it back: a vendor that picks h2 would then get
	// HTTP/1.1 on an HTTP/2 connection, and every call would fail (Go 1.27.5,
	// 2026-12-28; found in review).
	if transport.TLSClientConfig == nil {
		transport.TLSClientConfig = new(tls.Config)
	}
	transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
	// Each call has a connection to itself while it runs, so as many idle ones
	// are kept to a host as in all, in place of Go's two.
	transport.MaxIdleConnsPerHost = transport.MaxIdleConns

	g.proxy = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			// A call of a turn on its tool's own login goes to the vendor,
			// never to the next hop the gateway was made with (own.go).
			to := upstream
			_, own := ownOf(r.In.Context())
			if own {
				to = g.own
			}
			r.SetURL(to)
			rl := relayedOf(r.In.Context())
			// ReverseProxy drops query parts it cannot parse before Rewrite,
			// so the agent's query is put back, after the upstream's own.
			switch {
			case to.RawQuery == "":
				r.Out.URL.RawQuery = r.In.URL.RawQuery
			case r.In.URL.RawQuery == "":
				r.Out.URL.RawQuery = to.RawQuery
			default:
				r.Out.URL.RawQuery = to.RawQuery + "&" + r.In.URL.RawQuery
			}
			// A relayed call's hops are the runner's, not the agent's: they
			// stay here, as control's relay always kept them.
			if rl == nil {
				for _, h := range forwarded {
					if v, ok := r.In.Header[h]; ok {
						r.Out.Header[h] = v
					}
				}
			}
			// The one header not passed on. With the agent's Accept-Encoding,
			// Anthropic answered a 429 in br, which the gateway cannot read, so
			// the error text was lost (Claude Code 2.1.318, 2026-11-05). Without
			// it the vendor replies in identity, which the agent can always
			// read. LiteLLM never forwards it to Anthropic either. A vendor that
			// compresses anyway still goes through decode.
			r.Out.Header.Del("Accept-Encoding")
			// The exchange and edited headers are the gateways' own: whatever
			// the agent sent under them goes nowhere, and a vendor never gets
			// them.
			r.Out.Header.Del(ExchangeHeader)
			r.Out.Header.Del(EditedHeader)
			r.Out.Header.Del(LineHeader)
			ex, ok := r.In.Context().Value(exchangeKey{}).(*exchange)
			switch {
			case ok && ex.call.NoCredential:
				// A call that goes with no credential: control adds none, and
				// the agent's placeholder goes too — unless the next hop is
				// control's relay (this gateway sends the exchange to it), which
				// needs the turn's token to know the turn and strips it before
				// the vendor itself.
				if !(g.sendExchange && rl == nil && !own) {
					for _, h := range credentialHeaders {
						r.Out.Header.Del(h)
					}
				}
			default:
				if rl != nil && rl.Header != nil {
					rl.Header(r.Out.Header)
				}
				// Send puts the credential on the copy it sends: the
				// agent's stand-in goes here, so nothing on its way carries
				// it.
				if rl != nil && rl.Send != nil {
					for _, h := range credentialHeaders {
						r.Out.Header.Del(h)
					}
				}
				if c := credOf(r.In.Context()); c != nil && c.header != nil {
					c.header(r.Out.Header)
				}
			}
			if ok && g.sendExchange && rl == nil && !own {
				r.Out.Header.Set(ExchangeHeader, ex.id)
				if v := editedValue(ex.edited, ex.changed); v != "" {
					r.Out.Header.Set(EditedHeader, v)
				}
				if ex.offLine {
					r.Out.Header.Set(LineHeader, LineOff)
				}
			}
			rememberCredentials(r.Out.Header, r.Out.URL.RawQuery)
		},
		Transport:      rememberReply{refuser{waitUp{g: g, next: vendorGuard{g: g, next: relaySend{next: transport}}}}},
		FlushInterval:  -1,
		ModifyResponse: g.modifyResponse,
		ErrorHandler:   g.errorHandler,
		// Its messages can quote header and trailer values.
		ErrorLog: log.New(io.Discard, "", 0),
	}
	return g
}

// Rewriter may change the body of a model request of a run's turn, a request
// whose base URL names its turn, before it goes on. It gets the body decoded,
// and of the request's headers two yes or no: which of the betas that parts of
// an earlier process's messages need it carries (Betas). A caller with no
// request headers to read passes both as true, which takes nothing out.
type Rewriter interface {
	Rewrite(session, turn string, body []byte, betas Betas) Rewrite
}

// Betas is what a request's anthropic-beta header lines say that own replay
// needs: which parts of an earlier process's messages the API takes.
type Betas struct {
	// InlineTools: tool_addition blocks ("inline-tools-2026-09-15").
	InlineTools bool
	// TurnControl: an output_config on a message
	// ("per-turn-control-2026-07-01").
	TurnControl bool
}

// betasOf reads them by name without the date, as Claude Code sends them: each
// one of the header's comma-separated values. Seen on 2.1.358 (2026-12-25, a
// local listener): a turn's requests carry both, one that announces no tool
// too, and the one sent again after several 400s carries neither. The header
// goes on to the vendor unchanged, and nothing else of it is kept.
func betasOf(h http.Header) Betas {
	var b Betas
	for _, line := range h.Values("Anthropic-Beta") {
		for v := range strings.SplitSeq(line, ",") {
			v = strings.TrimSpace(v)
			b.InlineTools = b.InlineTools || strings.HasPrefix(v, "inline-tools-")
			b.TurnControl = b.TurnControl || strings.HasPrefix(v, "per-turn-control-")
		}
	}
	return b
}

// Rewrite is a Rewriter's answer.
type Rewrite struct {
	// Body is the request to send in place of the agent's. Nil sends the
	// agent's unchanged.
	Body []byte
	// Replayed goes on the request's model.requested.
	Replayed int
	// Header, when set with Body, edits the headers that go on with Body,
	// such as codex's thread id (own replay). It never reads a value into an
	// event or a log.
	Header func(http.Header)
	// Refuse, when set, answers the agent with it and sends nothing to the
	// vendor. Events then say why.
	Refuse *Refusal
	// Events are emitted for the exchange, before model.requested.
	Events []event.Event
	// Edited names what the Rewriter changed in the agent's request, each
	// one word of a fixed list (EditedNotes, EditedHistory). It goes on the
	// call's model.responded, and to control's relay in EditedHeader.
	Edited []string
	// Changed counts what the Rewriter left out of the request, nil for
	// nothing. It goes on the call's model.requested, and to control's
	// relay in EditedHeader.
	Changed *event.ReplayChanged
	// Replied, when set, is called once the call's fate is known: with the
	// vendor's status when its reply begins, or 0 when no vendor answered
	// (the vendor could not be reached, the agent closed the call, the reply
	// could not be read). The events it returns are emitted for the
	// exchange.
	Replied func(status int) []event.Event
}

// Refusal is an answer the gateway gives in the vendor's place.
type Refusal struct {
	Status      int
	ContentType string
	Body        []byte
}

// SetRewriter sets the Rewriter. Call it before serving.
func (g *Gateway) SetRewriter(r Rewriter) { g.rewrite = r }

// SetPrompts sets where the gateway reads a run turn's prompt, the words its
// agent was started with (its turn.started's context and text, as own replay
// reads them): the first request of the turn that offers tools and carries
// them fixes the turn's line (offLine). found is false when the prompt cannot
// be read; the turn then has no line, and no call is off it. Call it before
// serving, on the gateway the agent calls; control's relay takes the
// runner's word instead (LineHeader).
func (g *Gateway) SetPrompts(f func(session, turn string) (prompt string, found bool)) { g.prompts = f }

// SetPrefix makes the gateway serve the vendor's paths under prefix, such as
// /openrouter: /openrouter/v1/messages is read and forwarded as
// /v1/messages. A path not under it is forwarded unchanged. Call it before
// serving.
func (g *Gateway) SetPrefix(prefix string) { g.prefix = prefix }

// SetLog gives the gateway the service log, for what an event cannot hold:
// why an upstream call failed. A line holds ids, Go error types and fixed
// words, never a header, a body or Go's error text. Call it before serving.
func (g *Gateway) SetLog(logf func(format string, args ...any)) { g.logf = logf }

func runID() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

type exchange struct {
	id      string
	session string
	client  string
	turn    string
	start   time.Time
	// probe: the adapter marked the request as the harness's own check, so
	// every event of the exchange carries Probe.
	probe bool
	// side: the request is a side call (sideCall, or offLine), so every
	// event of the exchange carries Side, and its reply ends no turn.
	side bool
	// offLine: the request offers tools off the turn's line (offLine, or the
	// runner's word in LineHeader). A runner's gateway says so to control's
	// relay.
	offLine bool
	// replaced: the run turn's replaced tools (Guard.Replaced), refused in
	// the reply.
	replaced []harness.Replacement
	// edited: what AgentBus changed in the harness's request (Rewrite's
	// Edited, or a relayed call's EditedHeader), put on model.responded.
	edited []string
	// changed: what own replay left out of it (Rewrite's Changed, or a
	// relayed call's EditedHeader), put on model.requested.
	changed *event.ReplayChanged
	// relayed: control's relay took the call for a runner's turn
	// (ServeRelayed).
	relayed bool
	// checked: the call gets a credential of control's, so its reply passes
	// on only in a format call reads (recorded.go). call is the adapter's
	// Call it is, service when not a model call (vendor.called).
	checked bool
	call    adapter.Call
	// name is the call's method and vendor path, for call.refused and
	// vendor.called (callName).
	name string
	// model is the model the call's path names (adapter.Call.Model), or
	// "": the record's model for the call when its path names one.
	model string
	// signin: whose plan the call is on, or zero (plan.go).
	signin Signin
	// secret is the name of the secret a relayed call is sent with
	// (Relayed.Secret), or "": its model.requested names it.
	secret string
	// own: the call is of a turn on its tool's own login, sent to the
	// vendor with the agent's own credential and recorded here (own.go).
	// runTurn is the turn its path names, which its plan readings carry.
	own     bool
	runTurn string

	// unknowns keeps each schema.unexpected shape once per exchange, and at
	// most adapter.MaxUnexpected, across the request and the reply.
	mu       sync.Mutex
	unknowns adapter.Unknowns

	// release, set for a run turn's exchange, marks it fully written. It
	// runs once, however many paths reach it.
	releaseOnce sync.Once
	release     func(confirmed bool)

	// replied is the rewrite's Replied, called once (answered).
	repliedOnce sync.Once
	replied     func(status int) []event.Event
}

// done marks the exchange as finished, once. confirmed false means the
// gateway could not confirm its writes (a barrier could not be queued).
func (ex *exchange) done(confirmed bool) {
	if ex.release != nil {
		ex.releaseOnce.Do(func() { ex.release(confirmed) })
	}
}

// answered tells the exchange's rewrite how the call went, once (Rewrite.Replied).
func (g *Gateway) answered(ex *exchange, status int) {
	if ex.replied == nil {
		return
	}
	ex.repliedOnce.Do(func() { g.emit(ex, ex.replied(status)) })
}

type exchangeKey struct{}

// turnKey names a run's turn: its session and the turn its base URL names.
type turnKey struct{ session, turn string }

// hold counts the run turn (session, turn) as open until the returned func
// runs.
func (g *Gateway) hold(session, turn string) func() {
	k := turnKey{session, turn}
	g.openMu.Lock()
	g.open[k]++
	g.openMu.Unlock()
	return func() {
		g.openMu.Lock()
		if g.open[k]--; g.open[k] <= 0 {
			delete(g.open, k)
		}
		g.openMu.Unlock()
		g.opened.Broadcast()
	}
}

// track counts a run turn's exchange as open until ex.done.
func (g *Gateway) track(ex *exchange, session, turn string) {
	k := turnKey{session, turn}
	g.openMu.Lock()
	g.open[k]++
	g.openMu.Unlock()
	ex.release = func(confirmed bool) {
		g.openMu.Lock()
		if g.open[k]--; g.open[k] <= 0 {
			delete(g.open, k)
		}
		if !confirmed {
			g.unconfirmed[k] = true
		}
		g.openMu.Unlock()
		g.opened.Broadcast()
	}
}

// Settle waits until every model call of the run turn (session, turn) that
// reached the gateway is fully written: its events delivered to the sink and
// its reply handed to the reply keeper. The child's exit does not mean that:
// a reply's events are written off the reply's path, after the agent already
// has its last bytes, so they can land after the agent has exited. A service
// that stores a turn's end calls Settle first, so a reader that sees the end
// sees all of the turn's calls. It reports false when it gives up after
// timeout, and when an exchange's writes could not be confirmed because a
// queue was full (flushed): the caller must then not treat the turn as whole.
func (g *Gateway) Settle(session, turn string, timeout time.Duration) bool {
	k := turnKey{session, turn}
	// The deadline is set before the timer, so the timer never fires before
	// it, and the timer broadcasts holding openMu, so its wakeup cannot fall
	// between the deadline check and Wait (a lost wakeup left Settle, and
	// with it run.ended and shutdown, waiting on a stalled sink for
	// ever).
	deadline := time.Now().Add(timeout)
	timer := time.AfterFunc(time.Until(deadline), func() {
		g.openMu.Lock()
		g.opened.Broadcast()
		g.openMu.Unlock()
	})
	defer timer.Stop()
	g.openMu.Lock()
	defer g.openMu.Unlock()
	for g.open[k] > 0 {
		if !time.Now().Before(deadline) {
			return false
		}
		g.opened.Wait()
	}
	// An exchange whose writes could not be confirmed leaves the turn
	// unsettled: reporting it settled would let a reader take a turn with
	// missing calls for a whole one.
	if g.unconfirmed[k] {
		delete(g.unconfirmed, k)
		return false
	}
	return true
}

// flushed calls f once everything already handed to the event queue and the
// body queue has been delivered. A barrier is bounded like the queue's own
// entries; one that cannot be queued is not waited for, and f gets false:
// the writes could not be confirmed. At most one waiter runs per queued
// barrier, so the waiters are bounded too.
func (g *Gateway) flushed(f func(confirmed bool)) {
	var n sync.WaitGroup
	var failed atomic.Bool
	n.Add(1)
	if !g.queue.barrier(n.Done) {
		failed.Store(true)
		n.Done()
	}
	if g.bodies != nil {
		n.Add(1)
		if !g.bodies.barrier(n.Done) {
			failed.Store(true)
			n.Done()
		}
	}
	go func() { n.Wait(); f(!failed.Load()) }()
}

var (
	sessionID   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	productName = regexp.MustCompile(`^[A-Za-z0-9._-]{1,32}/[A-Za-z0-9._+-]{1,32}$`)
)

// SplitSession reads an optional /s/<session> prefix from the escaped path, so
// that %2F and %2e in the rest stay encoded, and after it an optional
// /t/<turn>. Each session gets its own base URL, because the traffic alone
// does not say which session it belongs to. A run's base URL also names its
// turn, /s/<session>/t/<turn>, so every model call of the run belongs to that
// turn whatever its conversation holds. session is empty when the path has no
// valid prefix; rest is then the whole path. turn is empty without a valid
// /t/<turn>. A router in front of several gateways uses it to read the vendor
// path the gateway will see.
func SplitSession(escaped string) (session, turn, rest string) {
	tail, ok := strings.CutPrefix(escaped, "/s/")
	if !ok {
		return "", "", escaped
	}
	id, after, _ := strings.Cut(tail, "/")
	if !sessionID.MatchString(id) {
		return "", "", escaped
	}
	rest = "/" + after
	if t, ok := strings.CutPrefix(rest, "/t/"); ok {
		tid, after2, _ := strings.Cut(t, "/")
		if sessionID.MatchString(tid) {
			turn, rest = strings.Clone(tid), "/"+after2
		}
	}
	// Copied: every event keeps the id, and a substring would keep the whole
	// request path in memory with it.
	return strings.Clone(id), turn, rest
}

// clientName keeps the User-Agent's first token, such as "claude-cli/2.1.318",
// and only when it has that shape. It is copied, because a substring would
// keep the whole header in memory for as long as the event lives.
func clientName(ua string) string {
	name, _, _ := strings.Cut(ua, " ")
	if productName.MatchString(name) {
		return strings.Clone(name)
	}
	return ""
}

// DefaultSession is the session of a request without /s/<session>. It is a
// real id, so a cockpit can name it: /s/default and the bare path are the same
// session.
const DefaultSession = "default"

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	session, runTurn, rest := SplitSession(r.URL.EscapedPath())
	if session != "" {
		path, err := url.PathUnescape(rest)
		if err != nil {
			http.Error(w, "gateway: the path is not validly encoded", http.StatusBadRequest)
			return
		}
		r.URL.Path, r.URL.RawPath = path, rest
	} else {
		session = DefaultSession
	}
	if g.prefix != "" {
		if p, ok := strings.CutPrefix(r.URL.Path, g.prefix); ok && strings.HasPrefix(p, "/") {
			r.URL.Path = p
			if r.URL.RawPath != "" {
				r.URL.RawPath = strings.TrimPrefix(r.URL.RawPath, g.prefix)
			}
		}
	}
	g.serve(w, r, session, runTurn)
}

// serve records and forwards a call of session, and of the run turn runTurn
// when it is set; r's path is the vendor's.
func (g *Gateway) serve(w http.ResponseWriter, r *http.Request, session, runTurn string) {
	// A query escaped past what is read cannot be known to hold no token,
	// nor be learned by redaction: refused before anything is kept (review
	// r11). This reads only what the agent sent, never what goes on. A
	// refused call keeps nothing but its method and path (refuseCall), so
	// nothing it carries is remembered.
	if _, readable := credentialValues(nil, r.URL.RawQuery); !readable {
		g.refuseCall(w, r, session, runTurn, relayedOf(r.Context()) != nil, vendorUnreadable)
		return
	}
	rl := relayedOf(r.Context())
	// What a call carries is remembered (redact.Known) before anything of it
	// is read, kept or recorded, but only once the call is the turn's: a
	// call this gateway checks is remembered when the check takes it (its
	// turn's own login, or its turn's stand-in), never when it is refused.
	// The set is bounded, so values remembered from refused calls could push
	// out what a running turn was handed (reported privately 2026-12-17).
	turnChecked := g.credential.Read != nil && rl == nil
	if !turnChecked {
		rememberCredentials(r.Header, r.URL.RawQuery)
	}
	own := false
	if turnChecked {
		// One rule per call, by the turn its path names: a turn on its tool's
		// own login sends its calls to the vendor with the agent's own
		// credential, and this gateway records them (own.go); any other
		// turn's call must carry that turn's stand-in, for control's relay.
		// Held open before it is asked, so a turn whose agent ended (its
		// own login closed, then its calls settled: runner.CloseOwnLogin)
		// either waits for this call or never lets it through. Asked first,
		// a call could pass the question, then the settle, and reach the
		// vendor after the turn's record was sent.
		release := func() {}
		if runTurn != "" {
			release = g.hold(session, runTurn)
		}
		si, ok := g.ownTurn(session, runTurn)
		if !ok {
			release()
		} else {
			own = true
			rememberCredentials(r.Header, r.URL.RawQuery)
			r = r.WithContext(context.WithValue(r.Context(), ownKey{}, si))
			// Held to the end, as a call that reads a credential is
			// (holdThenRead): the turn's end is not stored while its body is
			// still being read.
			defer release()
			// The one rule a credential of control's follows holds for the
			// tool's own: it goes only on a call the adapter records. Any
			// other is refused, sent nowhere and recorded (recorded.go), so
			// no call of the turn reaches the vendor unrecorded.
			if why := g.unrecorded(r); why != "" {
				g.refuseCall(w, r, session, runTurn, false, ownUnrecorded)
				return
			}
		}
	}
	if turnChecked && !own {
		// The call is the token's turn's, or it is answered here and goes
		// nowhere: no hold, no event, no rewrite, no vendor, and nothing it
		// carries remembered.
		if f := g.credential.Turn(r, session, runTurn); f != nil {
			_ = r.Body.Close()
			if f.ContentType != "" {
				w.Header().Set("Content-Type", f.ContentType)
			}
			w.WriteHeader(f.Status)
			_, _ = w.Write(f.Body)
			return
		}
		rememberCredentials(r.Header, r.URL.RawQuery)
		// Only a call the adapter records gets the credential: any other
		// is refused, with the credential never read. Either way the turn
		// is held open first.
		var c credCall
		var refused string
		defer g.holdThenRead(session, runTurn, func() {
			if refused = g.unrecorded(r); refused != "" || !g.Credentialed(r.Method, r.URL.Path) {
				return
			}
			c.header, c.signin, c.refuse = g.credential.Read(r)
			rememberSet(r, c.header)
		})()
		if refused != "" {
			g.refuseCall(w, r, session, runTurn, false, refused)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), credKey{}, &c))
	}
	// An agent may first try a WebSocket on its model-call path, as codex-cli
	// 0.164.0 does with a GET and Upgrade on /backend-api/codex/responses
	// (2026-11-05). The gateway cannot read a WebSocket, so passing it on would
	// hide every model call. A 426 made codex fall back to a streamed POST,
	// which the gateway reads. Upgrades on other paths pass through.
	if r.Header.Get("Upgrade") != "" && adapter.Watches(g.adapter, http.MethodPost, r.URL.Path) {
		http.Error(w, "gateway: a WebSocket on the model-call path cannot be read; use a POST", http.StatusUpgradeRequired)
		return
	}
	call, _ := adapter.Find(g.adapter, r.Method, r.URL.Path)
	// A call on the tool's own login carries no credential of control's, so
	// it is not held to the adapter's list (recorded.go), as a gateway that
	// passes the agent's own sign-in on never was.
	checked := (rl != nil || g.credential.Read != nil) && !own
	if !adapter.Watches(g.adapter, r.Method, r.URL.Path) {
		// With a credential of control's only a call the adapter names gets
		// here (unrecorded): a service call, recorded by its status. A
		// service call on the tool's own login is recorded the same way.
		if (checked || own) && call.Service {
			g.serveService(w, r, session, runTurn, call)
			return
		}
		g.proxy.ServeHTTP(w, r)
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxDecoded+1))
	_ = r.Body.Close()
	if err != nil {
		if rl != nil {
			g.cutRequest(rl, r)
		}
		http.Error(w, "gateway: the request could not be read", http.StatusBadRequest)
		return
	}
	if len(body) > maxDecoded {
		// A body past the bound is refused here and sent nowhere, so one
		// oversized call fails without the gateway buffering it whole and
		// losing every turn it serves (443). The refusal is recorded under the
		// turn, so control can tell it from a call that never arrived.
		g.refuseOversized(w, r, session, runTurn, rl)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))

	id := fmt.Sprintf("x-%s-%d", g.run, g.seq.Add(1))
	if rl != nil && rl.Exchange != "" {
		id = rl.Exchange
	}
	ex := &exchange{
		id:      id,
		session: session,
		client:  clientName(r.UserAgent()),
		turn:    runTurn,
		start:   g.now(),
		relayed: rl != nil,
		checked: checked,
		call:    call,
		name:    callName(r),
		model:   call.Model(r.URL.Path),
		runTurn: runTurn,
	}
	if rl != nil {
		// The runner's gateway changed the call (EditedHeader); control's
		// record says so on its model.responded.
		ex.edited, ex.changed = rl.Edited, rl.Changed
	}
	g.signinOf(ex, r)
	if runTurn != "" {
		g.track(ex, session, runTurn)
	}
	// The adapter reads a decoded copy; the vendor gets the bytes the agent
	// sent. codex-cli 0.164.0 sends its requests with Content-Encoding: zstd
	// (2026-11-05).
	//
	// A request the gateway cannot read is refused here and sent nowhere: its
	// reply could not be guarded (guard.go). err is decode's own fixed wording.
	if plain, err := decode(r.Header.Get("Content-Encoding"), body, "request", false); err != nil {
		g.emit(ex, []event.Event{{Kind: event.ModelRequested, Error: err.Error()},
			{Kind: event.ModelResponded, Status: http.StatusBadRequest, Error: unreadableRequest}})
		g.flushed(ex.done)
		writeError(w, http.StatusBadRequest, unreadableRequest)
		return
	} else {
		// Read from the request now, so the reply's events, read later in the
		// background, carry this request's turn whatever happened meanwhile.
		// A run names its turn in its base URL, and every exchange of the run
		// belongs to it: the agent's own loop can send a conversation the hash
		// would read as a new turn, such as one codex compacted mid-turn. Other
		// traffic gets the hash of its conversation.
		if runTurn == "" {
			ex.turn = turnID(session, g.adapter.TurnBasis(plain))
		}
		// Whether the call is a side call (sideCall, offLine) is read once,
		// from the harness's own bytes, before anything could change or
		// refuse them: a side call that offers no tools goes on exactly as
		// the harness sent it, past the history fix and the rewriter both
		// (whose refusal, such as a store that could not be read, is for the
		// agent's own line only). The events are read again below whenever
		// the body was replaced. That is decided by who replaced it, never by
		// comparing bytes: a rewriter may edit the slice it was given in
		// place (Codex review, 2026-12-15).
		evs, evErr := g.adapter.RequestEvents(plain)
		replaced := false
		bare := false // a side call that offers no tools (sideCall)
		for _, e := range evs {
			bare = bare || (evErr == nil && sideCall(e))
		}
		// The turn's line is known where its prompt is, on the gateway the
		// agent calls: control's relay takes that gateway's word (LineHeader)
		// and keeps no line of its own, so a restart of control forgets none.
		if rl != nil {
			ex.offLine = rl.OffLine && !bare
		} else {
			ex.offLine = evErr == nil && runTurn != "" && g.offLine(session, runTurn, evs, plain)
		}
		ex.side = bare || ex.offLine
		// A call the guard refused earlier goes back to the model under its
		// real name, with the refusal as its output (guard.go). The vendor
		// then gets the body plain, as after a rewrite.
		// A relayed call was fixed by the runner's gateway already. A call
		// off the turn's line (offLine) offers tools, so the guard may have
		// refused one of its calls: it is fixed too.
		if fixed, ok := g.fixHistory(g.adapter.Vendor(), plain); ok && rl == nil && !bare {
			plain, replaced = fixed, true
			r.Body = io.NopCloser(bytes.NewReader(plain))
			r.ContentLength = int64(len(plain))
			r.Header.Del("Content-Encoding")
		}
		if g.guard != nil && runTurn != "" && rl == nil {
			ex.replaced = g.guard.Replaced(session, runTurn)
		}
		var replayed int
		// A call off the turn's line still goes to the rewriter, whose own
		// rule for the main thread passes it on unchanged (replay isMain),
		// so a main request is never sent without its history on this
		// gateway's word alone.
		if g.rewrite != nil && runTurn != "" && rl == nil && !bare {
			rw := g.rewrite.Rewrite(session, runTurn, plain, betasOf(r.Header))
			g.emit(ex, rw.Events)
			if rw.Refuse != nil {
				// The agent's own request is kept: it shows the layout the
				// rewriter could not use.
				g.keepBody(ex, plain)
				g.flushed(ex.done)
				w.Header().Set("Content-Type", rw.Refuse.ContentType)
				w.WriteHeader(rw.Refuse.Status)
				_, _ = w.Write(rw.Refuse.Body)
				return
			}
			ex.replied = rw.Replied
			ex.edited, ex.changed = rw.Edited, rw.Changed
			if rw.Body != nil {
				// What the vendor gets, sent plain: a compressed request is
				// decoded once and not compressed again.
				plain, replayed, replaced = rw.Body, rw.Replayed, true
				r.Body = io.NopCloser(bytes.NewReader(plain))
				r.ContentLength = int64(len(plain))
				r.Header.Del("Content-Encoding")
				if rw.Header != nil {
					rw.Header(r.Header)
				}
			}
		}
		g.keepBody(ex, plain)
		if replaced {
			evs, evErr = g.adapter.RequestEvents(plain)
		}
		if evErr != nil {
			g.emit(ex, []event.Event{{Kind: event.ModelRequested, Error: evErr.Error(), Replayed: replayed}})
		} else {
			for i, e := range evs {
				ex.probe = ex.probe || (e.Kind == event.ModelRequested && e.Probe)
				if e.Kind == event.ModelRequested {
					evs[i].Replayed = replayed
				}
			}
			// A probe starts no turn and has no turn id, a run's included.
			if ex.probe {
				ex.turn = ""
			}
			g.emit(ex, evs)
		}
	}
	g.proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), exchangeKey{}, ex)))
}

// turnID names a turn: "t_" and the first 16 hex characters of the SHA-256 of
// the session id and the adapter's turn basis. The session id holds no zero
// byte, so the separator keeps the two parts apart. No basis, no turn.
func turnID(session string, basis []byte) string {
	if basis == nil {
		return ""
	}
	h := sha256.New()
	h.Write([]byte(session))
	h.Write([]byte{0})
	h.Write(basis)
	return "t_" + hex.EncodeToString(h.Sum(nil))[:16]
}

// rememberReply remembers every credential header of each reply
// (Set-Cookie, X-Api-Key, Authorization, a header Connection names) as the
// transport returns it: the one place the reply's headers are whole, before
// anything of it is read, kept or recorded, on unwatched and service paths
// too. ReverseProxy removes the hop-by-hop headers (one Connection names,
// Proxy-Authorization) before ModifyResponse runs, so a credential in one,
// echoed in the body, was never learned there (Codex review, 2026-12-12).
type rememberReply struct{ next http.RoundTripper }

func (t rememberReply) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(req)
	if resp != nil {
		rememberCredentials(resp.Header, "")
	}
	return resp, err
}

func (g *Gateway) modifyResponse(resp *http.Response) error {
	// chatgpt.com streams codex's reply with no Content-Type. Go's server
	// would then add one it guessed from the first bytes, "text/plain;
	// charset=utf-8", and the runner's gateway would read the stream as one
	// JSON body and record no reply (2026-11-11). A nil value keeps the
	// header out of a relayed reply, as the vendor sent it.
	if rl := relayedOf(resp.Request.Context()); rl != nil {
		if _, ok := resp.Header["Content-Type"]; !ok {
			rl.w.Header()["Content-Type"] = nil
		}
	}
	ex, ok := resp.Request.Context().Value(exchangeKey{}).(*exchange)
	if !ok {
		return nil
	}
	// A reply to a call with a credential of control's passes on only in a
	// format the adapter reads; any other is answered by errorHandler.
	if ex.checked && !readable(ex.call, resp.Header) {
		return errUnreadable
	}
	g.answered(ex, resp.StatusCode)
	if ex.call.Service {
		if q := quotaOf(ex); q != nil && resp.StatusCode == http.StatusOK {
			if err := g.readQuota(ex, q, resp); err != nil {
				return err
			}
		}
		g.serviceReplied(ex, resp.StatusCode)
		return nil
	}
	g.readPlan(ex, resp.Header)
	status, header := resp.StatusCode, resp.Header.Clone()
	// The guard reads the reply as the vendor sent it. The vendor is asked
	// for no encoding (Accept-Encoding is dropped); a reply compressed anyway
	// is not guarded.
	guarded := false
	if len(ex.replaced) > 0 && !ex.probe && status == http.StatusOK {
		switch strings.ToLower(strings.TrimSpace(header.Get("Content-Encoding"))) {
		case "", "identity":
			guarded = true
		}
	}
	start := func(raw []byte, cut, over bool) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.closed {
			ex.done(false)
			return
		}
		g.finishing.Add(1)
		// Off the reply's path: the agent gets its last bytes now.
		go func() {
			defer g.finishing.Done()
			g.finish(ex, status, header, raw, cut, over)
		}()
	}
	// A guarded reply's exchange finishes once the tee has the whole copy and
	// the guard has emitted its refusals, whichever comes last: the tee sees
	// the end of the reply before the guard reads it, and Settle must not
	// report the turn whole while a tool.refused is still to come.
	finish, guardEnd := start, func(error) {}
	if guarded {
		var (
			mu      sync.Mutex
			waiting = 2
			rawCopy []byte
			wasCut  bool
			wasOver bool
			// The guard stopped the reply for its size (frame or retained
			// data past the bound). The tee may hold the whole reply, so its
			// copy is not evidence the agent got it: the call fails like a
			// copy past the bound, independently of the tee's own over flag.
			guardOver bool
		)
		arrive := func() {
			mu.Lock()
			waiting--
			last := waiting == 0
			raw, cut, over := rawCopy, wasCut, wasOver || guardOver
			mu.Unlock()
			if last {
				start(raw, cut, over)
			}
		}
		finish = func(raw []byte, cut, over bool) {
			mu.Lock()
			rawCopy, wasCut, wasOver = raw, cut, over
			mu.Unlock()
			arrive()
		}
		var once sync.Once
		guardEnd = func(err error) {
			once.Do(func() {
				mu.Lock()
				guardOver = err == errTooLarge
				mu.Unlock()
				arrive()
			})
		}
	}
	resp.Body = &tee{rc: resp.Body, done: finish}
	if guarded {
		// The agent gets the reply with each refused call renamed; the
		// adapter reads the tee, so it sees the calls as the model wrote them.
		resp.Body = g.guardReply(ex, resp.Body, guardEnd)
		resp.Header.Del("Content-Length")
		resp.ContentLength = -1
	}
	return nil
}

// AgentClosed is the error of a model call the agent gave up on before the
// vendor's reply began: the agent closed its connection, as when its turn is
// stopped. Such a call has no status, since no vendor answered it.
const AgentClosed = "the agent closed the connection before the vendor replied"

// upstreamFailure describes a failed upstream call in fixed words. status is
// the one its model.responded carries: 502 for a vendor the gateway could not
// reach or read, none (0) for a call the agent itself closed.
func upstreamFailure(err error) (msg string, status int) {
	if errors.Is(err, context.Canceled) {
		// Not a vendor failure: before, this was stored as a 502, and the
		// next turn's note said the stopped turn's call "failed with status
		// 502" (acceptance soak, 2026-11-06).
		return AgentClosed, 0
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return Unreached, http.StatusBadGateway
	}
	if errors.As(err, &op) {
		return "the vendor could not be reached (" + op.Op + ")", http.StatusBadGateway
	}
	return "the vendor's reply could not be read", http.StatusBadGateway
}

// Unreached is the error a model call's model.responded carries when no
// connection to its vendor could be made (a failed dial: no address, the
// connection refused, no route), so nothing of the call was sent. Control
// reads it from the record: a turn that failed on such a call is continued
// once the vendor is back (queue/retry.go).
const Unreached = "the vendor could not be reached (dial)"

func (g *Gateway) errorHandler(w http.ResponseWriter, r *http.Request, err error) {
	ex, ok := r.Context().Value(exchangeKey{}).(*exchange)
	rl := relayedOf(r.Context())
	if ok {
		g.answered(ex, 0)
	}
	if ok && errors.Is(err, errUnreadable) {
		g.unreadableReply(w, ex)
		return
	}
	msg, status := upstreamFailure(err)
	class, reason := causeOf(err)
	// A call vendorGuard did not send: the agent and the record get its
	// fixed reason, 403 as for any call that gets no credential.
	var refused *errVendorRefused
	if errors.As(err, &refused) {
		msg, status, reason = refused.why, http.StatusForbidden, "refused"
	}
	// The cause goes to the service log, so a 502 can be traced; the agent
	// and the event get the fixed words. A call the agent closed is no
	// failure.
	if g.logf != nil && status != 0 {
		session, turn, exchange, after, via := "", "", "", int64(0), "agent"
		if rl != nil {
			session, turn, via = rl.Session, rl.Turn, "relay"
		}
		if ok {
			session, turn, exchange, after = ex.session, ex.turn, ex.id, g.now().Sub(ex.start).Milliseconds()
		}
		g.logf("gateway.upstream_failed vendor=%s prefix=%s via=%s session=%s turn=%s exchange=%s after_ms=%d class=%s reason=%s",
			g.adapter.Vendor(), g.prefix, via, session, turn, exchange, after, class, reason)
	}
	if ok {
		e := event.Event{Kind: event.ModelResponded, Status: status, Error: msg}
		if ex.call.Service {
			e.Kind, e.Call = event.VendorCalled, ex.name
		}
		g.emit(ex, []event.Event{e})
		g.flushed(ex.done)
	}
	if refused != nil {
		writeError(w, http.StatusForbidden, msg)
		return
	}
	if rl != nil {
		relayFailed(w, msg, reason)
		return
	}
	// The agent that closed its connection reads no reply; any other gets 502.
	http.Error(w, "gateway: "+msg, http.StatusBadGateway)
}

func (g *Gateway) finish(ex *exchange, status int, header http.Header, raw []byte, cut, over bool) {
	// Whatever path finish takes, the exchange is fully written once what it
	// handed to the queues is delivered.
	defer g.flushed(ex.done)
	latency := g.now().Sub(ex.start).Milliseconds()
	fail := func(msg string) {
		g.emit(ex, []event.Event{{Kind: event.ModelResponded, Status: status, LatencyMS: &latency, Error: msg}})
	}
	// The copy stopped at the bound, so the adapter never saw the reply whole.
	// A vendor that went on to a terminal event is not evidence of a reply the
	// agent got: the call fails rather than being recorded as a whole one.
	if over {
		fail(oversizedReply)
		return
	}
	// Adapters come from many authors. A broken one must not stop the gateway,
	// and every agent's model access with it.
	defer func() {
		if p := recover(); p != nil {
			fail(fmt.Sprintf("the %s adapter failed on this reply", g.adapter.Vendor()))
		}
	}()

	body, err := decode(header.Get("Content-Encoding"), raw, "reply", cut)
	if err != nil {
		fail(err.Error())
		return
	}
	g.keepReply(ex, status, header.Get("Content-Type"), body)
	evs, err := g.adapter.ResponseEvents(status, header.Get("Content-Type"), body)
	if err != nil {
		fail(err.Error())
		// Shapes the adapter saw before the error are still reported.
		var seen []event.Event
		for _, e := range evs {
			if e.Kind == event.SchemaUnexpected {
				seen = append(seen, e)
			}
		}
		g.emit(ex, seen)
		return
	}
	// A reply counts as cut only when the adapter could not see all of it. A
	// model.responded with a stop reason and no error means the adapter saw
	// the reply's end (Anthropic's message_stop, OpenAI's response.completed or
	// response.incomplete), so a body the client closed after that keeps every
	// event. codex-cli 0.164.0 stops reading after response.completed while
	// chatgpt.com keeps the stream open, so every codex reply ended in a close
	// (2026-11-05). An adapter that misses the end reports an error, and the
	// cut handling below stays.
	if cut {
		for _, e := range evs {
			if e.Kind == event.ModelResponded && e.StopReason != "" && e.Error == "" {
				cut = false
			}
		}
	}
	out := evs[:0]
	for _, e := range evs {
		// A reply cut off claims no tool call and no turn end. What it showed
		// of the vendor's shapes is still true, so schema.unexpected stays.
		if cut && e.Kind != event.ModelResponded && e.Kind != event.SchemaUnexpected {
			continue
		}
		// A probe exchange started no turn, so its reply claims no tool call
		// and no turn end, whatever it says: a quota check answered 200 with
		// end_turn would otherwise end a turn that never started. The adapter
		// sees only the reply, so the gateway, which keeps the request's probe
		// mark, decides. Shapes stay reported.
		if ex.probe && e.Kind != event.ModelResponded && e.Kind != event.SchemaUnexpected {
			continue
		}
		// A side call's reply is not the agent's: its end is not the turn's.
		if ex.side && e.Kind == event.TurnCompleted {
			continue
		}
		if e.Kind == event.ModelResponded {
			e.LatencyMS = &latency
			// A refusal's words are the vendor's, but for one of control's relay.
			if status != http.StatusOK && e.Error != "" && header.Get(ReplyHeader) != ReplyControl {
				e.ErrorOf = &event.ErrorOf{Author: event.ErrorService}
			}
			if cut {
				e.Error = strings.TrimPrefix(e.Error+"; the reply was cut off", "; ")
			}
		}
		out = append(out, e)
	}
	g.emit(ex, out)
}

// maxDecoded bounds a decompressed copy, the adapter's and nothing else: a
// small compressed body can expand without limit. It matches queueLimit and
// the largest stream line an adapter reads.
const maxDecoded = 64 << 20

// decode returns the body a copy holds, decompressed for the adapter. what is
// "request" or "reply", for the error wording. The traffic itself is never
// decoded.
//
// cut says the copy ended early. A compressed stream cut before its end (a
// gzip footer, a zstd frame end) fails to decode at the cut, yet the bytes
// before it may hold the whole reply: a client that stops reading after the
// terminal event leaves no footer. So for a cut copy, what decoded before the
// failure goes to the adapter, and the cut rule in finish decides from what
// the adapter saw. A complete copy that fails to decode is an error.
// unreadableRequest is what an agent is told, and the record says, when the
// gateway cannot read a request's body: it is refused, never sent on.
const unreadableRequest = "gateway: the request body could not be read, so it was not sent"

// oversizedRequest is what an agent is told when its request body is larger
// than maxDecoded: it is refused, never buffered whole and sent on.
const oversizedRequest = "gateway: the request body is larger than the gateway reads, so it was not sent"

// oversizedReply is what a call's record says when the vendor's reply grew
// past maxDecoded: the gateway stopped keeping its copy, so the call failed
// rather than being recorded from a partial reply.
const oversizedReply = "the vendor's reply is larger than the gateway reads, so the call failed"

// errTooLarge says a read hit its bound. A caller that reads a vendor reply
// or a quota answer fails that one call rather than filling memory with the
// rest of it.
var errTooLarge = errors.New("gateway: the body is larger than the gateway reads")

// readBounded reads r whole, but never more than limit bytes: a reply or a
// quota answer that grows without end is cut at the bound instead of filling
// memory. A body past the bound returns errTooLarge with the first limit
// bytes.
func readBounded(r io.Reader, limit int) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, int64(limit)+1))
	if len(b) > limit {
		return b[:limit], errTooLarge
	}
	return b, err
}

func decode(encoding string, raw []byte, what string, cut bool) ([]byte, error) {
	var r io.Reader
	var err error
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
		return raw, nil
	case "gzip":
		r, err = gzip.NewReader(bytes.NewReader(raw))
	case "deflate":
		r, err = zlib.NewReader(bytes.NewReader(raw))
	case "zstd":
		var zr *zstd.Decoder
		zr, err = zstd.NewReader(bytes.NewReader(raw), zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderMaxMemory(maxDecoded))
		if err == nil {
			defer zr.Close()
			r = zr
		}
	default:
		return nil, fmt.Errorf("the %s uses a content encoding the gateway cannot read", what)
	}
	if err != nil {
		return nil, fmt.Errorf("the compressed %s could not be decoded", what)
	}
	out, err := io.ReadAll(io.LimitReader(r, maxDecoded+1))
	if err != nil && !(cut && len(out) > 0) {
		return nil, fmt.Errorf("the compressed %s could not be decoded", what)
	}
	if len(out) > maxDecoded {
		return nil, fmt.Errorf("the %s decodes to more than %d MiB, more than the gateway reads", what, maxDecoded>>20)
	}
	return out, nil
}

// Close waits for replies already received to become events, delivers every
// queued event, then stops. Requests after Close still pass through, without
// events.
func (g *Gateway) Close() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	g.finishing.Wait()
	if g.bodies != nil {
		g.bodies.close()
	}
	g.queue.close()
}

// dropped builds the event that reports lost events.
func (g *Gateway) dropped(n int, sessions []string) event.Event {
	return event.Event{
		ID:          fmt.Sprintf("e-%s-%d", g.run, g.seq.Add(1)),
		Kind:        event.EventsDropped,
		Time:        g.now(),
		Vendor:      g.adapter.Vendor(),
		Dropped:     n,
		Sessions:    sessions,
		AllSessions: sessions == nil,
		Error:       "the event output did not keep up",
	}
}

func (g *Gateway) emit(ex *exchange, evs []event.Event) {
	for _, e := range evs {
		// A model call never starts a turn. A turn's turn.started is its
		// run's, written by the runner's engine with the person's words as
		// sent, before its agent started: a turn with a run is one that
		// ends with its child and that a stop reaches. A call that opened a
		// turn of its own would have neither, and read running for good.
		if e.Kind == event.TurnStarted {
			continue
		}
		if e.Kind == event.SchemaUnexpected {
			x, ok := ex.admit(e.Unexpected)
			if !ok {
				continue
			}
			e.Unexpected = &x
		}
		// One rule for every adapter: a call whose path names its model
		// (adapter.Call.Model) is recorded with that model, which is the
		// one the vendor runs. A reply that names its own model version
		// keeps it.
		switch {
		case ex.model == "":
		case e.Kind == event.ModelRequested:
			e.Model = ex.model
		case e.Kind == event.ModelResponded && e.Model == "":
			e.Model = ex.model
		}
		if e.Kind == event.ModelRequested && ex.secret != "" {
			e.Secret = ex.secret
		}
		if e.Kind == event.ModelRequested {
			e.ReplayChanged = ex.changed
		}
		if e.Kind == event.ModelResponded && len(ex.edited) > 0 {
			e.Edited = ex.edited
		}
		e.ID = fmt.Sprintf("e-%s-%d", g.run, g.seq.Add(1))
		e.Time = g.now()
		e.Session = ex.session
		e.Exchange = ex.id
		e.Vendor = g.adapter.Vendor()
		e.Client = ex.client
		e.Turn = ex.turn
		e.Probe = ex.probe
		e.Side = ex.side
		if ex.probe && ex.turn == "" {
			// The probe has no turn; its run names where it was made
			// (event.Event Run), whichever gateway records it.
			e.Run = ex.runTurn
		}
		g.queue.push(e)
	}
}

// sideCall is the first rule for a side call, the same for every API format
// (offLine is the other): a model request that offers the model no tools. An agent's own line always
// offers tools (its harness's, and AgentBus's on every turn of claude, codex
// and opencode), while what a harness asks beside it does not: Claude Code
// 2.1.341's auto-mode check of a command (claude-sonnet-5, its own system
// prompt, the transcript as one user message, max_tokens 64 then 8192, not
// streamed, no tools; seen 2026-12-15 against a local listener, and 2026-12-13
// in turn t_3ef57837010a04ee, about 22 checks each with a turn.completed),
// OpenCode's title call, a summary. Each adapter reads its own format's tools
// into tools_offered. A request the adapter could not read (Error) and the
// harness's probe (Probe) are not side calls.
func sideCall(e event.Event) bool {
	return e.Kind == event.ModelRequested && !e.Probe && e.Error == "" && len(e.ToolsOffered) == 0
}

// maxLines bounds the turns whose line a gateway keeps. A turn's line goes
// when its run ends (EndTurn), so only a turn whose end never reached the
// gateway stays on. At the bound the quarter of the lines least recently
// used, by the last call of their turn, is let go: a running turn calls the
// model more recently than those whose end the gateway never heard. A turn
// whose line went has it fixed again by its next call that carries its
// prompt (offLine).
const maxLines = 4096

// turnLine is a run turn's line (offLine) and when its turn last called.
type turnLine struct {
	sum [sha256.Size]byte
	seq uint64
}

// EndTurn lets the run turn (session, turn)'s line go (offLine): its agent
// has ended, so no call of its line comes after. Call it once the run has
// ended, never while it may still call the model: a call after it would set
// the line again.
func (g *Gateway) EndTurn(session, turn string) {
	g.openMu.Lock()
	delete(g.lines, turnKey{session, turn})
	g.openMu.Unlock()
}

// offLine is the other rule for a side call, the same for every API format:
// a request of a run turn that offers tools, on another line than the
// turn's. A turn's line (adapter Line: the system prompt, or the
// conversation's cache key where the format has one, read as own replay names
// the main thread) is fixed by its first request that offers tools and
// carries the turn's prompt as the person's words (adapter Prompted). That is
// what marks the agent's own line, whenever it calls: the person's message is
// what the agent was started with, and every request of its line carries it.
// Own replay fixes its main thread by the prompt too (replay isMain). Until
// the line is fixed, a request that offers tools without the prompt is off
// it: another program calling through the turn's gateway, such as a hook that
// runs before the agent's first request or a `claude -p` its shell runs,
// sends words of its own (issue #544, 2026-12-18: a hook's call made before
// the agent's first became the turn's line, and the agent's own calls side
// calls). Fixing the line by which request came first was that bug.
//
// The line is kept in memory, and a line let go (EndTurn, the bound, a
// restart) is fixed again by the agent's next request, which still carries
// the prompt; only a line compacted since cannot be, and its requests then
// read as off the line until the turn ends.
//
// The line is read from the harness's own bytes, before any rewrite. A probe,
// a request the adapter could not read, a call with no turn, and every call
// of a turn whose prompt cannot be read (no SetPrompts, no turn.started, an
// empty prompt) are never off the line.
func (g *Gateway) offLine(session, turn string, evs []event.Event, body []byte) bool {
	tools := false
	for _, e := range evs {
		if e.Kind == event.ModelRequested {
			tools = !e.Probe && e.Error == "" && len(e.ToolsOffered) > 0
		}
	}
	if !tools || g.prompts == nil {
		return false
	}
	line := sha256.Sum256(g.adapter.Line(body))
	k := turnKey{session, turn}
	if off, known := g.onLine(k, line); known {
		return off
	}
	prompt, found := g.prompts(session, turn)
	if !found || strings.TrimSpace(prompt) == "" {
		return false
	}
	if !g.adapter.Prompted(body, prompt) {
		return true
	}
	g.openMu.Lock()
	defer g.openMu.Unlock()
	if first, ok := g.lines[k]; ok {
		// Another request fixed it meanwhile.
		return first.sum != line
	}
	if len(g.lines) >= maxLines {
		seqs := make([]uint64, 0, len(g.lines))
		for _, l := range g.lines {
			seqs = append(seqs, l.seq)
		}
		slices.Sort(seqs)
		cut := seqs[len(seqs)/4]
		for o, l := range g.lines {
			if l.seq < cut {
				delete(g.lines, o)
			}
		}
	}
	g.lineSeq++
	g.lines[k] = turnLine{sum: line, seq: g.lineSeq}
	return false
}

// onLine compares line with turn k's line, when it is known: off says it is
// another. Each call of the turn makes its line new again, so the bound lets
// go of the lines least recently used.
func (g *Gateway) onLine(k turnKey, line [sha256.Size]byte) (off, known bool) {
	g.openMu.Lock()
	defer g.openMu.Unlock()
	first, ok := g.lines[k]
	if !ok {
		return false, false
	}
	g.lineSeq++
	g.lines[k] = turnLine{sum: first.sum, seq: g.lineSeq}
	return first.sum != line, true
}

// admit says whether a schema.unexpected shape is new to the exchange and
// within its bound, and returns it cleaned to names only, whichever adapter
// made it. One without a shape is never emitted.
func (ex *exchange) admit(x *event.Unexpected) (event.Unexpected, bool) {
	if x == nil {
		return event.Unexpected{}, false
	}
	c := adapter.Clean(*x)
	ex.mu.Lock()
	defer ex.mu.Unlock()
	return c, ex.unknowns.Admit(c)
}

// queue hands events to the sink from one goroutine, in the order they were
// pushed. push never waits on the sink, so a slow or blocked output never holds
// up an agent. Waiting events are bounded by size. Past the bound, new events
// are counted instead of kept, and one events.dropped event reports the count
// once the output takes events again.
type queue struct {
	mu      sync.Mutex
	cond    *sync.Cond
	pending []event.Event
	bytes   int
	limit   int
	lost    int
	lostIn  map[string]struct{} // the sessions of the lost events, at most maxLostSessions
	lostAll bool                // more sessions lost events than lostIn may hold
	report  func(n int, sessions []string) event.Event
	closed  bool
	done    chan struct{}
	sink    event.Sink

	// pushed and delivered count kept events; a barrier fires once
	// delivered reaches the pushed count it was set at.
	pushed, delivered uint64
	barriers          []queueBarrier
	// reporting counts lost events taken for an events.dropped report not
	// yet handed to the sink. A barrier waits for it as for q.lost, so it
	// never fires between the loss being taken and its report being
	// written.
	reporting int
}

type queueBarrier struct {
	at uint64
	f  func()
}

// barrier calls f once every event pushed before it has been handed to the
// sink, and any events.dropped report for events lost before it. A waiting
// barrier counts barrierSize bytes against the queue's bound, like an event;
// past the bound it is not queued and barrier reports false. f is then never
// called.
func (q *queue) barrier(f func()) bool {
	q.mu.Lock()
	if q.closed || (q.delivered >= q.pushed && q.lost == 0 && q.reporting == 0) {
		q.mu.Unlock()
		f()
		return true
	}
	if q.bytes+barrierSize > q.limit {
		q.mu.Unlock()
		return false
	}
	q.bytes += barrierSize
	q.barriers = append(q.barriers, queueBarrier{at: q.pushed, f: f})
	q.mu.Unlock()
	return true
}

// barrierSize is what a waiting barrier counts against a queue's byte bound:
// the fixed part an event counts.
const barrierSize = 512

// due takes the barriers that may fire. Called with q.mu held.
func (q *queue) due(all bool) []func() {
	var out []func()
	keep := q.barriers[:0]
	for _, b := range q.barriers {
		if all || (b.at <= q.delivered && q.lost == 0 && q.reporting == 0) {
			out = append(out, b.f)
			q.bytes -= barrierSize
		} else {
			keep = append(keep, b)
		}
	}
	q.barriers = keep
	return out
}

func newQueue(sink event.Sink, limit int, report func(int, []string) event.Event) *queue {
	q := &queue{sink: sink, limit: limit, report: report, done: make(chan struct{})}
	q.cond = sync.NewCond(&q.mu)
	go q.run()
	return q
}

// size approximates the memory an event holds: a fixed part plus every
// variable-length field.
func size(e event.Event) int {
	n := 512 + len(e.ID) + len(e.Session) + len(e.Exchange) + len(e.Vendor) + len(e.Client) +
		len(e.Turn) + len(e.Model) + len(e.Text) + len(e.StopReason) + len(e.Error) +
		len(e.ToolID) + len(e.ToolName) + len(e.ToolInput) + len(e.ToolOutput) +
		len(e.Harness) + len(e.Folder) + len(e.Hold) + len(e.ReplayFrom) + len(e.Continuity) +
		len(e.RecoveredFrom) + len(e.RecoveredReason) + len(e.Context) + len(e.Call)
	for _, s := range e.Sessions {
		n += 16 + len(s)
	}
	for _, s := range e.Unkept {
		n += 16 + len(s)
	}
	for _, t := range e.ToolsOffered {
		n += 16 + len(t)
	}
	if p := e.Plan; p != nil {
		n += len(p.Subscription) + len(p.Connection) + len(p.Window) + len(p.Status)
	}
	if u := e.Usage; u != nil {
		n += len(u.ServiceTier) + len(u.Speed) + len(u.InferenceGeo)
		for k := range u.ServerToolUse {
			n += 16 + len(k)
		}
	}
	return n
}

func (q *queue) push(e event.Event) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return
	}
	if n := size(e); q.bytes+n > q.limit {
		q.lost++
		q.noteLost(e.Session)
	} else {
		q.pending = append(q.pending, e)
		q.bytes += n
		q.pushed++
	}
	q.cond.Signal()
}

// maxLostSessions bounds the session names kept while events are being lost.
// The queue is full when it loses events, so this memory is outside its byte
// limit and needs its own bound: an agent can send any number of /s/<session>
// paths.
const maxLostSessions = 256

// maxLostSessionBytes bounds one kept name; a longer one counts as every
// session too.
const maxLostSessionBytes = 256

// noteLost records the session of a lost event. Past either bound, the report
// says every session instead of listing them. Called with q.mu held.
func (q *queue) noteLost(session string) {
	if q.lostAll {
		return
	}
	if _, ok := q.lostIn[session]; ok {
		return
	}
	if len(q.lostIn) >= maxLostSessions || len(session) > maxLostSessionBytes {
		q.lostAll, q.lostIn = true, nil
		return
	}
	if q.lostIn == nil {
		q.lostIn = map[string]struct{}{}
	}
	q.lostIn[session] = struct{}{}
}

func (q *queue) run() {
	defer close(q.done)
	defer func() {
		q.mu.Lock()
		fs := q.due(true)
		q.mu.Unlock()
		for _, f := range fs {
			f()
		}
	}()
	for {
		q.mu.Lock()
		for len(q.pending) == 0 && q.lost == 0 && !q.closed {
			q.cond.Wait()
		}
		if len(q.pending) == 0 && q.lost == 0 {
			q.mu.Unlock()
			return
		}
		// The batch stays counted in q.bytes until each event has been taken
		// by the sink, so a batch stuck behind a blocked output still counts.
		batch, lost, lostIn, lostAll := q.pending, q.lost, q.lostIn, q.lostAll
		q.pending, q.lost, q.lostIn, q.lostAll = nil, 0, nil, false
		q.reporting += lost
		q.mu.Unlock()
		for i, e := range batch {
			q.sink.Emit(e)
			batch[i] = event.Event{} // let the delivered event's memory go
			q.mu.Lock()
			q.bytes -= size(e)
			q.delivered++
			var fs []func()
			if lost == 0 {
				fs = q.due(false)
			}
			q.mu.Unlock()
			for _, f := range fs {
				f()
			}
		}
		if lost > 0 {
			var sessions []string // nil means every session: lostAll
			if !lostAll {
				sessions = make([]string, 0, len(lostIn))
				for s := range lostIn {
					sessions = append(sessions, s)
				}
				sort.Strings(sessions)
			}
			q.sink.Emit(q.report(lost, sessions))
			// Barriers set while events were being lost fire only once the
			// loss is reported, so a reader that waited sees the report.
			q.mu.Lock()
			q.reporting -= lost
			fs := q.due(false)
			q.mu.Unlock()
			for _, f := range fs {
				f()
			}
		}
	}
}

func (q *queue) close() {
	q.mu.Lock()
	q.closed = true
	q.cond.Signal()
	q.mu.Unlock()
	<-q.done
}

// tee passes a reply through untouched and keeps a copy, at most maxDecoded
// bytes of it. When the reply ends, or stops early, done gets the copy once,
// with cut set if it did not end cleanly and over set if the copy passed the
// bound, so the call fails instead of being recorded from a partial reply.
type tee struct {
	rc   io.ReadCloser
	buf  bytes.Buffer
	over bool
	once sync.Once
	done func(raw []byte, cut, over bool)
}

func (t *tee) Read(p []byte) (int, error) {
	n, err := t.rc.Read(p)
	if !t.over {
		if room := maxDecoded - t.buf.Len(); n > room {
			t.over = true
			if room > 0 {
				t.buf.Write(p[:room])
			}
		} else {
			t.buf.Write(p[:n])
		}
	}
	switch {
	case err == io.EOF:
		t.once.Do(func() { t.done(t.buf.Bytes(), false, t.over) })
	case err != nil:
		t.once.Do(func() { t.done(t.buf.Bytes(), true, t.over) })
	}
	return n, err
}

func (t *tee) Close() error {
	err := t.rc.Close()
	t.once.Do(func() { t.done(t.buf.Bytes(), true, t.over) })
	return err
}
