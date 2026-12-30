//go:build integration

package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/adapter"
	"github.com/staysup/agentbus/adapter/anthropic"
	"github.com/staysup/agentbus/adapter/chatcompletions"
	"github.com/staysup/agentbus/adapter/gemini"
	"github.com/staysup/agentbus/adapter/openai"
	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/testwait"
)

// A vendor that refuses a call can quote the credential it was sent in its
// error. The gateway records that error on model.responded; the record must
// hold no part of the key, in any API format. Every key here is made up.
func TestRefusalQuotingAKeyStoresNoKey(t *testing.T) {
	const (
		anthKey   = "sk-ant-api03-FAKEfake0123456789FAKEfake0123456789FAKEfake"
		projKey   = "sk-proj-FAKEfake0123456789FAKEfake0123456789FAKEfake"
		googleKey = "AIzaSyFAKEfake0123456789FAKEfake01234"
		orKey     = "sk-or-" + "v1-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		xaiKey    = "xai-FAKEfake0123456789FAKEfake0123456789FAKEfake0123456789"
		proxyKey  = "FAKEproxyValue0123456789"
		ghKey     = "ghp_FAKEfake0123456789FAKEfake0123456789"
		awsKey    = "AKIAIOSFODNN7EXAMPLE"
		jwt       = "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJmYWtlIn0.FAKEsignature0123456789_-abc"
		abKey     = "abs_a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4"
		bearer    = "FAKEbearer0123456789.abcdef"
	)
	const (
		chatRequest   = `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
		geminiRequest = `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`
	)
	for _, c := range []struct {
		name, path, request, ctype string
		status                     int
		a                          adapter.Adapter
		body, key                  string
	}{
		{"Anthropic messages", "/v1/messages", okRequest, "application/json", 401, anthropic.Adapter{},
			`{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key ` + anthKey + `"}}`, anthKey},
		{"Anthropic messages, a streamed error", "/v1/messages", okRequest, "text/event-stream", 200, anthropic.Adapter{},
			"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"authentication_error\",\"message\":\"invalid x-api-key " + anthKey + "\"}}\n\n", anthKey},
		{"OpenAI chat completions", "/v1/chat/completions", chatRequest, "application/json", 401, chatcompletions.Adapter{},
			`{"error":{"message":"Incorrect API key provided: ` + projKey + `. You can find your API key at https://platform.openai.com/account/api-keys.","type":"invalid_request_error","code":"invalid_api_key"}}`, projKey},
		{"OpenAI responses", "/v1/responses", codexRequest, "application/json", 401, openai.Adapter{},
			`{"error":{"message":"Incorrect API key provided: ` + projKey + `.","type":"invalid_request_error","code":"invalid_api_key"}}`, projKey},
		{"Gemini", "/v1beta/models/gemini-x:generateContent", geminiRequest, "application/json", 403, gemini.Adapter{},
			`{"error":{"code":403,"message":"Consumer 'api_key:` + googleKey + `' has been suspended.","status":"PERMISSION_DENIED"}}`, googleKey},
		{"Gemini, a list", "/v1beta/models/gemini-x:streamGenerateContent", geminiRequest, "application/json", 400, gemini.Adapter{},
			`[{"error":{"code":400,"message":"API key not valid: ` + googleKey + `","status":"INVALID_ARGUMENT"}}]`, googleKey},
		{"OpenRouter", "/v1/chat/completions", chatRequest, "application/json", 401, chatcompletions.Adapter{},
			`{"error":{"message":"No auth credentials found for ` + orKey + `","code":401}}`, orKey},
		{"xAI", "/v1/chat/completions", chatRequest, "application/json", 400, chatcompletions.Adapter{},
			`{"code":"Client specified an invalid argument","error":"Incorrect API key provided: ` + xaiKey + `."}`, xaiKey},
		{"a proxy echoing X-Api-Key, as text", "/v1/messages", okRequest, "text/plain", 403, anthropic.Adapter{},
			"forbidden: X-Api-Key: " + proxyKey + " is not on the list", proxyKey},
		{"a GitHub token", "/v1/chat/completions", chatRequest, "application/json", 401, chatcompletions.Adapter{},
			`{"error":{"message":"Bad credentials ` + ghKey + `"}}`, ghKey},
		{"an AWS key id", "/v1/chat/completions", chatRequest, "application/json", 403, chatcompletions.Adapter{},
			`{"error":{"message":"The security token included in the request is invalid: ` + awsKey + `"}}`, awsKey},
		{"a JWT", "/v1/responses", codexRequest, "application/json", 401, openai.Adapter{},
			`{"error":{"message":"token ` + jwt + ` has expired"}}`, jwt},
		{"an AgentBus stand-in", "/v1/messages", okRequest, "application/json", 401, anthropic.Adapter{},
			`{"error":"unknown stand-in ` + abKey + `"}`, abKey},
		{"a Bearer token", "/v1/messages", okRequest, "text/plain", 401, anthropic.Adapter{},
			"refused header Authorization: Bearer " + bearer, bearer},
		// r1#3: Bearer and Basic credentials of letters only, no header name.
		{"r1#3 Bearer of letters", "/v1/messages", okRequest, "text/plain", 401, anthropic.Adapter{},
			"refused Bearer ABCDEFGHIJKLMNOPQRSTUVWXYZabcdef", "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdef"},
		{"r1#3 Basic of letters", "/v1/messages", okRequest, "text/plain", 401, anthropic.Adapter{},
			"refused Basic YWJjOmRlZmdoaWprbG1u", "YWJjOmRlZmdoaWprbG1u"},
		// r2#14: Bearer and small letters only.
		{"r2#14 Bearer of small letters", "/v1/messages", okRequest, "text/plain", 401, anthropic.Adapter{},
			"refused Bearer abcdefghijklmnopqrstuvwxyz", "abcdefghijklmnopqrstuvwxyz"},
		// r1#4: a named value on the next line, and one with a ; in it.
		{"r1#4 a value on the next line", "/v1/messages", okRequest, "application/json", 403, anthropic.Adapter{},
			"{\"detail\":\"refused\",\"api_key\":\n\"FAKEproxyNextLine0123456789\"}", "FAKEproxyNextLine0123456789"},
		{"r1#4 a value with a semicolon", "/v1/messages", okRequest, "text/plain", 403, anthropic.Adapter{},
			"refused X-Api-Key: FAKEproxy;secondPart0123456789 here", "secondPart0123456789"},
		// r1#5: a key past the adapters' 1 KiB bound on an error.
		{"r1#5 a key the bound cut", "/v1beta/models/gemini-x:generateContent", geminiRequest, "application/json", 403, gemini.Adapter{},
			`{"error":{"code":403,"message":"` + strings.Repeat("x", 1000) + " " + googleKey + `"}}`, googleKey},
		// r1#6: a JWT whose JSON has white space.
		{"r1#6 a JWT with spaces", "/v1/responses", codexRequest, "application/json", 401, openai.Adapter{},
			`{"error":{"message":"refused eyAiYWxnIjogIkhTMjU2IiB9.eyAic3ViIjogInNhbXBsZSIgfQ.FAKEsignature0123456789"}}`,
			"eyAic3ViIjogInNhbXBsZSIgfQ.FAKEsignature0123456789"},
		// cr#2: Authorization: Bearer and letters only.
		{"cr#2 Authorization, letters only", "/v1/messages", okRequest, "text/plain", 401, anthropic.Adapter{},
			"refused Authorization: Bearer abcdefghijklmnopqrstuvwx here", "abcdefghijklmnopqrstuvwx"},
		// cr#3: a quoted value with an escaped quote in it.
		{"cr#3 an escaped quote", "/v1/messages", okRequest, "text/plain", 401, anthropic.Adapter{},
			`refused password="first\"secondFAKE0123456789" end`, "secondFAKE0123456789"},
		// cr#4: a URL password holding an @.
		{"cr#4 a URL password with an @", "/v1/messages", okRequest, "text/plain", 502, anthropic.Adapter{},
			"connect postgres://alice:first@secondFAKE0123456789@db.example/app refused", "secondFAKE0123456789"},
	} {
		t.Run(c.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.ReadAll(r.Body)
				w.Header().Set("Content-Type", c.ctype)
				w.WriteHeader(c.status)
				io.WriteString(w, c.body)
			}))
			defer upstream.Close()
			st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			u, _ := url.Parse(upstream.URL)
			gw := httptest.NewServer(New(u, c.a, st))
			defer gw.Close()

			resp, err := rawClient().Post(gw.URL+c.path, "application/json", strings.NewReader(c.request))
			if err != nil {
				t.Fatal(err)
			}
			io.ReadAll(resp.Body)
			resp.Body.Close()

			var recs []store.Record
			testwait.Until(t, "model.responded stored", func() bool {
				if recs, err = st.After(0, store.Filter{}, 100); err != nil {
					t.Fatal(err)
				}
				for _, r := range recs {
					if r.Kind == event.ModelResponded {
						return true
					}
				}
				return false
			})
			var all strings.Builder
			for _, r := range recs {
				all.Write(r.Data)
				all.WriteByte('\n')
			}
			// No part of the key: its first and last 8 characters each.
			for _, part := range []string{c.key[:8], c.key[len(c.key)-8:]} {
				if strings.Contains(all.String(), part) {
					t.Errorf("the record holds %q of the key:\n%s", part, all.String())
				}
			}
			// The key is hidden, or past the bound and cut off whole (r1#5).
			if !strings.Contains(all.String(), `"error":"`) || !strings.Contains(all.String(), "[hidden]") && !strings.Contains(all.String(), "(cut)") {
				t.Errorf("the refusal's reason is not kept with the key hidden:\n%s", all.String())
			}
		})
	}
}

