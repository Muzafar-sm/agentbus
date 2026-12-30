package api

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	gotoken "go/token"
	"io/fs"
	"net/http"
	"strings"
	"testing"

	"github.com/staysup/agentbus/ids"
)

// One function opens a session. A second place that makes a session.created, or
// that plans one past openSession, is a second set of rules for where a session
// opens, and fails here.
func TestOneDoorOpensASession(t *testing.T) {
	t.Parallel()
	set := gotoken.NewFileSet()
	pkgs, err := parser.ParseDir(set, ".", func(f fs.FileInfo) bool { return !strings.HasSuffix(f.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	opened, planned := 0, 0
	for _, f := range pkgs["api"].Files {
		for _, d := range f.Decls {
			fn, _ := d.(*ast.FuncDecl)
			if fn == nil {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.KeyValueExpr:
					k, _ := n.Key.(*ast.Ident)
					v, _ := n.Value.(*ast.SelectorExpr)
					if k == nil || v == nil || k.Name != "Kind" || v.Sel.Name != "SessionCreated" {
						return true
					}
					if opened++; fn.Name.Name != "openSession" {
						t.Errorf("%s makes a session.created in %s: open it through openSession", set.Position(n.Pos()), fn.Name.Name)
					}
				case *ast.AssignStmt: // sessionPlan.created
					for _, l := range n.Lhs {
						if s, _ := l.(*ast.SelectorExpr); s != nil && s.Sel.Name == "created" {
							if planned++; fn.Name.Name != "openSession" {
								t.Errorf("%s plans a session in %s: open it through openSession", set.Position(n.Pos()), fn.Name.Name)
							}
						}
					}
				}
				return true
			})
		}
	}
	if opened == 0 || planned == 0 {
		t.Fatalf("found %d places that make a session and %d that plan one: this test no longer reads the code", opened, planned)
	}
}

// With no folder, POST /api/v0/sessions and a first turn open the same kind of
// session, and the turns after either run in the same kind of place.
func TestASessionWithNoFolderOpensOneWay(t *testing.T) {
	t.Parallel()
	e, _ := scratchEnv(t)
	code, _, raw := postTurnBody(t, e, `{"agent":"Writer","prompt":"hi"}`)
	byTurn := startedOf(t, code, raw)

	body := `{"agent":"Writer","title":"Notes","idempotency_key":"s1"}`
	open := func(body string, want int) (CreateSessionResponse, string) {
		t.Helper()
		resp, raw := do(t, e.req(t, "POST", "/api/v0/sessions", strings.NewReader(body)))
		var s CreateSessionResponse
		if resp.StatusCode != want || json.Unmarshal([]byte(raw), &s) != nil {
			t.Fatalf("open %s: %d %s", body, resp.StatusCode, raw)
		}
		return s, raw
	}
	s, _ := open(body, http.StatusCreated)
	if s.Session == "" || s.Workspace != "" || s.Title != "Notes" {
		t.Fatalf("the session: %+v", s)
	}
	if again, _ := open(body, http.StatusCreated); again.Session != s.Session {
		t.Fatalf("the same request again made %s, want %s", again.Session, s.Session)
	}
	// Again once that agent has another name, and once another agent has its
	// old one: the same session, still its own agent's.
	writer := agentIDOf(t, e, "Writer")
	saveAgent(t, e, "PUT", "/api/v0/agents/"+string(writer), `{"name":"Author","harness":"claude","access":"subscription","mode":"direct"}`)
	if again, _ := open(body, http.StatusCreated); again.Session != s.Session {
		t.Fatalf("the same request after the rename made %s, want %s", again.Session, s.Session)
	}
	saveWorker(t, e, `{"name":"Writer","harness":"claude","access":"subscription","mode":"direct"}`)
	if again, _ := open(body, http.StatusCreated); again.Session != s.Session {
		t.Fatalf("the same request after the name moved made %s, want %s", again.Session, s.Session)
	}
	if had, _, err := e.store.SessionAgent(ids.SessionID(s.Session)); err != nil || had != writer {
		t.Fatalf("its agent is %s %v, want %s", had, err, writer)
	}
	code, st, raw := postTurnBody(t, e, fmt.Sprintf(`{"session":%q,"prompt":"hi"}`, s.Session))
	if code != http.StatusAccepted {
		t.Fatalf("its first turn: %d %s", code, raw)
	}
	a, b := turnJob(t, e, byTurn.Turn).Spec, turnJob(t, e, st.Turn).Spec
	if string(b.Scratch) != s.Session || string(b.Workspace) != s.Session {
		t.Errorf("its turn's place: %+v", b)
	}
	if !a.Made || b.Made { // whether the turn's own job write made its session
		t.Errorf("made: %v and %v", a.Made, b.Made)
	}
	a.Session, a.Scratch, a.Workspace, a.Made = b.Session, b.Scratch, b.Workspace, b.Made
	if x, y := fmt.Sprintf("%+v", a), fmt.Sprintf("%+v", b); x != y {
		t.Errorf("a first turn's job and a session's differ:\n%s\n%s", x, y)
	}
	for _, id := range []string{byTurn.Session, s.Session} {
		if owner, ok, err := e.store.ScratchOf(ids.SessionID(id)); err != nil || !ok || string(owner) != id {
			t.Errorf("the record's place of %s: %q %v %v", id, owner, ok, err)
		}
	}
	// With no agent, nothing says where it works.
	if _, raw := open(`{}`, http.StatusBadRequest); !strings.Contains(raw, "send agent") {
		t.Errorf("no agent and no place: %s", raw)
	}
}
