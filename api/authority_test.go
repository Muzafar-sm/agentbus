package api

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"go/types"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

// rulesEnv is an API on a settings database, whose runner tokens are grants'
// keys, filled in by the test after it reads the rule versions it needs.
func rulesEnv(t *testing.T, grants map[string]run.Grant) (*env, *settings.DB) {
	t.Helper()
	db, err := settings.OpenDB(filepath.Join(t.TempDir(), settings.DBFile), nil)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewUnstartedServer(nil)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	a, err := New(Config{Store: st, Keys: keysOf(token), Port: port, BaseURL: "http://127.0.0.1:" + port, Settings: db,
		RunnerTokens: fakeTurns(st, grants)})
	if err != nil {
		t.Fatal(err)
	}
	srv.Config.Handler = a
	srv.Start()
	t.Cleanup(func() { srv.Close(); st.Close(); db.Close() })
	return &env{srv: srv, api: a, store: st, port: port}, db
}

func callAs(t *testing.T, e *env, tok, method, path, body string) (int, string) {
	t.Helper()
	var r *http.Request
	if body != "" {
		r, _ = http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r, _ = http.NewRequest(method, e.srv.URL+path, nil)
	}
	r.Header.Set("Authorization", "Bearer "+tok)
	resp, out := do(t, r)
	return resp.StatusCode, out
}

// O2.2: every grant names the record's owner, the owner's token's and an
// agent's alike, and an event an agent's request writes carries the owner
// beside the agent's turn.
func TestGrantsAndEventsNameTheOwner(t *testing.T) {
	t.Parallel()
	grants := map[string]run.Grant{"abr_t": {Session: "s1", Turn: "t_1", Root: "s1"}}
	e, _ := rulesEnv(t, grants)
	owner := e.store.Owner()
	if !strings.HasPrefix(owner, "own_") || len(owner) != len("own_")+16 {
		t.Fatalf("owner id %q", owner)
	}
	for _, tok := range []string{token, "abr_t"} {
		r := httptest.NewRequest("GET", "/api/v0/version", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		g, ok := e.api.authorized(r)
		if !ok || string(g.Owner) != owner {
			t.Errorf("%s: grant owner %q, want %q", tok[:5], g.Owner, owner)
		}
	}
	e.api.changed(event.Event{Kind: event.ToolsListed, Session: "s1", Turn: "t_1", Origin: &event.Origin{Kind: event.OriginAsked, Session: "s0", Turn: "t_0"}}, "")
	recs, err := e.store.After(0, store.Filter{}, 10)
	if err != nil || len(recs) == 0 {
		t.Fatalf("%v %d", err, len(recs))
	}
	for _, rec := range recs {
		var ev event.Event
		if err := json.Unmarshal(rec.Data, &ev); err != nil || ev.Owner != owner || ev.Turn != "t_1" || ev.Origin == nil {
			t.Errorf("event %s: owner %q turn %q origin %v (%v)", rec.Kind, ev.Owner, ev.Turn, ev.Origin, err)
		}
	}
}

// O2.1: no route branches on what kind of token it was sent. Only the door
// (authority.go) and the token check (api.go) read which token it was: a
// handler asks the caller's grant and limits.
func TestOneDoor(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := gotoken.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") || f == "authority.go" || f == "api.go" {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				switch sel.Sel.Name {
				case "TurnsOnly", "TurnsGrant", "ForTurn":
					t.Errorf("%s: %s reads what kind of token was sent; ask the caller's grant", fset.Position(sel.Pos()), sel.Sel.Name)
				}
			}
			return true
		})
	}
}

