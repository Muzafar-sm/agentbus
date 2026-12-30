package api

// A line on a session holds for everything in it (DESIGN_policy.md, section
// 3): every route that gives or changes a session's content by another name
// is decided on its session, once, at the door or in its handler (route.in).

import (
	"bufio"
	"encoding/json"
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/testwait"
)

// askers are the calls a handler asks a session's policy through.
var askers = map[string]bool{"decideIn": true, "keepsIn": true, "keeps": true, "decideWorkspace": true, "eventsFor": true}

// Every route says where its resource sits among sessions (checkIn), and a
// route whose handler finds the session (inBody, inItems, inQuery) has a
// handler that asks it: the method its table row serves calls one of askers,
// itself or through the package's own methods and functions it calls. A new route that
// forgets fails here, or in the table's check, before it serves.
func TestEveryRouteAsksItsSession(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := gotoken.NewFileSet()
	methods := map[string]*ast.FuncDecl{}
	serves := map[string]string{} // op → the method its row serves
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncDecl:
				if n.Recv != nil || methods[n.Name.Name] == nil {
					methods[n.Name.Name] = n
				}
			case *ast.CompositeLit:
				var op, serve string
				for _, el := range n.Elts {
					kv, ok := el.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					switch key, _ := kv.Key.(*ast.Ident); {
					case key == nil:
					case key.Name == "op":
						if lit, ok := kv.Value.(*ast.BasicLit); ok {
							op = strings.Trim(lit.Value, `"`)
						}
					case key.Name == "serve":
						ast.Inspect(kv.Value, func(m ast.Node) bool {
							if sel, ok := m.(*ast.SelectorExpr); ok && serve == "" {
								if _, isParen := sel.X.(*ast.ParenExpr); isParen {
									serve = sel.Sel.Name
								}
							}
							return true
						})
					}
				}
				if op != "" && serve != "" {
					serves[op] = serve
				}
			}
			return true
		})
	}
	var asks func(name string, depth int, seen map[string]bool) bool
	asks = func(name string, depth int, seen map[string]bool) bool {
		fn := methods[name]
		if fn == nil || fn.Body == nil || depth > 4 || seen[name] {
			return false
		}
		seen[name] = true
		found := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || found {
				return !found
			}
			name := ""
			switch f := call.Fun.(type) {
			case *ast.SelectorExpr:
				name = f.Sel.Name
			case *ast.Ident:
				name = f.Name
			}
			if askers[name] || asks(name, depth+1, seen) {
				found = true
			}
			return !found
		})
		return found
	}
	for _, rt := range routes {
		if rt.self {
			continue
		}
		if msg := checkIn(rt); msg != "" {
			t.Errorf("%s %s %s", rt.method, rt.path, msg)
		}
		if rt.in != inBody && rt.in != inItems && rt.in != inQuery {
			continue
		}
		serve := serves[rt.op]
		if serve == "" {
			t.Errorf("%s %s: no method found for op %s", rt.method, rt.path, rt.op)
			continue
		}
		if !asks(serve, 0, map[string]bool{}) {
			t.Errorf("%s %s (%s): its in says the handler asks the session, and %s asks no policy of one (%v)", rt.method, rt.path, rt.op, serve, keysOfSet(askers))
		}
	}
}