// r1#7: an ordinary count after a name ending in "tokens" is kept: the
// refusal stays readable.
func TestRefusalKeepsOrdinaryText(t *testing.T) {
	const msg = "request rejected: max_tokens=4096 is more than this model allows"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(400)
		io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"`+msg+`"}}`)
	}))
	defer upstream.Close()
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	u, _ := url.Parse(upstream.URL)
	gw := httptest.NewServer(New(u, anthropic.Adapter{}, st))
	defer gw.Close()
	resp, err := rawClient().Post(gw.URL+"/v1/messages", "application/json", strings.NewReader(okRequest))
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()
	var responded store.Record
	testwait.Until(t, "model.responded stored", func() bool {
		recs, _ := st.After(0, store.Filter{}, 100)
		for _, r := range recs {
			if r.Kind == event.ModelResponded {
				responded = r
				return true
			}
		}
		return false
	})
	if !strings.Contains(string(responded.Data), msg) {
		t.Fatalf("the refusal changed: %s", responded.Data)
	}
}

// A vendor that echoes the credential it got, a key with no known prefix:
// in a refusal, in a reply's text, and in the request's own tool output that
// quoted it (kept as the call came in, before it went on: r2#1). The gateway
// saw it in the call's header, so no part of it reaches the record or the
// kept bodies. Each key is made up, one per case, so each case proves its
// own header.
func TestEchoedCredentialStoresNoKey(t *testing.T) {
	for _, c := range []struct {
		name, header, key string
		status            int
		reply             string
		sent              string // the header's value, @KEY@ for the key; "" is the key
	}{
		// r1#2: a key with no known prefix, quoted in a refusal.
		{"r1#2 X-Api-Key, refused", "X-Api-Key", "FAKEechoedA0123456789abcdef0123456789zz", 401, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key @KEY@"}}`, ""},
		{"Authorization, refused as text", "Authorization", "FAKEechoedB0123456789abcdef0123456789zz", 403, "forbidden for @KEY@", ""},
		// r1#1: quoted in the reply's text, and in the request's tool output.
		{"r1#1 Authorization, quoted in a reply", "Authorization", "FAKEechoedC0123456789abcdef0123456789zz", 200, `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"you sent @KEY@"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`, ""},
		// r2#9: a credential header no format names, which the upstream takes.
		{"r2#9 Api-Key, quoted in a reply", "Api-Key", "FAKEechoedD0123456789abcdef0123456789zz", 200, `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"you sent @KEY@"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`, ""},
		// r3#10: a quoted cookie value, and a header whose last word says key.
		{"r3#10 a quoted cookie", "Cookie", "FAKEechoedE0123456789abcdef0123456789zz", 401, `{"error":{"message":"rejected @KEY@"}}`, `session="@KEY@"`},
		{"r3#10 Ocp-Apim-Subscription-Key", "Ocp-Apim-Subscription-Key", "FAKEechoedF0123456789abcdef0123456789zz", 401, `{"error":{"message":"rejected @KEY@"}}`, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.ReadAll(r.Body)
				got := r.Header.Get(c.header)
				got = strings.TrimPrefix(got, "Bearer ")
				if c.sent != "" {
					got = c.key // the vendor read it out of the value sent
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(c.status)
				io.WriteString(w, strings.ReplaceAll(c.reply, "@KEY@", got))
			}))
			defer upstream.Close()
			st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			u, _ := url.Parse(upstream.URL)
			g := New(u, anthropic.Adapter{}, st)
			g.KeepBodies(st)
			gw := httptest.NewServer(g)
			defer gw.Close()

			// The request's tool output quotes the key, as a CLI that printed
			// a refusal would send it back.
			key := c.key
			reqBody := `{"model":"m","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"printed ` + key + `"}]}]}`
			req, _ := http.NewRequest("POST", gw.URL+"/v1/messages", strings.NewReader(reqBody))
			req.Header.Set("Content-Type", "application/json")
			if c.sent != "" {
				req.Header.Set(c.header, strings.ReplaceAll(c.sent, "@KEY@", key))
			} else if c.header == "Authorization" {
				req.Header.Set("Authorization", "Bearer "+key)
			} else {
				req.Header.Set(c.header, key)
			}
			resp, err := rawClient().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			io.ReadAll(resp.Body)
			resp.Body.Close()

			// The events, the kept request and, on a 200, the kept reply.
			var all strings.Builder
			testwait.Until(t, "the call kept", func() bool {
				recs, err := st.After(0, store.Filter{}, 100)
				if err != nil {
					t.Fatal(err)
				}
				all.Reset()
				exchange, responded := "", false
				for _, r := range recs {
					all.Write(r.Data)
					all.WriteByte('\n')
					var e event.Event
					json.Unmarshal(r.Data, &e)
					exchange = e.Exchange
					responded = responded || e.Kind == event.ModelResponded
				}
				if !responded || exchange == "" {
					return false
				}
				cc, found, err := st.CallContext(exchange, true)
				if err != nil || !found {
					return false
				}
				b, _ := json.Marshal(cc)
				all.Write(b)
				if c.status == 200 {
					r, found, _ := st.Reply(exchange)
					if !found {
						return false
					}
					b, _ := json.Marshal(r)
					all.Write(b)
				}
				return true
			})
			// r2#1: the request's own piece too, kept as the call came in.
			if strings.Contains(all.String(), "FAKEechoed") || strings.Contains(all.String(), "6789zz") {
				t.Errorf("the record or a kept body holds the key:\n%s", all.String())
			}
			if !strings.Contains(all.String(), "[hidden]") {
				t.Errorf("no [hidden] in the record:\n%s", all.String())
			}
		})
	}
}

