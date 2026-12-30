package gateway

// The gateway sends a harness's request on as the harness sent it. For every
// harness that makes model calls (harness.All, not NoModel), its request as
// it really writes it (testdata/wire/<name>.http) goes over a raw socket
// through a real Gateway to a raw stand-in upstream, on every way a call
// leaves: on its tool's own login to the vendor (own.go), in plain HTTP and
// over TLS, and through a runner's gateway to control's relay and from the
// relay to the vendor (relayed.go). What came in and what went out are
// compared as bytes: method, path and query, every header (name as written,
// value, how many times, order), the body and the HTTP version. Any
// difference not on wireDiffs fails, and so does an entry of wireDiffs that
// no request needs any more: the list only shrinks.

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/staysup/agentbus/adapter"
	"github.com/staysup/agentbus/adapter/anthropic"
	"github.com/staysup/agentbus/adapter/chatcompletions"
	"github.com/staysup/agentbus/adapter/gemini"
	"github.com/staysup/agentbus/adapter/openai"
	"github.com/staysup/agentbus/clock"
	"github.com/staysup/agentbus/credentials"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/testwait"
)

// A way a call leaves a gateway.
type wireWay string

const (
	// wayOwn: a turn on its tool's own login, to the vendor (own.go).
	wayOwn wireWay = "own login"
	// wayOwnTLS: the same, to a vendor over TLS.
	wayOwnTLS wireWay = "own login over TLS"
	// wayToRelay: a runner's gateway, to control's relay.
	wayToRelay wireWay = "to control's relay"
	// wayRelayVendor: through a runner's gateway and control's relay, to
	// the vendor, with control's credential in place of the agent's.
	wayRelayVendor wireWay = "through control's relay to the vendor"
)

var allWays = []wireWay{wayOwn, wayOwnTLS, wayToRelay, wayRelayVendor}

// wireDiff is one difference the gateway may make between what a harness
// sent and what goes on, on the ways listed, and why.
type wireDiff struct {
	what string // a difference as wireCompare names it
	ways []wireWay
	why  string
}

// wireDiffs is every difference allowed. An entry no request needs fails
// the test: remove it.
var wireDiffs = []wireDiff{
	{"drop Accept-Encoding", allWays, "with it Anthropic answered a 429 in br, which the gateway cannot read (decode reads gzip, deflate and zstd only); without it the vendor replies in identity (gateway.go, Rewrite)"},
	{"drop Connection", allWays, "a hop-by-hop header (RFC 9110 7.6.1): it is about the agent's connection to the gateway, and ReverseProxy drops it"},
	{"value Host", allWays, "the request goes to another host, and Host names it (RFC 9110 7.2)"},
	{"case", allWays, "Go's server reads each header name into its canonical form (b3 becomes B3), so the harness's spelling is gone before the gateway sees it; names are case-insensitive (RFC 9110 5.1)"},
	{"order", allWays, "Go's server keeps headers in a map, and its transport writes them sorted; the order of different names carries no meaning (RFC 9110 5.3)"},
	{"add " + ExchangeHeader, []wireWay{wayToRelay}, "the runner's gateway names the call's exchange to control's relay, which takes it off before the vendor (relayed.go)"},
	{"credential", []wireWay{wayRelayVendor}, "control's relay takes the agent's stand-in off and puts the key on (credentials.Call), in the header the key's harness.APIKey names"},
}

// wireAdapters is the adapter of each API format a fixture names, as
// cmd/agentbus wires them.
var wireAdapters = map[string]adapter.Adapter{
	harness.FormatAnthropic:       anthropic.Adapter{},
	harness.FormatOpenAI:          openai.Adapter{},
	harness.FormatGemini:          gemini.Adapter{},
	harness.FormatChatCompletions: chatcompletions.Adapter{},
}

// The invented key control's relay puts on in the test, in place of the
// agent's stand-in.
const wireControlKey = "sk-control-FAKE-wire-0123456789abcdef"

type rawHeader struct{ name, value string }

// wireRequest is a request as it was on the wire.
type wireRequest struct {
	method, target, proto string
	header                []rawHeader
	body                  []byte
}

// wireFixture is a harness's request as testdata/wire/<name>.http holds it.
type wireFixture struct {
	format string
	req    wireRequest
}

