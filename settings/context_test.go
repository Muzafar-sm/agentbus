package settings

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/settings/settingstest"
)

func fptr(f float64) *float64 { return &f }

// TestCompactionPointsAreFacts (A5): each harness's point is a fixed fact with
// its source, so the view never shows a stated default as the vendor's own.
// A4: the old gemini point named no harness, so it has none now, and a
// harness with no point gets no mark.
func TestCompactionPointsAreFacts(t *testing.T) {
	for _, c := range []struct {
		harness string
		want    float64
		source  string
	}{
		{"opencode", 0.85, SourceVendor},
		{"claude", 0.80, SourceDefault},
		{"codex", 0.80, SourceDefault},
	} {
		got, src, ok := CompactionPoint(c.harness)
		if !ok || got != c.want || src != c.source {
			t.Errorf("%s = %v %q (ok %v), want %v %q", c.harness, got, src, ok, c.want, c.source)
		}
	}
	for _, none := range []string{"gemini", "agy", "shell", "nope"} {
		if _, _, ok := CompactionPoint(none); ok {
			t.Errorf("%s has a point", none)
		}
	}
}

// A runner's own replay reads the history budget from its server (Remote),
// as control's reads its policy: every runner keeps the person's budget.
// A server that sends none gives the default; so does one that cannot be read.
func TestBudgetOnEveryStore(t *testing.T) {
	dir := t.TempDir()
	d := openTestDB(t, dir)
	if got := BudgetOf(d)(); got != 0.4 {
		t.Fatalf("a fresh database's budget = %v, want 0.4", got)
	}
	settingstest.Set(t, filepath.Join(dir, DBFile), `{"context.history_budget":0.3}`)
	if got := BudgetOf(d)(); got != 0.3 {
		t.Fatalf("the database's budget = %v, want 0.3", got)
	}
	send := 0.25
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(RunnerSettings{Permissions: DefaultPolicy(), Budget: send})
	}))
	defer srv.Close()
	r := &Remote{Server: srv.URL, Local: "/data"}
	if got := BudgetOf(r)(); got != 0.4 {
		t.Fatalf("a runner not enrolled yet: %v, want the default", got)
	}
	r.Enrolled("rn_1", "rt_x")
	if got := BudgetOf(r)(); got != 0.25 {
		t.Fatalf("the runner's budget = %v, want the server's 0.25", got)
	}
	send = 0
	if got := BudgetOf(r)(); got != 0.4 {
		t.Fatalf("a server that sends no budget: %v, want the default", got)
	}
}

// A turn's snapshot carries the history budget, read at the same moment as
// its policy: the database's policy key, and from a runner's server the
// budget it sends on its own first (a server from 0.6.7 to 0.6.10 sends it
// only there), else the policy's.
func TestSnapshotCarriesTheBudget(t *testing.T) {
	dir := t.TempDir()
	d := openTestDB(t, dir)
	if sn, err := Read(d); err != nil || sn.HistoryBudget != 0.4 {
		t.Fatalf("a fresh database's snapshot budget = %v (%v), want 0.4", sn.HistoryBudget, err)
	}
	settingstest.Set(t, filepath.Join(dir, DBFile), `{"context.history_budget":0.3}`)
	if sn, err := Read(d); err != nil || sn.HistoryBudget != 0.3 {
		t.Fatalf("the database's snapshot budget = %v (%v), want 0.3", sn.HistoryBudget, err)
	}
	p := DefaultPolicy()
	p.Context.HistoryBudget = fptr(0.5)
	for _, c := range []struct {
		name   string
		rs     RunnerSettings
		budget float64
	}{
		{"both sent", RunnerSettings{Permissions: p, Budget: 0.5}, 0.5},
		{"only on its own (0.6.7 to 0.6.10)", RunnerSettings{Permissions: DefaultPolicy(), Budget: 0.25}, 0.25},
		{"only in the policy", RunnerSettings{Permissions: p}, 0.5},
		{"neither (before 0.6.7)", RunnerSettings{Permissions: Policy{}}, 0.4},
	} {
		sn, err := FromRunner(c.rs)
		if err != nil || sn.HistoryBudget != c.budget {
			t.Errorf("%s: budget %v (%v), want %v", c.name, sn.HistoryBudget, err, c.budget)
		}
	}
}

// The history budget is a share above 0 and at most 1. Anything else is
// refused, in words that name the key.
func TestHistoryBudgetCheck(t *testing.T) {
	for _, bad := range []float64{0, 1.5, -0.1, math.NaN()} {
		p := Policy{Context: Context{HistoryBudget: &bad}}
		if err := p.Check(); err == nil || !strings.Contains(err.Error(), "history_budget") {
			t.Errorf("%v: %v, want a refusal naming history_budget", bad, err)
		}
	}
	p := Policy{Context: Context{HistoryBudget: fptr(1)}}
	if err := p.Check(); err != nil || p.HistoryBudget() != 1 {
		t.Fatalf("history_budget 1: %v %v", p.HistoryBudget(), err)
	}
	if DefaultPolicy().HistoryBudget() != 0.4 {
		t.Fatalf("the default history budget = %v, want 0.4", DefaultPolicy().HistoryBudget())
	}
}