// refuseAll is a Rewriter that refuses every call, as own replay does when it
// cannot build a history: the agent's request is kept, and nothing goes on.
type refuseAll struct{}

func (refuseAll) Rewrite(string, string, []byte, Betas) Rewrite {
	return Rewrite{Refuse: &Refusal{Status: 409, ContentType: "application/json", Body: []byte(`{"error":"no"}`)}}
}

// r2#1: the credential a call carries is known before anything of the call
// is kept. A call the rewriter refuses never goes on to the vendor, so it is
// never forwarded: its kept request still holds no part of the key its tool
// output quotes. The key is made up.
func TestKeptBeforeForwardHoldsNoKey(t *testing.T) {
	const key = "FAKEneverForwarded0123456789abcdef"
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	g := New(&url.URL{Scheme: "http", Host: "127.0.0.1:9"}, anthropic.Adapter{}, st)
	kept := make(chan string, 1)
	g.KeepBodies(body.KeeperFunc(func(c body.Call) error {
		err := st.KeepCall(c)
		kept <- c.Exchange
		return err
	}))
	g.SetRewriter(refuseAll{})
	gw := httptest.NewServer(g)
	defer gw.Close()
	reqBody := `{"model":"m","tools":[{"name":"Bash","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"printed ` + key + `"}]}]}`
	req, _ := http.NewRequest("POST", gw.URL+"/s/sess1/t/t_0123456789abcdef/v1/messages", strings.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Api-Key", key)
	resp, err := rawClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 409 {
		t.Fatalf("status %d, want the rewriter's refusal", resp.StatusCode)
	}
	exchange := testwait.Recv(t, "the request kept", kept)
	cc, found, err := st.CallContext(exchange, true)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	if b, _ := json.Marshal(cc); strings.Contains(string(b), "FAKEneverForwarded") {
		t.Fatalf("the kept request holds the key:\n%s", b)
	}
}

// keptRefused sends one call the rewriter refuses, so it never goes on to a
// vendor, with headers h and body, through a gateway whose credential is cred
// (none when its Read is nil), and returns its kept request as JSON.
func keptRefused(t *testing.T, h http.Header, reqBody string, cred Credential) string {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	g := New(&url.URL{Scheme: "http", Host: "127.0.0.1:9"}, anthropic.Adapter{}, st)
	kept := make(chan string, 1)
	g.KeepBodies(body.KeeperFunc(func(c body.Call) error {
		err := st.KeepCall(c)
		kept <- c.Exchange
		return err
	}))
	g.SetRewriter(refuseAll{})
	if cred.Read != nil {
		g.SetCredential(cred)
	}
	gw := httptest.NewServer(g)
	defer gw.Close()
	req, _ := http.NewRequest("POST", gw.URL+"/s/sess1/t/t_0123456789abcdef/v1/messages", strings.NewReader(reqBody))
	req.Header = h.Clone()
	req.Header.Set("Content-Type", "application/json")
	resp, err := rawClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 409 {
		t.Fatalf("status %d, want the rewriter's refusal", resp.StatusCode)
	}
	exchange := testwait.Recv(t, "the request kept", kept)
	cc, found, err := st.CallContext(exchange, true)
	if err != nil || !found {
		t.Fatal(found, err)
	}
	b, _ := json.Marshal(cc)
	return string(b)
}

// r3#7: the credential control's Credential puts in the placeholder's place
// (a subscription, a key; after slice 4 the CLI's own login) is known as soon
// as it is read, before the call is kept: the agent's request quotes it, the
// call never goes on, and its kept request holds no part of it. Made up.
func TestInjectedCredentialKnownBeforeKept(t *testing.T) {
	const key = "FAKEinjected0123456789abcdef"
	cred := Credential{
		Turn: func(*http.Request, string, string) *Refusal { return nil },
		Read: func(*http.Request) (func(http.Header), Signin, *Refusal) {
			return func(h http.Header) { h.Set("X-Api-Key", key) }, Signin{}, nil
		},
	}
	h := http.Header{"X-Api-Key": {"standin-placeholder"}}
	got := keptRefused(t, h, `{"model":"m","tools":[{"name":"Bash","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"printed `+key+`"}]}]}`, cred)
	if strings.Contains(got, "FAKEinjected") {
		t.Fatalf("the kept request holds the injected credential:\n%s", got)
	}
}

// r3#14: a header whose name holds a word like auth but does not end in one
// carries no credential: its value is not remembered, and the conversation
// that quotes it is kept as it was.
func TestOrdinaryHeaderValueNotRemembered(t *testing.T) {
	const link = "https://example.com/Report2026"
	h := http.Header{"X-Auth-Request-Redirect": {link}}
	got := keptRefused(t, h, `{"model":"m","tools":[{"name":"Bash","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"read `+link+`"}]}`, Credential{})
	if !strings.Contains(got, link) {
		t.Fatalf("the kept request lost an ordinary link:\n%s", got)
	}
}

// A credential header a vendor returns in its reply (Set-Cookie, an auth
// token header, Authorization) is remembered before the reply is read, kept
// or turned into events, so an echo of it in the reply or in a later turn
// never reaches the record or kept bodies. Set-Cookie attributes and ordinary
// response headers are not remembered. Every value here is made up.
func TestResponseCredentialHeadersHiddenInRecord(t *testing.T) {
	for _, c := range []struct {
		name    string
		headers http.Header
		secret  string
		keep    string // non-secret text that must remain untouched
		status  int
		reply   string
	}{
		{
			name: "Set-Cookie with attributes on 200 reply",
			headers: http.Header{
				"Set-Cookie": {"session=FAKErespCookieA0123456789abcdef; Path=/; Domain=api.example.com; HttpOnly; Secure; SameSite=Strict"},
			},
			secret: "FAKErespCookieA0123456789abcdef",
			keep:   "api.example.com",
			status: 200,
			reply:  `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"host api.example.com cookie FAKErespCookieA0123456789abcdef"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`,
		},
		{
			name: "quoted Set-Cookie on 401 refusal",
			headers: http.Header{
				"Set-Cookie": {`session="FAKErespCookieB0123456789abcdef"; Path=/; HttpOnly`},
			},
			secret: "FAKErespCookieB0123456789abcdef",
			status: 401,
			reply:  `{"type":"error","error":{"type":"authentication_error","message":"rejected FAKErespCookieB0123456789abcdef"}}`,
		},
		{
			name: "X-Session-Token response header on 200 reply",
			headers: http.Header{
				"X-Session-Token": {"FAKErespTokenC0123456789abcdef"},
			},
			secret: "FAKErespTokenC0123456789abcdef",
			status: 200,
			reply:  `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"issued FAKErespTokenC0123456789abcdef"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`,
		},
		{
			name: "Authorization Bearer response header on 200 reply",
			headers: http.Header{
				"Authorization": {"Bearer FAKErespBearerD0123456789abcdef"},
			},
			secret: "FAKErespBearerD0123456789abcdef",
			status: 200,
			reply:  `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"bearer FAKErespBearerD0123456789abcdef"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`,
		},
		{
			name: "multiple Set-Cookie headers hide secret and keep ordinary value",
			headers: http.Header{
				"Set-Cookie": {
					"lang=en-US; Path=/",
					"sid=FAKErespSecondE0123456789abcdef; Path=/; HttpOnly",
				},
			},
			secret: "FAKErespSecondE0123456789abcdef",
			keep:   "en-US",
			status: 200,
			reply:  `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"lang en-US sid FAKErespSecondE0123456789abcdef"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`,
		},
		{
			// ReverseProxy removes a header the Connection header names before
			// ModifyResponse runs (hop-by-hop, RFC 9110 7.6.1), so it must be
			// remembered as the reply arrives, not where the proxy hands it on.
			name: "a token header named in Connection",
			headers: http.Header{
				"Connection":      {"X-Session-Token"},
				"X-Session-Token": {"FAKEhopTokenG0123456789abcdef"},
			},
			secret: "FAKEhopTokenG0123456789abcdef",
			status: 200,
			reply:  `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"issued FAKEhopTokenG0123456789abcdef"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`,
		},
		{
			name: "Proxy-Authorization, hop-by-hop by name",
			headers: http.Header{
				"Proxy-Authorization": {"Bearer FAKEhopProxyH0123456789abcdef"},
			},
			secret: "FAKEhopProxyH0123456789abcdef",
			status: 401,
			reply:  `{"type":"error","error":{"type":"authentication_error","message":"proxy refused FAKEhopProxyH0123456789abcdef"}}`,
		},
		{
			// A credential header's value is a credential whatever its length
			// or letters: eight bytes of digits.
			name: "a short all-digit Set-Cookie value",
			headers: http.Header{
				"Set-Cookie": {"sid=48213977; Path=/; HttpOnly"},
			},
			secret: "48213977",
			keep:   "748213977",
			status: 200,
			reply:  `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"sid 48213977 order 748213977"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`,
		},
		{
			name: "a short lowercase token header",
			headers: http.Header{
				"X-Auth-Token": {"qzmvlrkxwp"},
			},
			secret: "qzmvlrkxwp",
			keep:   "qzmvlrkxwpq",
			status: 200,
			reply:  `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"token qzmvlrkxwp, not qzmvlrkxwpq"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			// Every event and body the call writes, read once it is all
			// written (echoRecord), so the check below sees all of them.
			all := strings.Builder{}
			all.WriteString(echoRecord(t, nil, c.headers, okRequest, c.status, c.reply))
			// A keep that spells the secret inside a longer word is no echo of it.
			rest := all.String()
			if c.keep != "" {
				rest = strings.ReplaceAll(rest, c.keep, "")
			}
			if strings.Contains(rest, c.secret) {
				t.Errorf("the record or kept reply holds the response credential %q:\n%s", c.secret, all.String())
			}
			if !strings.Contains(all.String(), "[hidden]") {
				t.Errorf("no [hidden] in the record:\n%s", all.String())
			}
			if c.keep != "" && !strings.Contains(all.String(), c.keep) {
				t.Errorf("ordinary text %q was hidden:\n%s", c.keep, all.String())
			}
		})
	}
}

// A Set-Cookie returned on an unwatched path (such as a health or auth call)
// is still remembered, so a later model call whose tool output quotes it
// stores no part of the cookie. An ordinary response header is not remembered.
func TestResponseCredentialOnUnwatchedPathAndOrdinaryHeader(t *testing.T) {
	const (
		secret = "FAKErespUnwatchedF0123456789abcdef"
		link   = "https://example.com/RespOrdinary2026"
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		if r.URL.Path == "/v1/health" {
			w.Header().Add("Set-Cookie", "sid="+secret+"; Path=/; HttpOnly")
			w.Header().Set("X-Auth-Request-Redirect", link)
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, "ok")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`)
	}))
	defer upstream.Close()
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	u, _ := url.Parse(upstream.URL)
	g := New(u, anthropic.Adapter{}, st)
	g.KeepBodies(st)
	gw := httptest.NewServer(g)
	defer gw.Close()

	resp, err := rawClient().Get(gw.URL + "/v1/health")
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()

	reqBody := `{"model":"m","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"cookie ` + secret + ` link ` + link + `"}]}]}`
	resp, err = rawClient().Post(gw.URL+"/v1/messages", "application/json", strings.NewReader(reqBody))
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()

	var kept string
	testwait.Until(t, "the model call kept", func() bool {
		recs, err := st.After(0, store.Filter{}, 100)
		if err != nil {
			t.Fatal(err)
		}
		exchange, responded := "", false
		for _, r := range recs {
			var e event.Event
			json.Unmarshal(r.Data, &e)
			exchange = e.Exchange
			responded = responded || e.Kind == event.ModelResponded
		}
		if !responded || exchange == "" {
			return false
		}
		cc, found, err := st.CallContext(exchange, true)
		if err != nil || !found {
			return false
		}
		b, _ := json.Marshal(cc)
		kept = string(b)
		return true
	})
	if strings.Contains(kept, secret) {
		t.Fatalf("the kept request holds the unwatched response cookie:\n%s", kept)
	}
	if !strings.Contains(kept, "[hidden]") {
		t.Fatalf("no [hidden] in the kept request:\n%s", kept)
	}
	if !strings.Contains(kept, link) {
		t.Fatalf("ordinary response header link was hidden:\n%s", kept)
	}
}