func TestGatewaySendsEachHarnessRequestAsSent(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join("testdata", "wire", "*.http"))
	stale := map[string]bool{}
	for _, f := range files {
		stale[strings.TrimSuffix(filepath.Base(f), ".http")] = true
	}
	type use struct {
		what string
		way  wireWay
	}
	used := map[use]bool{}
	cert, roots := wireCert(t)
	for _, h := range harness.All() {
		info := h.Info()
		delete(stale, info.Name)
		if info.NoModel {
			continue // it makes no model call, so nothing of it passes the gateway
		}
		fx, err := readWireFixture(info.Name)
		if err != nil {
			t.Errorf("%s: %v: a harness needs testdata/wire/%s.http, the request it really sends (see claude.http)", info.Name, err, info.Name)
			continue
		}
		ways := []wireWay{wayToRelay, wayRelayVendor}
		if harness.UsesLogin(info) {
			ways = append(ways, wayOwn, wayOwnTLS)
		}
		for _, way := range ways {
			t.Run(info.Name+"/"+string(way), func(t *testing.T) {
				out, strip := wireThrough(t, way, info, fx, cert, roots)
				if way == wayRelayVendor {
					wireOneCredential(t, info, out)
				}
				for _, d := range wireCompare(fx.req, out, strip, way) {
					if wireAllowed(d.what, way) {
						used[use{d.what, way}] = true
						continue
					}
					t.Errorf("the gateway changed the request, and no entry of wireDiffs allows it: %s (%s)", d.what, d.detail)
				}
			})
		}
	}
	for name := range stale {
		t.Errorf("testdata/wire/%s.http names no harness of the registry", name)
	}
	for _, d := range wireDiffs {
		for _, way := range d.ways {
			if !used[use{d.what, way}] {
				t.Errorf("wireDiffs allows %q on %q, and no request needs it there any more: take that way off the entry", d.what, way)
			}
		}
	}
}

func wireAllowed(what string, way wireWay) bool {
	for _, d := range wireDiffs {
		if d.what == what && slices.Contains(d.ways, way) {
			return true
		}
	}
	return false
}

// wireThrough sends fx's request over a raw socket through gateways set up
// for way, and returns what the raw stand-in at the far end got, and the
// path prefix the far end's path has in front of the vendor's.
func wireThrough(t *testing.T, way wireWay, info harness.Info, fx wireFixture, cert tls.Certificate, roots *x509.CertPool) (wireRequest, string) {
	t.Helper()
	a := wireAdapters[fx.format]
	var tlsConf *tls.Config
	if way == wayOwnTLS || way == wayRelayVendor {
		tlsConf = &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2", "http/1.1"}}
	}
	end := newRawEnd(t, tlsConf)
	switch way {
	case wayOwn, wayOwnTLS:
		g := New(mustURL(t, "http://127.0.0.1:9/relay/x"), a, &event.Memory{})
		g.SendExchange()
		g.SetCredential(Credential{
			Turn: func(*http.Request, string, string) *Refusal {
				t.Error("an own-login call was asked for a stand-in")
				return nil
			},
			Read: func(*http.Request) (func(http.Header), Signin, *Refusal) { return nil, Signin{}, nil },
			Own: func(session, turn string) (Signin, bool) {
				return Signin{Subscription: info.Name}, session == "s1" && turn == "t_own"
			},
		})
		g.SetOwnLogin(mustURL(t, end.url))
		if tlsConf != nil {
			// Only the roots: what the gateway offers a vendor over TLS is its own.
			gatewayTransport(t, g).TLSClientConfig.RootCAs = roots
		}
		srv := wireServe(t, g)
		sendWire(t, srv, fx.req, "/s/s1/t/t_own")
		return testwait.Recv(t, "the vendor's request", end.got), ""
	case wayToRelay:
		srv := wireServe(t, wireRunner(t, a, end.url+"/relay/x"))
		sendWire(t, srv, fx.req, "/s/s1/t/t_key/p/x")
		return testwait.Recv(t, "the relay's request", end.got), "/relay/x"
	default:
		// Control's relay, as jobs/relay.go serves it: the secret store puts
		// the key on a copy of the call and its own Sender sends it, to a
		// vendor over TLS that offers HTTP/2 too.
		relay := New(mustURL(t, end.url), a, &event.Memory{})
		store := &credentials.Files{Dir: filepath.Join(t.TempDir(), "secrets"), Record: func(credentials.Change) error { return nil }, Now: clock.Now}
		secret, err := credentials.ParseName("model/wire")
		if err != nil {
			t.Fatal(err)
		}
		key, err := credentials.NewValue([]byte(wireControlKey))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.Set(secret, key, credentials.Write{Expect: credentials.Expect{Any: true}}); err != nil {
			t.Fatal(err)
		}
		header := ""
		if info.APIKey != nil {
			header = info.APIKey.Header
		}
		via := credentials.NewSender(credentials.SenderOptions{DisableCompression: true,
			RootsPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]})})
		host := mustURL(t, end.url).Host
		send := func(req *http.Request) (resp *http.Response, err error) {
			err = store.Use(secret, credentials.Call{Req: req, Host: host, Header: header, Via: via, Reply: &resp})
			return resp, err
		}
		relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			relay.ServeRelayed(w, r, Relayed{Session: "s1", Turn: "t_key", Exchange: r.Header.Get(ExchangeHeader),
				Path: strings.TrimPrefix(r.URL.Path, "/relay/x"), Send: send})
		}))
		t.Cleanup(relay.Close)
		t.Cleanup(relaySrv.Close)
		srv := wireServe(t, wireRunner(t, a, relaySrv.URL+"/relay/x"))
		sendWire(t, srv, fx.req, "/s/s1/t/t_key/p/x")
		return testwait.Recv(t, "the vendor's request", end.got), ""
	}
}

