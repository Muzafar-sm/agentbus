package queue

// A session's copy belongs to its machine, never to a sign-in (machines.go,
// copyMachine; his decision, 2026-12-20). Nothing on control pins work to a
// run_ id but an attempt's own lease.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/ids"
)

var (
	// copiesAlias finds the alias a query gives the copies table.
	copiesAlias = regexp.MustCompile(`(?i)\bcopies\s+(?:AS\s+)?([a-z_]\w*)`)
	// bareRunner is the copies table's runner column compared unqualified,
	// in a literal that names the copies table.
	bareRunner = regexp.MustCompile(`(?i)(^|[^\w.])runner\s*(=|!=|<>|\bIN\b|\bNOT\b)`)
	sqlWords   = map[string]bool{"where": true, "set": true, "on": true, "join": true, "values": true, "order": true,
		"group": true, "limit": true, "left": true, "inner": true, "using": true}
)

// No query in queue/ reads a copy's runner column but copyMachine: not to
// compare it with a runner's id, not to join the runner that made the copy.
// A copy is on a machine, and every sign-in of the machine takes its
// sessions' turns. (2026-12-20: copies.runner = run_ stranded every session
// of a re-enrolled runner, because Take compared it with r.id.)
func TestNoQueryPinsACopyToASignIn(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		type lit struct {
			pos  token.Pos
			text string
		}
		var lits []lit
		aliases := map[string]bool{"copies": true}
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "copyMachine" {
				continue // the one place the column is read
			}
			ast.Inspect(d, func(n ast.Node) bool {
				b, ok := n.(*ast.BasicLit)
				if !ok || b.Kind != token.STRING {
					return true
				}
				s, err := strconv.Unquote(b.Value)
				if err != nil {
					return true
				}
				lits = append(lits, lit{b.Pos(), s})
				for _, m := range copiesAlias.FindAllStringSubmatch(s, -1) {
					if a := strings.ToLower(m[1]); !sqlWords[a] {
						aliases[a] = true
					}
				}
				return true
			})
		}
		for _, l := range lits {
			for a := range aliases {
				if regexp.MustCompile(`(?i)\b` + regexp.QuoteMeta(a) + `\.runner\b`).MatchString(l.text) {
					t.Errorf("%s: a query reads %s.runner of the copies table; read the copy's machine with copyMachine", fset.Position(l.pos), a)
				}
			}
			if strings.Contains(strings.ToLower(l.text), "copies") && bareRunner.MatchString(l.text) {
				t.Errorf("%s: a query over copies compares a runner column; read the copy's machine with copyMachine", fset.Position(l.pos))
			}
			checked++
		}
	}
	if checked == 0 {
		t.Fatal("no literal was checked")
	}
}

// The test above sees what it is for: it would have caught the take of
// 2026-12-20.
func TestNoQueryPinsACopyToASignInSeesTheOldTake(t *testing.T) {
	old := `SELECT 1 FROM copies s WHERE s.id = ? AND s.team = j.team AND s.runner = r.id AND s.closed IS NULL`
	if !regexp.MustCompile(`(?i)\bs\.runner\b`).MatchString(old) || copiesAlias.FindStringSubmatch(old)[1] != "s" {
		t.Fatal("the alias check misses the old take")
	}
	if !bareRunner.MatchString(`UPDATE copies SET removed = ? WHERE id = ? AND runner = ?`) {
		t.Fatal("the bare check misses the old Removed")
	}
}

// A machine's new sign-in takes its sessions' next turns, with or without an
// adopt step that recognised the older one, and the older sign-in's
// retirement ends none of them. A runner of another machine never takes them.
func TestANewSignInTakesItsMachinesSessions(t *testing.T) {
	for _, how := range []string{"approved", "enrolled", "no adopt"} {
		t.Run(how, func(t *testing.T) {
			q, clk := open(t)
			old := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
			first := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA})
			runJob(t, q, old, Result{})
			far := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conB})
			caps := &Capabilities{Wall: testWall(), Machine: conA}
			var again Runner
			switch how {
			case "approved":
				again = approvedSignIn(t, q, caps)
			case "enrolled":
				clk.add(RunnerFresh + time.Second)
				var err error
				if again, err = q.RegisterRunner(DefaultTeam, "again", nil, HashToken(NewID("tok_")), caps); err != nil {
					t.Fatal(err)
				}
			default:
				// A new row of the machine and the old one retired, with no
				// move of anything: what adopt did on 2026-12-20 when it
				// matched no older row.
				again = twinRunner(t, q, caps)
				if _, err := q.db.Exec(`UPDATE runners SET removed = ? WHERE id = ?`, nanos(clk.now()), old.ID); err != nil {
					t.Fatal(err)
				}
			}
			if again.ID == old.ID || again.Stranded != 0 {
				t.Fatalf("the new sign-in: %s, stranded %d", again.ID, again.Stranded)
			}
			var retired bool
			if err := q.db.QueryRow(`SELECT removed IS NOT NULL FROM runners WHERE id = ?`, old.ID).Scan(&retired); err != nil || !retired {
				t.Fatalf("the older sign-in is not retired: %v", err)
			}
			next := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Session: ids.SessionID(first.Session)})
			if got := takes(t, q, far); got != "" {
				t.Fatalf("a runner of another machine took %s", got)
			}
			j, _ := take(t, q, again)
			if j.ID != next.ID {
				t.Fatalf("the new sign-in took %s, want the session's next turn %s", j.ID, next.ID)
			}
			if j.Workspace == nil || j.Workspace.Machine != conA {
				t.Fatalf("its workspace: %+v", j.Workspace)
			}
		})
	}
}

// Removing the machine, every sign-in of it, still ends its sessions' work
// (removed.go): the copy's machine is gone, whichever sign-in made the copy.
func TestRemovingTheMachineEndsTheSessionOfAnOlderSignIn(t *testing.T) {
	q, clk := open(t)
	old := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	first := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA})
	runJob(t, q, old, Result{})
	approvedSignIn(t, q, &Capabilities{Wall: testWall(), Machine: conA})
	next := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Session: ids.SessionID(first.Session)})
	clk.add(RunnerFresh + time.Second)
	if err := q.RemoveRunner(DefaultTeam, conA); err != nil {
		t.Fatal(err)
	}
	got := state(t, q, next.ID)
	if r, _ := ReadResult(got.Result); got.State != Failed || !strings.HasSuffix(r.Refused, "which was removed, so the session takes no more turns; start a new session") {
		t.Fatalf("the queued turn: %s %q", got.State, r.Refused)
	}
}