// A short cookie the agent sends, echoed by the vendor, is hidden: it came
// from a credential header, so its length and letters do not matter. A value
// under redact.MinCredential, or one inside a longer word, stays.
func TestShortRequestCookieEchoedIsHidden(t *testing.T) {
	const (
		secret = "70315528"
		lower  = "kwtrbnzaq"
		tiny   = "en"
	)
	// Every event and body the call writes, read once it is all written
	// (echoRecord), so the check below sees all of them.
	got := echoRecord(t, http.Header{"Cookie": {"sid=" + secret + "; user=" + lower + "; lang=" + tiny}}, nil, okRequest,
		http.StatusUnauthorized,
		`{"type":"error","error":{"type":"authentication_error","message":"session `+secret+` user `+lower+` lang `+tiny+` ref 9`+secret+`"}}`)
	if strings.Contains(got, "session "+secret) || strings.Contains(got, "user "+lower) {
		t.Fatalf("the record holds a short cookie value:\n%s", got)
	}
	if !strings.Contains(got, "lang "+tiny) || !strings.Contains(got, "ref 9"+secret) {
		t.Fatalf("ordinary text was hidden:\n%s", got)
	}
}

// shortEcho sends one call through a gateway with header set on it, the
// vendor answering status with reply as JSON, and returns everything the
// record and the kept request and reply hold once every event and body of
// the call is written. The gateway hands a call's events to the record one
// at a time, after the agent has its reply (tool.requested lands after
// model.responded), so seeing some of them proves nothing about the rest.
// Its end is read from two events: closing the gateway's server returns
// once its handler has, and the handler returns only after the reply was
// read to its end, which starts the call's finish (Gateway.finishing);
// closing the gateway then waits for that finish and delivers every event
// and body it queued.
func shortEcho(t *testing.T, header http.Header, request string, status int, reply string) string {
	t.Helper()
	return echoRecord(t, header, nil, request, status, reply)
}