// wireKeyHeader is the header control's relay puts info's key in, and its value.
func wireKeyHeader(info harness.Info) (name, value string) {
	if info.APIKey != nil && info.APIKey.Header != "" {
		return info.APIKey.Header, wireControlKey
	}
	return "Authorization", "Bearer " + wireControlKey
}

// wireOneCredential fails unless the vendor got control's key once, in its own
// header, and no other credential: wireCompare names any change to them as one
// allowed difference, so it does not see which.
func wireOneCredential(t *testing.T, info harness.Info, out wireRequest) {
	t.Helper()
	name, value := wireKeyHeader(info)
	n := 0
	for _, h := range out.header {
		if !slices.Contains(credentialHeaders, http.CanonicalHeaderKey(h.name)) {
			continue
		}
		if n++; !strings.EqualFold(h.name, name) || h.value != value {
			t.Errorf("the vendor got a credential in %s that is not control's key in %s", h.name, name)
		}
	}
	if n != 1 {
		t.Errorf("the vendor got %d credential headers, not one", n)
	}
}

// wireRunner is a runner's gateway for a turn on a key, as cmd/agentbus
// wires one under a prefix: each call goes to upstream, control's relay.
func wireRunner(t *testing.T, a adapter.Adapter, upstream string) *Gateway {
	g := New(mustURL(t, upstream), a, &event.Memory{})
	g.SendExchange()
	g.SetPrefix("/p/x")
	g.SetCredential(Credential{
		Turn: func(*http.Request, string, string) *Refusal { return nil },
		Read: func(*http.Request) (func(http.Header), Signin, *Refusal) { return nil, Signin{}, nil },
		Own:  func(string, string) (Signin, bool) { return Signin{}, false },
	})
	return g
}

func wireServe(t *testing.T, g *Gateway) string {
	srv := httptest.NewServer(g)
	t.Cleanup(g.Close)
	t.Cleanup(srv.Close)
	return srv.Listener.Addr().String()
}