// Every route a turn token can reach says what it may do there, in its own doc
// or in turnTokenDoc, and turnTokenDoc names only operations that are.
func TestTurnTokenDocs(t *testing.T) {
	t.Parallel()
	ops := map[string]bool{}
	for i := range routes {
		rt := &routes[i]
		ops[rt.op] = true
		if rt.public || rt.self || !forEveryTurn(rt) {
			continue
		}
		if turnTokenDoc[rt.op] == "" && !strings.Contains(rt.doc, "turn token") {
			t.Errorf("%s %s: a turn token may call it, and its doc does not say how", rt.method, rt.path)
		}
		if strings.Contains(strings.ToLower(rt.doc), "main token only") {
			t.Errorf("%s %s: a turn token may call it, and its doc says the main token only", rt.method, rt.path)
		}
	}
	for op := range turnTokenDoc {
		if !ops[op] {
			t.Errorf("turnTokenDoc names %s, which is no route", op)
		}
	}
}

// A turn's token whose grant names no turn still carries an agent's limits:
// which limits a grant gets follows from its having no key's id, never from a field the
// token's maker may leave empty.
func TestTurnGrantWithoutTurnIsNoOwner(t *testing.T) {
	t.Parallel()
	grants := map[string]run.Grant{"abr_blank": {Session: "s1", Root: "s1"}}
	e, _ := rulesEnv(t, grants)
	for _, path := range []string{"/api/v0/subscriptions"} {
		if code, _ := callAs(t, e, "abr_blank", "GET", path, ""); code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", path, code)
		}
	}
	// It traces back to no key, so nothing lets it do anything, a list too.
	if code, out := callAs(t, e, "abr_blank", "GET", "/api/v0/workspaces", ""); code != http.StatusForbidden || !strings.Contains(out, "no key") {
		t.Errorf("workspaces: %d %s", code, out)
	}
}

// forbiddenSites are the places in this package's code that answer 403, each
// as "function: what it answers": a writeError with StatusForbidden, a call
// of a refuse helper, a reach's refused, and the outside an atX place sets.
func forbiddenSites(t *testing.T) map[string]string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	fset := gotoken.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			name := fn.Name.Name
			if fn.Recv != nil && len(fn.Recv.List) == 1 {
				name = types.ExprString(fn.Recv.List[0].Type) + "." + name
			}
			name = strings.TrimPrefix(name, "*")
			add := func(n ast.Node, e ast.Expr) {
				out[name+": "+types.ExprString(e)] = fset.Position(n.Pos()).String()
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.CallExpr:
					id, ok := n.Fun.(*ast.Ident)
					switch {
					case !ok:
					case id.Name == "writeError" && len(n.Args) == 3 && types.ExprString(n.Args[1]) == "http.StatusForbidden":
						add(n, n.Args[2])
					case (id.Name == "refuse" || id.Name == "refused") && len(n.Args) == 1:
						add(n, n.Args[0])
					}
				case *ast.ReturnStmt:
					switch name {
					case "agentLimits.route", "agentLimits.refusal", "API.sendRefusal":
						if len(n.Results) > 0 {
							if lit, ok := n.Results[0].(*ast.BasicLit); !ok || lit.Value != `""` {
								add(n, n.Results[0])
							}
						}
					}
				case *ast.AssignStmt:
					for i, l := range n.Lhs {
						if id, ok := l.(*ast.Ident); ok && id.Name == "outside" && i < len(n.Rhs) {
							add(n, n.Rhs[i])
						}
					}
				case *ast.ValueSpec:
					for i, id := range n.Names {
						if id.Name == "outside" && i < len(n.Values) {
							add(n, n.Values[i])
						}
					}
				}
				return true
			})
		}
	}
	return out
}

// The three limits an agent's refusals may come from (O2.3), and what is no
// agent's limit at all: a refusal every caller gets.
const (
	limWhere   = "1: where its edits land, and its key's sessions"
	limBrake   = "2: the owner's brakes"
	limOwn     = "3: never its own brakes"
	limNoAgent = "not an agent's limit"
	// limPass is a helper that writes what its caller hands it: each caller's
	// refusal is listed on its own.
	limPass = "a helper: its callers' refusals are listed"
)