// echoRecord is shortEcho with replyHeader added to the vendor's reply.
func echoRecord(t *testing.T, header, replyHeader http.Header, request string, status int, reply string) string {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		for k, vs := range replyHeader {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, reply)
	}))
	defer upstream.Close()
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	u, _ := url.Parse(upstream.URL)
	g := New(u, anthropic.Adapter{}, st)
	g.KeepBodies(st)
	gw := httptest.NewServer(g)
	req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/messages", strings.NewReader(request))
	if header != nil {
		req.Header = header.Clone()
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := rawClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()
	gw.Close() // the handler returned: the call's finish has started
	g.Close()  // the finish ended and every event and body it queued is written
	recs, err := st.After(0, store.Filter{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	var all strings.Builder
	exchange, responded := "", false
	for _, r := range recs {
		all.Write(r.Data)
		all.WriteByte('\n')
		var e event.Event
		json.Unmarshal(r.Data, &e)
		exchange = e.Exchange
		responded = responded || e.Kind == event.ModelResponded
	}
	if !responded || exchange == "" {
		t.Fatalf("the call left no model.responded:\n%s", all.String())
	}
	cc, found, err := st.CallContext(exchange, true)
	if err != nil || !found {
		t.Fatalf("the call's request was not kept (%v):\n%s", err, all.String())
	}
	b, _ := json.Marshal(cc)
	all.Write(b)
	all.WriteByte('\n')
	if status == http.StatusOK {
		r, found, err := st.Reply(exchange)
		if err != nil || !found {
			t.Fatalf("the call's reply was not kept (%v):\n%s", err, all.String())
		}
		b, _ := json.Marshal(r)
		all.Write(b)
	}
	return all.String()
}

// A credential under redact.MinCredential bytes, echoed in the shape it was
// sent in (a cookie pair, a header line), is hidden there; the same value
// bare stays, so short words are not hidden everywhere.
func TestShortCredentialBesideItsNameIsHidden(t *testing.T) {
	h := http.Header{"Cookie": {"tok=k3v9q; lang=en"}, "X-Auth-Token": {"ab12"}}
	// A reply's text, not an error: an error's text is also matched by shape
	// (redact.String), which hides a whole "Cookie:" line by itself.
	got := shortEcho(t, h, okRequest, http.StatusOK,
		`{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"sent Cookie: tok=k3v9q; and x-auth-token: ab12; bare k3v9q ab12"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`)
	if strings.Contains(got, "tok=k3v9q") || strings.Contains(got, "x-auth-token: ab12") {
		t.Fatalf("the record holds a short credential beside its name:\n%s", got)
	}
	if !strings.Contains(got, "tok=[hidden]") || !strings.Contains(got, "bare k3v9q ab12") {
		t.Fatalf("not hidden by name only:\n%s", got)
	}
}

// A short credential after an escaped line break or tab, in a tool's output
// that is itself quoted JSON, is hidden in the kept request.
func TestShortCredentialAfterEscapedWhiteSpaceIsHidden(t *testing.T) {
	h := http.Header{"Cookie": {"sid=48213977; tok=k3v9q"}}
	request := `{"model":"m","messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"{\"out\":\"line\\n48213977\\tcookie\\ntok=k3v9q\"}"}]}]}`
	got := shortEcho(t, h, request, http.StatusOK, `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`)
	if strings.Contains(got, "48213977") || strings.Contains(got, "tok=k3v9q") {
		t.Fatalf("the kept request holds a short credential after an escape:\n%s", got)
	}
}

// An all-digit cookie a tool's input echoes as a JSON number is hidden in
// the tool.requested event and in the kept reply, as the string "[hidden]".
func TestCredentialEchoedAsNumberIsHidden(t *testing.T) {
	h := http.Header{"Cookie": {"sid=48213977"}}
	got := shortEcho(t, h, okRequest, http.StatusOK,
		`{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"ls","sid":48213977,"n":748213977}}],"stop_reason":"tool_use","usage":{"input_tokens":3,"output_tokens":2}}`)
	if strings.Contains(got, ":48213977") {
		t.Fatalf("the record or kept reply holds the cookie as a number:\n%s", got)
	}
	if !strings.Contains(got, `"tool_input":{"command":"ls","sid":"[hidden]"`) {
		t.Fatalf("the tool.requested event does not hide the number:\n%s", got)
	}
	if strings.Count(got, `\"sid\":\"[hidden]\"`)+strings.Count(got, `"sid":"[hidden]"`) < 2 || !strings.Contains(got, "748213977") {
		t.Fatalf("the kept reply does not hide the number, or hid a longer one:\n%s", got)
	}
}

// A short header credential sent after a scheme with a digit or punctuation
// (Token2, X-1) is hidden where the vendor echoes it beside its header name
// and scheme: learning and matching read the scheme by one rule.
func TestShortHeaderAfterOddSchemeEchoedIsHidden(t *testing.T) {
	h := http.Header{"X-Auth-Token": {"Token2 abc123"}, "X-Session-Key": {"X-1 v7"}}
	got := shortEcho(t, h, okRequest, http.StatusOK,
		`{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"sent X-Auth-Token: Token2 abc123 and x-session-key: X-1 v7"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`)
	if strings.Contains(got, "Token2 abc123") || strings.Contains(got, "X-1 v7") {
		t.Fatalf("the record holds a short header credential after its scheme:\n%s", got)
	}
	if !strings.Contains(got, "Token2 [hidden]") || !strings.Contains(got, "X-1 [hidden]") {
		t.Fatalf("not hidden beside its name and scheme:\n%s", got)
	}
}