func mustURL(t *testing.T, s string) *url.URL {
	u, err := url.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// gatewayTransport is the http.Transport at the bottom of g's proxy.
func gatewayTransport(t *testing.T, g *Gateway) *http.Transport {
	rt := g.proxy.Transport
	for {
		switch x := rt.(type) {
		case rememberReply:
			rt = x.next
		case refuser:
			rt = x.next
		case waitUp:
			rt = x.next
		case vendorGuard:
			rt = x.next
		case relaySend:
			rt = x.next
		case *http.Transport:
			return x
		default:
			t.Fatalf("the gateway's proxy has a transport of type %T the test does not know", rt)
			return nil
		}
	}
}

// A wireDifference is one way out differs from in: what names it as
// wireDiffs does, detail says what changed, with no header value.
type wireDifference struct{ what, detail string }

// wireCompare lists every difference between in, as the harness sent it,
// and out, as the far end got it; strip is the prefix out's path has in
// front of the vendor's. On wayRelayVendor a change to a credential header
// is one difference, "credential".
func wireCompare(in, out wireRequest, strip string, way wireWay) []wireDifference {
	var ds []wireDifference
	if in.proto != out.proto {
		// Nothing more of an HTTP/2 request is read.
		return []wireDifference{{"proto", in.proto + " went on as " + out.proto}}
	}
	if in.method != out.method {
		ds = append(ds, wireDifference{"method", in.method + " went on as " + out.method})
	}
	if target, ok := strings.CutPrefix(out.target, strip); !ok || target != in.target {
		ds = append(ds, wireDifference{"target", in.target + " went on as " + out.target})
	}
	if !bytes.Equal(in.body, out.body) {
		ds = append(ds, wireDifference{"body", fmt.Sprintf("%d bytes went on as %d other bytes", len(in.body), len(out.body))})
	}
	group := func(hs []rawHeader) (order []string, vals map[string][]string, names map[string][]string) {
		vals, names = map[string][]string{}, map[string][]string{}
		for _, h := range hs {
			k := strings.ToLower(h.name)
			if _, seen := vals[k]; !seen {
				order = append(order, k)
			}
			vals[k] = append(vals[k], h.value)
			names[k] = append(names[k], h.name)
		}
		return order, vals, names
	}
	inOrder, inVals, inNames := group(in.header)
	outOrder, outVals, outNames := group(out.header)
	credential := false
	note := func(k, what, detail string) {
		if way == wayRelayVendor && slices.Contains(credentialHeaders, http.CanonicalHeaderKey(k)) {
			credential = true
			return
		}
		ds = append(ds, wireDifference{what + " " + http.CanonicalHeaderKey(k), detail})
	}
	var inBoth, outBoth []string
	for _, k := range inOrder {
		ov, ok := outVals[k]
		switch {
		case !ok:
			note(k, "drop", inNames[k][0]+" was not sent on")
			continue
		case !slices.Equal(inVals[k], ov):
			note(k, "value", fmt.Sprintf("%s: %d values went on as %d other values", inNames[k][0], len(inVals[k]), len(ov)))
		}
		inBoth = append(inBoth, k)
		if !slices.Equal(inNames[k], outNames[k]) {
			ds = append(ds, wireDifference{"case", strings.Join(inNames[k], ",") + " went on as " + strings.Join(outNames[k], ",")})
		}
	}
	for _, k := range outOrder {
		if _, ok := inVals[k]; !ok {
			note(k, "add", outNames[k][0]+" was added")
			continue
		}
		outBoth = append(outBoth, k)
	}
	if credential {
		ds = append(ds, wireDifference{"credential", "the credential headers changed"})
	}
	if !slices.Equal(inBoth, outBoth) {
		ds = append(ds, wireDifference{"order", strings.Join(inBoth, ",") + " went on as " + strings.Join(outBoth, ",")})
	}
	// One "case" difference however many names it touched.
	seen := map[string]bool{}
	return slices.DeleteFunc(ds, func(d wireDifference) bool {
		dup := seen[d.what]
		seen[d.what] = true
		return dup
	})
}

// readWireFixture reads testdata/wire/<name>.http: comment lines (#) that
// name the harness, its API format, and whether and how it was captured;
// then the request line and the headers, as the harness writes them; a
// blank line, and the body, plain. The body is encoded as its
// Content-Encoding says, and Content-Length set to its length.
func readWireFixture(name string) (wireFixture, error) {
	b, err := os.ReadFile(filepath.Join("testdata", "wire", name+".http"))
	if err != nil {
		return wireFixture{}, fmt.Errorf("no fixture")
	}
	var fx wireFixture
	lines := strings.Split(string(b), "\n")
	captured := false
	i := 0
	for ; i < len(lines) && strings.HasPrefix(lines[i], "#"); i++ {
		l := strings.TrimSpace(strings.TrimPrefix(lines[i], "#"))
		switch {
		case strings.HasPrefix(l, "harness: "):
			if strings.TrimPrefix(l, "harness: ") != name {
				return fx, fmt.Errorf("the fixture names another harness")
			}
		case strings.HasPrefix(l, "format: "):
			fx.format = strings.TrimPrefix(l, "format: ")
		case strings.HasPrefix(l, "captured: "), strings.HasPrefix(l, "not captured: "):
			captured = true
		}
	}
	if _, ok := wireAdapters[fx.format]; !ok || !captured {
		return fx, fmt.Errorf("the fixture needs a known '# format:' and a '# captured:' or '# not captured:' line")
	}
	if i >= len(lines) {
		return fx, fmt.Errorf("the fixture has no request line")
	}
	parts := strings.SplitN(lines[i], " ", 3)
	if len(parts) != 3 {
		return fx, fmt.Errorf("the request line is not method, target and version")
	}
	fx.req.method, fx.req.target, fx.req.proto = parts[0], parts[1], parts[2]
	for i++; i < len(lines) && lines[i] != ""; i++ {
		n, v, ok := strings.Cut(lines[i], ":")
		if !ok {
			return fx, fmt.Errorf("line %d is no header", i+1)
		}
		fx.req.header = append(fx.req.header, rawHeader{n, strings.TrimSpace(v)})
	}
	body := []byte(strings.TrimSuffix(strings.Join(lines[min(i+1, len(lines)):], "\n"), "\n"))
	length := -1
	for j, h := range fx.req.header {
		switch strings.ToLower(h.name) {
		case "content-encoding":
			switch h.value {
			case "zstd":
				enc, _ := zstd.NewWriter(nil)
				body = enc.EncodeAll(body, nil)
			case "gzip":
				var buf bytes.Buffer
				zw := gzip.NewWriter(&buf)
				zw.Write(body)
				zw.Close()
				body = buf.Bytes()
			default:
				return fx, fmt.Errorf("the fixture's Content-Encoding %q is not one the test writes", h.value)
			}
		case "content-length":
			length = j
		}
	}
	if length < 0 {
		return fx, fmt.Errorf("the fixture has no Content-Length line")
	}
	fx.req.header[length].value = strconv.Itoa(len(body))
	fx.req.body = body
	return fx, nil
}

// sendWire writes req over a socket to addr, its target under prefix, as
// the harness writes it, and reads the reply.
func sendWire(t *testing.T, addr string, req wireRequest, prefix string) {
	t.Helper()
	var b bytes.Buffer
	fmt.Fprintf(&b, "%s %s %s\r\n", req.method, prefix+req.target, req.proto)
	for _, h := range req.header {
		fmt.Fprintf(&b, "%s: %s\r\n", h.name, h.value)
	}
	b.WriteString("\r\n")
	b.Write(req.body)
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Write(b.Bytes()); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
}

// rawEnd is a stand-in upstream that reads each request off the socket as
// it was written, and answers it with a vendor's error.
type rawEnd struct {
	url string
	got chan wireRequest
}

const wireReply = `{"error":{"type":"invalid_request_error","message":"the wire test's stand-in"}}`

func newRawEnd(t *testing.T, conf *tls.Config) *rawEnd {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e := &rawEnd{url: "http://" + ln.Addr().String(), got: make(chan wireRequest, 8)}
	if conf != nil {
		ln = tls.NewListener(ln, conf)
		e.url = "https://" + ln.Addr().String()
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go e.serve(c)
		}
	}()
	return e
}