func keysOfSet(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// sessionRuleEnv is a jobs env with two sessions, each in its own workspace,
// each with a queued turn the root key started.
type sessionRuleEnv struct {
	*env
	s1, s2, t1, t2, ws1 string
}

func newSessionRuleEnv(t *testing.T) sessionRuleEnv {
	t.Helper()
	e := newJobsEnv(t)
	x := sessionRuleEnv{env: e}
	x.s1 = e.newSession(t, t.TempDir(), false)
	x.s2 = e.newSession(t, t.TempDir(), false)
	for _, p := range []struct{ s, t *string }{{&x.s1, &x.t1}, {&x.s2, &x.t2}} {
		code, raw := with(t, e, token, "POST", "/api/v0/turns", `{"session":"`+*p.s+`","agent":"claude","prompt":"hi"}`)
		var st Started
		if code != http.StatusAccepted || json.Unmarshal([]byte(raw), &st) != nil {
			t.Fatalf("a turn: %d %s", code, raw)
		}
		*p.t = st.Turn
	}
	ws, found, err := e.store.WorkspaceOf(ids.SessionID(x.s1))
	if err != nil || !found {
		t.Fatalf("s1's workspace: %v %v", found, err)
	}
	x.ws1 = string(ws)
	return x
}

// pathOf is rt's path with {id} as id and every other parameter as x.
func pathOf(rt route, id string) string {
	p := strings.ReplaceAll(rt.path, "{id}", id)
	for _, param := range []string{"{call}", "{message}", "{kind}", "{name}", "{path}", "{signin}"} {
		p = strings.ReplaceAll(p, param, "x")
	}
	p = strings.ReplaceAll(p, "{n}", "1")
	return p
}

// A key that forbids everything on s1 gets 403, recorded, on every route the
// door finds a session for (a session's, a turn's, a workspace's path) when
// it names s1, its turn or its workspace, and is not refused by the policy on
// s2's. Read off the route table, so a new route of those places is held too.
func TestSessionRuleHoldsOnEveryRouteOfItsPlace(t *testing.T) {
	t.Parallel()
	x := newSessionRuleEnv(t)
	k := keyWith(t, x.env, token, "not s1", `"policy":{"allow":[{"action":"read"},{"action":"write"},{"action":"delete"},{"action":"send"}],`+
		`"forbid":[{"action":"read","on":"Session::`+x.s1+`"},{"action":"write","on":"Session::`+x.s1+`"},{"action":"delete","on":"Session::`+x.s1+`"}]}`)
	n := 0
	for _, rt := range routes {
		var in, out string
		switch rt.in {
		case inPath:
			in, out = x.s1, x.s2
		case inTurn:
			in, out = x.t1, x.t2
		case inWorkspace:
			in = x.ws1
		default:
			continue
		}
		n++
		code, raw := with(t, x.env, k.Key, rt.method, pathOf(rt, in), "")
		if code != http.StatusForbidden || !strings.Contains(raw, "forbid") {
			t.Errorf("%s %s on s1's: %d %s, want 403 naming the forbid", rt.method, rt.path, code, raw)
		}
		if !refusedAs(t, x.env, rt.asks(), policy.Named(policy.Session, x.s1), k.ID, "on Session::"+x.s1) {
			t.Errorf("%s %s: no action.refused naming the session's forbid", rt.method, rt.path)
		}
		if out != "" {
			if code, raw := with(t, x.env, k.Key, rt.method, pathOf(rt, out), ""); strings.Contains(raw, `"rule":`) {
				t.Errorf("%s %s on s2's: %d %s, want no refusal by the policy", rt.method, rt.path, code, raw)
			}
		}
	}
	if n < 17 {
		t.Fatalf("only %d routes of a session's place: the table changed under this test", n)
	}
}

// An allow that names a session alone reads that session's turns, their
// record and the turn list's items of it, and nothing of another session. A
// line on a turn names no type there is: it is kept, and matches nothing.
func TestAllowOnASessionReadsItsTurns(t *testing.T) {
	t.Parallel()
	x := newSessionRuleEnv(t)
	k := keyWith(t, x.env, token, "s1 only", `"policy":{"allow":[{"action":"read","on":"Session::`+x.s1+`"}]}`)
	for _, p := range []string{"/api/v0/turns/" + x.t1, "/api/v0/turns/" + x.t1 + "/record", "/api/v0/sessions/" + x.s1} {
		if code, raw := with(t, x.env, k.Key, "GET", p, ""); code == http.StatusForbidden {
			t.Errorf("GET %s: %d %s, want it read", p, code, raw)
		}
	}
	if code, raw := with(t, x.env, k.Key, "GET", "/api/v0/turns/"+x.t2, ""); code != http.StatusForbidden {
		t.Errorf("another session's turn: %d %s, want 403", code, raw)
	}
	code, raw := with(t, x.env, k.Key, "GET", "/api/v0/turns", "")
	if code != http.StatusOK || !strings.Contains(raw, x.t1) || strings.Contains(raw, x.t2) {
		t.Errorf("the turn list: %d %s, want t1 and not t2", code, raw)
	}
	only := keyWith(t, x.env, token, "t1 only", `"policy":{"allow":[{"action":"read","on":"Turn::`+x.t1+`"}]}`)
	if code, raw := with(t, x.env, only.Key, "GET", "/api/v0/turns/"+x.t1, ""); code != http.StatusForbidden || !strings.Contains(raw, only.ID+": no allow matches") {
		t.Errorf("a turn allowed by its own id: %d %s, want 403", code, raw)
	}
}

// Lists leave out what a rule on a session forbids, and record nothing: the
// turn list with no session, the workspaces (by the sessions in them), the
// sessions, the ons (by the session watched and the one delivered to).
func TestSessionRuleLeavesItemsOut(t *testing.T) {
	t.Parallel()
	x := newSessionRuleEnv(t)
	code, raw := with(t, x.env, token, "POST", "/api/v0/ons", `{"event":"turn.completed","filter":{"session":"`+x.s1+`"},"session":"`+x.s2+`"}`)
	if code != http.StatusCreated {
		t.Fatalf("an on over s1: %d %s", code, raw)
	}
	var on OnView
	_ = json.Unmarshal([]byte(raw), &on)
	k := keyWith(t, x.env, token, "not s1", `"policy":{"allow":[{"action":"read"},{"action":"write"}],"forbid":[{"action":"read","on":"Session::`+x.s1+`"},{"action":"write","on":"Session::`+x.s1+`"}]}`)
	before := len(refusals(t, x.env))
	for _, c := range []struct{ path, gone, kept string }{
		{"/api/v0/turns", x.t1, x.t2},
		{"/api/v0/sessions", x.s1, x.s2},
		{"/api/v0/workspaces", x.ws1, ""},
		{"/api/v0/ons", on.ID, ""},
	} {
		code, raw := with(t, x.env, k.Key, "GET", c.path, "")
		if code != http.StatusOK || strings.Contains(raw, c.gone) || c.kept != "" && !strings.Contains(raw, c.kept) {
			t.Errorf("GET %s: %d %s, want %s left out", c.path, code, raw, c.gone)
		}
	}
	if n := len(refusals(t, x.env)); n != before {
		t.Errorf("a list recorded %d refusals; an item left out is not one", n-before)
	}
	// Named, the on is refused: removing it changes what s1's watch does.
	if code, raw := with(t, x.env, k.Key, "DELETE", "/api/v0/ons/"+on.ID, ""); code != http.StatusForbidden {
		t.Errorf("removing the on over s1: %d %s, want 403", code, raw)
	}
}

// The open event stream: a line that forbids a session holds on it for its
// whole life. The stream with no session sends s2's events and none of s1's,
// written after it opened.
func TestStreamHoldsTheLines(t *testing.T) {
	t.Parallel()
	x := newSessionRuleEnv(t)
	k := keyWith(t, x.env, token, "streams", `"policy":{"allow":[{"action":"read"}],"forbid":[{"action":"read","on":"Session::`+x.s1+`"}]}`)
	req := x.req(t, "GET", "/api/v0/events", nil)
	req.Header.Set("Authorization", "Bearer "+k.Key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("the stream: %v %v", resp, err)
	}
	defer resp.Body.Close()
	lines := make(chan string, 64)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	for _, s := range []string{x.s1, x.s2} {
		if code, raw := with(t, x.env, token, "POST", "/api/v0/events", `{"kind":"x.test.mark","session":"`+s+`","text":"mark `+s+`"}`); code != http.StatusCreated {
			t.Fatalf("an event in %s: %d %s", s, code, raw)
		}
	}
	for {
		line, ok := testwait.Recv2(t, "s2's event on the stream", lines)
		if !ok {
			t.Fatal("the stream ended before s2's event")
		}
		if strings.Contains(line, "mark "+x.s1) || strings.Contains(line, `"session":"`+x.s1+`"`) {
			t.Fatalf("the stream sent s1's event: %s", line)
		}
		if strings.Contains(line, "mark "+x.s2) {
			break
		}
	}
}

// A key whose lines name one session alone passes the door of the routes whose
// handler finds the session, and the handler decides on the one: removing an on.
func TestLinesOnOneSessionReachTheHandlersThatFindIt(t *testing.T) {
	t.Parallel()
	x := newSessionRuleEnv(t)
	on := func(turn, session string) string {
		t.Helper()
		v, err := x.q.RegisterOn(queue.DefaultTeam, queue.OnTurnCompleted, turn, session, "", queue.Maker{})
		if err != nil {
			t.Fatal(err)
		}
		return v.ID
	}
	on1, on2 := on(x.t1, x.s1), on(x.t2, x.s2)
	line := func(action string) string { return `{"action":"` + action + `","on":"Session::` + x.s1 + `"}` }
	k := keyWith(t, x.env, token, "s1 alone", `"policy":{"allow":[`+line("removeOn")+`]}`)
	for _, c := range []struct {
		method, path, body string
		want               int
	}{
		{"DELETE", "/api/v0/ons/" + on1, "", http.StatusNoContent},
		{"DELETE", "/api/v0/ons/" + on2, "", http.StatusForbidden},
	} {
		if code, raw := with(t, x.env, k.Key, c.method, c.path, c.body); code != c.want {
			t.Errorf("%s %s: %d %s, want %d", c.method, c.path, code, raw, c.want)
		}
	}
}
