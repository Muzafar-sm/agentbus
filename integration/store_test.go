package integration

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/queue"
)

// bundled are the made-up packages of these tests: any name has one, but gone,
// at an address of its own. none takes no secret.
func bundled(name string) (Record, bool) {
	if name == "gone" {
		return Record{}, false
	}
	r := Record{Name: name, Secret: "integration/" + name, From: &From{Package: name, Version: 9},
		MCP: &MCP{Endpoint: "https://" + name + ".example", Tools: []ServerTool{{Name: "get_me", Kind: KindRead}, {Name: "new", Kind: KindSend}}}}
	if name == "none" {
		r.Secret, r.MCP.Auth = "", AuthNone
	}
	return r, true
}

// storeAt opens the store in the jobs.db at path, as the command does.
func storeAt(t *testing.T, path string) (*Store, *queue.Queue) {
	t.Helper()
	q, err := queue.Open(path, nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	s, err := Open(q, bundled)
	if err != nil {
		t.Fatal(err)
	}
	return s, q
}

func newStore(t *testing.T) (*Store, *queue.Queue) {
	return storeAt(t, filepath.Join(t.TempDir(), "jobs.db"))
}

func set(version string) func() (string, error) {
	return func() (string, error) { return version, nil }
}

// due are the integrations' events the record is owed: their kinds and names.
func due(t *testing.T, q *queue.Queue) (out []string) {
	t.Helper()
	facts, err := q.DueFacts(100)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range facts {
		if d.What == queue.DueIntegrationChanged {
			out = append(out, d.Integration.Kind+" "+d.Integration.Name)
		}
	}
	return out
}

// What is added, bound and removed is what a store opened again reads, and each
// add and removal, and nothing else, is due to the record.
func TestStoreKeepsInJobsDB(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.db")
	s, q := storeAt(t, path)
	added := time.Date(2026, 12, 24, 1, 2, 3, 4, time.UTC)
	gh := Record{Name: "gh", Secret: "integration/gh", Added: added, From: &From{Package: "gh", Version: 3},
		MCP: &MCP{Endpoint: "https://a.example", Tools: []ServerTool{{Name: "get_me", Kind: KindRead, Inputs: map[string]any{"type": "object"}}}}}
	for _, r := range []Record{gh, {Name: "ab", Secret: "integration/ab"}} {
		if err := s.Add(Caller{By: json.RawMessage(`{"kind":"person"}`)}, r, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Remove(Caller{}, "ab", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Bind(Caller{}, "gh", set("v2")); err != nil {
		t.Fatal(err)
	}
	if got, want := due(t, q), []string{"added gh", "added ab", "removed ab"}; !slices.Equal(got, want) {
		t.Errorf("due %v, want %v", got, want)
	}
	facts, _ := q.DueFacts(1)
	if d := facts[0].Integration; string(d.Package) != `{"package":"gh","version":3}` || string(d.By) != `{"kind":"person"}` {
		t.Errorf("the add says package %s by %s", d.Package, d.By)
	}
	q.Close()
	again, _ := storeAt(t, path)
	got := again.List()
	if len(got) != 1 || !got[0].Same(gh) || got[0].SecretVersion != "v2" || len(got[0].Served()) != 1 {
		t.Fatalf("opened again: %+v", got)
	}
	// What is kept is what the package does not say: the address and the kinds
	// are the package's now, whatever the add's were.
	if got[0].MCP.Endpoint != "https://gh.example" || got[0].From.Version != 3 || len(got[0].MCP.Tools) != 2 {
		t.Errorf("opened again, not as its package makes it: %+v", got[0].MCP)
	}
	if data, err := rowAt(t, path); err != nil || strings.Contains(data, "example") {
		t.Errorf("the row names an address: %s %v", data, err)
	}
}

// rowAt is the one row of integrations in the jobs.db at path.
func rowAt(t *testing.T, path string) (data string, err error) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return "", err
	}
	defer db.Close()
	return data, db.QueryRow(`SELECT data FROM integrations`).Scan(&data)
}

// One whose package is gone has no form, and takes no secret; it is there again
// with the package, and its removal is told the secret it took.
func TestAPackageThatIsGone(t *testing.T) {
	t.Parallel()
	s, _ := newStore(t)
	if err := s.Add(Caller{}, Record{Name: "gone", Secret: "integration/gone", SecretVersion: "v1"}, nil); err != nil {
		t.Fatal(err)
	}
	r, has := s.Get("gone")
	if !has || !r.Gone() || len(r.Endpoints()) != 3 || len(r.Hosts()) != 0 || (&Edge{}).Usable(r) == nil {
		t.Fatalf("kept %+v", r)
	}
	if err := s.Bind(Caller{}, "gone", func() (string, error) { t.Error("a secret was set"); return "v2", nil }); !errors.Is(err, ErrGone) {
		t.Errorf("a set: %v", err)
	}
	told := ""
	if err := s.Remove(Caller{}, "gone", func(secret string) error { told = secret; return nil }); err != nil || told != "integration/gone" {
		t.Errorf("a removal: %v, told of %q", err, told)
	}
}

// A change refused by its check, by what is kept or by the database keeps
// nothing, in the store or in the file, and owes the record nothing.
func TestAChangeThatFailsWasNeverMade(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.db")
	s, q := storeAt(t, path)
	stop := errors.New("no")
	if err := s.Add(Caller{}, Record{Name: "gh"}, func() error { return stop }); !errors.Is(err, stop) || len(s.List()) != 0 {
		t.Fatalf("a refused add: %v, kept %v", err, s.List())
	}
	if err := s.Add(Caller{}, Record{Name: "gh"}, nil); err != nil {
		t.Fatal(err)
	}
	// The mark cannot be written: the change it is part of is not made either.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TRIGGER no_mark BEFORE INSERT ON integration_changes BEGIN SELECT RAISE(ABORT, 'full'); END`); err != nil {
		t.Fatal(err)
	}
	if s.Add(Caller{}, Record{Name: "ab"}, nil) == nil || s.Remove(Caller{}, "gh", nil) == nil {
		t.Error("a change whose mark cannot be written was made")
	}
	if err := s.Add(Caller{}, Record{Name: "gh"}, nil); !errors.Is(err, ErrExists) {
		t.Errorf("a name kept: %v", err)
	}
	if err := s.Remove(Caller{}, "ab", nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("a name not kept: %v", err)
	}
	if err := s.Remove(Caller{}, "gh", func(string) error { return stop }); !errors.Is(err, stop) {
		t.Errorf("a refused removal: %v", err)
	}
	if err := s.Bind(Caller{}, "gh", func() (string, error) { return "v9", stop }); !errors.Is(err, stop) {
		t.Errorf("a refused set: %v", err)
	}
	if got := due(t, q); !slices.Equal(got, []string{"added gh"}) {
		t.Errorf("due %v, want the one add", got)
	}
	again, err := Open(q, bundled)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range []*Store{s, again} {
		if l := x.List(); len(l) != 1 || l[0].Name != "gh" || l[0].SecretVersion != "" {
			t.Errorf("kept %+v, want gh as it was", l)
		}
	}
}

// Refresh and Bind change only the integration they name, and Refresh only the
// same one, of one add, at the same version of its secret.
func TestRefreshAndBindChangeOnlyTheSame(t *testing.T) {
	t.Parallel()
	s, _ := newStore(t)
	at := time.Unix(1, 0).UTC()
	read := &MCP{Endpoint: "https://a.example", Tools: []ServerTool{{Name: "new", Kind: KindRead, Inputs: map[string]any{"type": "object"}}}}
	for _, r := range []Record{{Name: "gh", Secret: "integration/gh", SecretVersion: "v1", Added: at}, {Name: "none", Added: at}} {
		if err := s.Add(Caller{}, r, nil); err != nil {
			t.Fatal(err)
		}
	}
	names := func() (out []string) {
		now, _ := s.Get("gh")
		for _, t := range now.Served() {
			out = append(out, t.Name)
		}
		return out
	}
	for what, r := range map[string]Record{
		"another add":     {Name: "gh", SecretVersion: "v1", Added: at.Add(1), MCP: read},
		"another version": {Name: "gh", SecretVersion: "v2", Added: at, MCP: read},
		"none kept":       {Name: "other", SecretVersion: "v1", Added: at, MCP: read},
	} {
		if err := s.Refresh(Caller{}, r, nil); err != nil {
			t.Fatal(what, err)
		}
		if len(names()) != 0 || len(s.List()) != 2 {
			t.Errorf("%s: refreshed %+v", what, s.List())
		}
	}
	if err := s.Refresh(Caller{}, Record{Name: "gh", SecretVersion: "v1", Added: at, MCP: read}, nil); err != nil {
		t.Fatal(err)
	}
	if got := names(); !slices.Equal(got, []string{"new"}) {
		t.Errorf("the same one serves %v", got)
	}
	if now, _ := s.Get("gh"); now.MCP.Tools[1].Kind != KindSend {
		t.Errorf("a tool's kind is not its package's: %+v", now.MCP.Tools)
	}
	for name, want := range map[string]error{"none": ErrNoSecret, "other": ErrNotFound} {
		if err := s.Bind(Caller{}, name, func() (string, error) { t.Error(name + ": a secret was set"); return "v3", nil }); !errors.Is(err, want) {
			t.Errorf("a set for %s: %v, want %v", name, err, want)
		}
	}
	if now, _ := s.Get("none"); now.SecretVersion != "" || len(s.List()) != 2 {
		t.Errorf("one that takes no secret was bound: %+v", s.List())
	}
}

func TestStoreHoldsNoMoreThanItsBound(t *testing.T) {
	t.Parallel()
	s, _ := newStore(t)
	for i := range MaxIntegrations {
		if err := s.Add(Caller{}, Record{Name: "n" + strconv.Itoa(i)}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Add(Caller{}, Record{Name: "more"}, nil); !errors.Is(err, ErrFull) {
		t.Fatalf("one more: %v", err)
	}
}

// Changes made at once each start from what the one before left.
func TestChangesAtOnceLoseNone(t *testing.T) {
	t.Parallel()
	s, q := newStore(t)
	done := make(chan error)
	const n = 20
	for i := range n {
		go func() { done <- s.Add(Caller{}, Record{Name: "n" + strconv.Itoa(i)}, nil) }()
	}
	for range n {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	again, err := Open(q, bundled)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.List()) != n || len(again.List()) != n {
		t.Fatalf("%d listed, %d kept, want %d", len(s.List()), len(again.List()), n)
	}
}

type badRows struct{ Backend }

func (badRows) Integrations() ([]json.RawMessage, error) {
	return []json.RawMessage{json.RawMessage(`{"name":`)}, nil
}

// A row that cannot be read is ErrUnread, and the store does not open.
func TestStoreDamagedRow(t *testing.T) {
	t.Parallel()
	if _, err := Open(badRows{}, bundled); !errors.Is(err, ErrUnread) {
		t.Fatalf("a damaged row: %v, want ErrUnread", err)
	}
}