// agentRefusals is every 403 this package answers, by the limit it keeps. A
// new one fails TestAgentRefusalsAreTheThree until it is named here, and a
// refusal no limit covers does not belong: an agent may do what its owner may,
// narrowed by the three only (his call, 2026-11-25).
var agentRefusals = map[string]string{
	`API.ServeHTTP: "no preflight is answered on this path"`:                                   limNoAgent,
	`API.ServeHTTP: "the Host header must name this service on 127.0.0.1, localhost or [::1]"`: limNoAgent,
	`API.ServeHTTP: "this origin is not allowed"`:                                              limNoAgent,
	`API.signIn: "a sign-in code is taken only from this service's own address"`:               limNoAgent,
	`API.runnerLogin: "a machine asks to join only with agentbus join, not from a web page"`:   limNoAgent,
	`API.askOf: turnSessionTwice`:                                                              limNoAgent, // a turn named in two sessions at once
	// A copy that is not the turn's own: where its edits land.
	`API.mayWorkIn: why`:                    limWhere,
	`agentLimits.watch: turnDeliverRefused`: limWhere,
	// A key's policy, changed by a key that may not, or to more than there is
	// to give (DESIGN_policy.md, section 6), a turn's too: its key's.
	`API.updateKey: "a key only narrows itself: " + widens.Why`:                   limOwn,
	`API.updateKey: gap.Error()`:                                                  limOwn,
	`API.updateKey: "only the key itself, or a key above it, changes its policy"`: limOwn,
	`API.updateKey: "only the root key changes its own policy"`:                   limOwn,
	// Asking and its results.
	`API.askChecks: msg`:      limPass,
	`API.askChecks: why`:      limPass, // sendRefusal's
	`API.checkTimerTurn: why`: limPass, // sendRefusal's, on a timer a turn makes
	// Its own session, and its key's (sendRefusal): each says the one rule.
	`API.sendRefusal: turnSendRefused`:             limWhere,
	`API.sendRefusal: turnSendNoSession`:           limWhere,
	`API.sendRefusal: turnSendNoOwner`:             limWhere,
	`API.sendRefusal: turnSendNotKeys`:             limWhere,
	`API.sendRefusal: turnSendCopy`:                limWhere,
	`API.sendRefusal: turnSendFolder`:              limWhere,
	`API.firstTurn: turnSendFolder`:                limWhere, // the same, on the session it opens
	`API.checkTimerTurn: turnSendFolder`:           limWhere, // the same, on a timer a turn makes
	`API.timerCaller: "the timer's key has ended"`: limBrake,
	// A copy's promise: no turn it asks for in scratch goes without the box.
	`API.mayAskUnboxed: turnUnboxedRefused`: limWhere,
	// A copy's scratch own goes on no machine but its own.
	`API.scratchMachine: scratchOtherMachine`: limWhere,
	// A push through an integration that the edge refuses: a ref other than
	// the branches its package names, a delete or a non-fast-forward. The
	// owner's rules for that integration, set in its package.
	`API.integrationHTTP: refused.Why`: limBrake,
	// The owner ended a key the work needs: the agent's, or one above it.
	`API.turnAgent: why.Error()`: limBrake,
	`API.writeKeyEnded: a.endedWhy(callerOf(r), err) + ", so nothing new is started or made with it or below it"`: limBrake,
	// Sessions and workspaces.
	// An archive removes files: the person's own hand only
	// (his call, 2026-12-22, DESIGN_session_lifecycle).
	`API.updateSession: turnArchiveRefused`:                                    limWhere,
	`API.folderPlace: agentPathRefused`:                                        limWhere, // a typed folder, as a folder.check
	`agentLimits.home: "a turn token has no workspace to create a session in"`: limWhere,
	`API.workspaceAuthority: agentNoWorkspace`:                                 limWhere,
	`API.homeFiles: homeRefused`:                                               limWhere,
	`API.startMachineAction: agentPathRefused`:                                 limWhere, // a machine acts only for a reach of the whole machine
	`API.foldersOf: agentNoWorkspace`:                                          limWhere,
	// A shell turn (run_command): what POST /api/v0/commands held a command to.
	`API.shellTurn: commandLimitUnknown`: limWhere,
	`API.shellTurn: commandNoStart`:      limWhere,
	// Commands an agent hands to AgentBus (H1).
	`refuseLimit: commandBeyondTurn + limit`: limWhere, // the turn's shell wall the command would leave
}