func (e *rawEnd) serve(c net.Conn) {
	defer c.Close()
	if tc, ok := c.(*tls.Conn); ok {
		if tc.Handshake() != nil {
			return
		}
		if tc.ConnectionState().NegotiatedProtocol == "h2" {
			e.got <- wireRequest{proto: "HTTP/2.0"}
			return
		}
	}
	req, err := readWire(bufio.NewReader(c))
	if err != nil {
		return
	}
	e.got <- req
	fmt.Fprintf(c, "HTTP/1.1 400 Bad Request\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(wireReply), wireReply)
}

// readWire reads one HTTP/1.x request as it is on the wire: header names
// as written, in their order; the body as Content-Length or chunks frame it.
func readWire(br *bufio.Reader) (wireRequest, error) {
	line := func() (string, error) {
		l, err := br.ReadString('\n')
		if err != nil || !strings.HasSuffix(l, "\r\n") {
			return "", fmt.Errorf("no line")
		}
		return strings.TrimSuffix(l, "\r\n"), nil
	}
	var w wireRequest
	first, err := line()
	if err != nil {
		return w, err
	}
	parts := strings.SplitN(first, " ", 3)
	if len(parts) != 3 {
		return w, fmt.Errorf("no request line")
	}
	w.method, w.target, w.proto = parts[0], parts[1], parts[2]
	length, chunked := 0, false
	for {
		l, err := line()
		if err != nil {
			return w, err
		}
		if l == "" {
			break
		}
		n, v, ok := strings.Cut(l, ":")
		if !ok {
			return w, fmt.Errorf("no header")
		}
		v = strings.TrimSpace(v)
		w.header = append(w.header, rawHeader{n, v})
		switch strings.ToLower(n) {
		case "content-length":
			length, _ = strconv.Atoi(v)
		case "transfer-encoding":
			chunked = strings.EqualFold(v, "chunked")
		}
	}
	if !chunked {
		w.body = make([]byte, length)
		_, err := io.ReadFull(br, w.body)
		return w, err
	}
	for {
		l, err := line()
		if err != nil {
			return w, err
		}
		size, _ := strconv.ParseInt(strings.TrimSpace(strings.Split(l, ";")[0]), 16, 64)
		if size == 0 {
			break
		}
		chunk := make([]byte, size+2)
		if _, err := io.ReadFull(br, chunk); err != nil {
			return w, err
		}
		w.body = append(w.body, chunk[:size]...)
	}
	for {
		if l, err := line(); err != nil || l == "" {
			return w, err
		}
	}
}

// wireCert is a certificate for 127.0.0.1 that signs itself, and the pool
// that trusts it.
func wireCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "wire stand-in"},
		NotBefore: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), NotAfter: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, roots
}