// O2.3: every refusal an agent's turn can get is one of the three limits. A
// 403 added anywhere in this package, a class withheld from agents that is not
// admin, or a route an agent holds the class for but can never reach, fails
// here until it names its limit, or goes.
func TestAgentRefusalsAreTheThree(t *testing.T) {
	t.Parallel()
	sites := forbiddenSites(t)
	for site, at := range sites {
		if _, ok := agentRefusals[site]; !ok {
			t.Errorf("%s: a new refusal %q. Name which of the three limits it keeps in agentRefusals, or remove it: an agent may do what its owner may", at, site)
		}
	}
	for site := range agentRefusals {
		if _, ok := sites[site]; !ok {
			t.Errorf("agentRefusals names %q, which is no refusal any more: remove it", site)
		}
	}
}

// O2.3: what an agent may now do, as its owner may, and each of the three
// limits holding. A Copy agent (s_asker in ws_a) and a Direct one (s_d on
// reachM1) over seedReach's record.
func TestAgentMayWhatOwnerMay(t *testing.T) {
	t.Parallel()
	grants := map[string]run.Grant{
		"abr_copy":   {Session: "s_asker", Turn: "t_copy", Root: "s_asker"},
		"abr_direct": {Session: "s_d", Turn: "t_direct", Root: "s_d"},
	}
	e, _ := rulesEnv(t, grants)
	seedReach(t, e.store)
	may := func(tok, method, path, body string) string {
		t.Helper()
		code, out := callAs(t, e, tok, method, path, body)
		if code == http.StatusForbidden || code == http.StatusUnauthorized {
			t.Errorf("%s %s %s: %d %s, want it allowed", tok, method, path, code, out)
		}
		return out
	}
	refused := func(tok, method, path, body, want string) {
		t.Helper()
		if code, out := callAs(t, e, tok, method, path, body); code != http.StatusForbidden || !strings.Contains(out, want) {
			t.Errorf("%s %s %s: %d %s, want 403 %q", tok, method, path, code, out, want)
		}
	}
	lists := func(out string, in, out2 []string) {
		t.Helper()
		for _, s := range in {
			if !strings.Contains(out, `"`+s+`"`) {
				t.Errorf("the list lacks %s: %s", s, out)
			}
		}
		for _, s := range out2 {
			if strings.Contains(out, `"`+s+`"`) {
				t.Errorf("the list holds %s, outside the reach: %s", s, out)
			}
		}
	}

	// What it may now do. A list holds what its key may read, wherever it works.
	lists(may("abr_copy", "GET", "/api/v0/sessions", ""), []string{"s_asker", "s_mine", "s_sib", "s_made", "s_other", "s_d", "s_e", "s_f"}, nil)
	lists(may("abr_copy", "GET", "/api/v0/workspaces", ""), []string{"ws_a", "ws_made", "ws_other", "ws_d", "ws_e", "ws_f"}, nil)
	// A Direct agent reaches what the person reaches: every machine.
	lists(may("abr_direct", "GET", "/api/v0/sessions", ""), []string{"s_d", "s_e", "s_asker", "s_other", "s_f"}, nil)
	lists(may("abr_direct", "GET", "/api/v0/workspaces", ""), []string{"ws_d", "ws_e", "ws_a", "ws_f"}, nil)
	// Rename a session or bring one back, start or continue a turn in one, write a program
	// event there (its origin names the agent), read the tools, runners,
	// version, settings and approvals.
	may("abr_copy", "PATCH", "/api/v0/sessions/s_mine", `{"title":"named by a turn","archived":false}`)
	may("abr_copy", "POST", "/api/v0/events", `{"kind":"x.prog.note","session":"s_mine"}`)
	for _, path := range []string{"/api/v0/tools", "/api/v0/runners", "/api/v0/version", "/api/v0/settings",
		"/api/v0/settings", "/api/v0/approvals", "/api/v0/folders"} {
		may("abr_copy", "GET", path, "")
	}
	recs, err := e.store.After(0, store.Filter{Session: "s_mine", Only: true}, 100)
	if err != nil {
		t.Fatal(err)
	}
	var wrote bool
	for _, rec := range recs {
		var ev event.Event
		if json.Unmarshal(rec.Data, &ev) == nil && ev.Kind == "x.prog.note" {
			wrote = ev.Origin != nil && ev.Origin.Session == "s_asker" && ev.Origin.Turn == "t_copy"
		}
	}
	if !wrote {
		t.Errorf("the agent's program event does not name it as origin")
	}
	// A Direct agent makes a Direct workspace of its machine: no wider than it
	// is. The body passes the door; what follows is the route's.
	may("abr_direct", "POST", "/api/v0/workspaces", `{"folder":"/f/new","mode":"direct"}`)

	// It reads, renames and writes a note in another session: its key does not
	// say no. An archive stays the person's.
	may("abr_copy", "PATCH", "/api/v0/sessions/s_other", `{"title":"named by another"}`)
	may("abr_copy", "POST", "/api/v0/events", `{"kind":"x.prog.note","session":"s_other"}`)
	may("abr_copy", "GET", "/api/v0/sessions/s_e/events", "")
	refused("abr_copy", "PATCH", "/api/v0/sessions/s_other", `{"archived":true}`, turnArchiveRefused)
	// Limit 1, where its edits land: a turn that works in a copy opens no
	// session in a place but its own. A Direct agent works
	// anywhere (his call, 2026-12-10).
	refused("abr_copy", "POST", "/api/v0/sessions", `{"workspace":"ws_other"}`, turnWorkspaceRefused)
	refused("abr_copy", "POST", "/api/v0/workspaces", `{"folder_ref":"fld_ws_a","mode":"direct"}`, agentNoWorkspace)
	may("abr_direct", "GET", "/api/v0/sessions/s_f", "")
	may("abr_direct", "POST", "/api/v0/workspaces", `{"folder":"/f/x","machine":"`+reachM2+`","mode":"direct"}`)

	// Limit 2, never its own brakes: no saved agents, tools, runners, keys or
	// sign-ins, from a Copy agent. A Direct
	// agent holds the person's grant: each passes its door, and what follows
	// is the route's.
	for _, tok := range []string{"abr_copy", "abr_direct"} {
		for _, c := range [][3]string{
			{"POST", "/api/v0/agents", "{}"},
			// A package grants nothing: an agent made from one passes the
			// same door as any create.
			{"POST", "/api/v0/agents", `{"from":{"package":"test_lead"},"with":{"harness":"claude"}}`},
			{"DELETE", "/api/v0/agents/a1", ""},
			{"POST", "/api/v0/tools", "{}"},
			{"POST", "/api/v0/runners/r1/remove", ""},
			{"PUT", "/api/v0/subscriptions/anthropic/key", "{}"},
			{"GET", "/api/v0/subscriptions", ""},
			{"PUT", "/api/v0/secrets/model/anthropic", `{"value":"FAKE-copy-turn-secret-0123456789"}`},
			{"DELETE", "/api/v0/secrets/model/anthropic", ""},
		} {
			if tok == "abr_direct" {
				may(tok, c[0], c[1], c[2])
				continue
			}
			// Each is at the permissions level, which its key forbids.
			refused(tok, c[0], c[1], c[2], "key_copy forbid permissions")
		}
	}
}
