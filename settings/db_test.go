package settings

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/settings/settingstest"
	"github.com/staysup/agentbus/testwait"
)

func fixedNow() time.Time { return time.Date(2026, 11, 12, 1, 2, 3, 0, time.UTC) }

func openTestDB(t *testing.T, dir string) *DB {
	t.Helper()
	d, err := OpenDB(filepath.Join(dir, DBFile), fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// stored is the raw value of a setting's row.
func stored(t *testing.T, d *DB, name string) string {
	t.Helper()
	var v string
	if err := d.db.QueryRow(`SELECT value FROM settings WHERE name = ?`, name).Scan(&v); err != nil {
		return ""
	}
	return v
}

// The defaults in code are DefaultPolicy: a change of fill() that is not
// also a change of the defaults, with its upgrade step, fails here.
func TestDefaultsAreDefaultPolicy(t *testing.T) {
	if !reflect.DeepEqual(flatten(defaultPolicy()), flatten(DefaultPolicy())) {
		t.Fatalf("the defaults differ from DefaultPolicy: change a default in defaults.go, with an upgrade step")
	}
}

// The defaults write out every key: a key they leave out would take fill()'s
// value, so a later change of fill() would change a default with no upgrade
// step to keep the old value.
func TestDefaultsWrittenInFull(t *testing.T) {
	d := defaultPolicy()
	filled := d
	filled.fill()
	as, _ := json.Marshal(d)
	fs, _ := json.Marshal(filled)
	if string(as) != string(fs) {
		t.Errorf("the defaults leave out a key:\n written %s\n filled  %s", as, fs)
	}
}

// A new database reads as the defaults and holds nothing. What an earlier
// release stored is read on top of the defaults, at its settings version, and
// again after a restart. A key the row leaves out keeps its default.
func TestDBPolicyReadsWhatIsStored(t *testing.T) {
	dir := t.TempDir()
	d := openTestDB(t, dir)
	p, v0, err := d.Policy()
	if err != nil || !reflect.DeepEqual(flatten(p), flatten(DefaultPolicy())) || v0 == "" {
		t.Fatalf("new: %+v %q %v", p, v0, err)
	}
	if got := stored(t, d, SettingPermissions); got != "" {
		t.Fatalf("a new database holds %s", got)
	}
	settingstest.Set(t, filepath.Join(dir, DBFile), `{"home_files":["~/.gitconfig"]}`)
	settingstest.Set(t, filepath.Join(dir, DBFile), `{"context.history_budget":0.3}`)
	check := func(when string) Version {
		t.Helper()
		s, err := Read(d)
		if err != nil || !slices.Equal(s.Policy.HomeFiles, []string{"~/.gitconfig"}) || s.Policy.HistoryBudget() != 0.3 ||
			s.Revision != 2 || s.PolicyVersion == v0 {
			t.Fatalf("%s: %+v %v", when, s, err)
		}
		return s.PolicyVersion
	}
	v := check("stored")
	d.Close()
	d = openTestDB(t, dir)
	if again := check("reopened"); again != v {
		t.Fatalf("reopened at %q, was %q", again, v)
	}
	if in, _ := d.Info(); in.Version != 2 || !in.Changed.Equal(time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("info %+v", in)
	}
}

// A stored change the record refused waits in the database and is handed over
// again, the same id, until the record takes it, across a restart too.
func TestStoredChangeReachesTheRecord(t *testing.T) {
	old := RetryEvery
	RetryEvery = 20 * time.Millisecond
	defer func() { RetryEvery = old }()
	dir := t.TempDir()
	path := filepath.Join(dir, DBFile)
	d := openTestDB(t, dir)
	var mu sync.Mutex
	var got []Change
	var down = true
	setDown := func(v bool) { mu.Lock(); down = v; mu.Unlock() }
	count := func() int { mu.Lock(); defer mu.Unlock(); return len(got) }
	sink := func(c Change) error {
		mu.Lock()
		defer mu.Unlock()
		if down {
			return errors.New("record down")
		}
		got = append(got, c)
		return nil
	}
	settingstest.Set(t, path, `{"home_files":["~/one"]}`)
	d.SetSink(sink, nil)
	if n := d.Publish(); n != 1 {
		t.Fatalf("%d waiting, want 1", n)
	}
	// Closed with the event still waiting, and opened again.
	d.Close()
	d = openTestDB(t, dir)
	setDown(false)
	d.SetSink(sink, nil)
	if n := count(); n != 1 {
		t.Fatalf("%d handed over after the restart, want 1", n)
	}
	// Taken once: the next look hands nothing over again.
	if n := d.Publish(); n != 0 || count() != 1 {
		t.Fatalf("%d waiting and %d handed over", n, count())
	}
	// The retry hands over what a refusal left, with no other call.
	setDown(true)
	settingstest.Set(t, path, `{"home_files":["~/two"]}`)
	if n := d.Publish(); n != 1 {
		t.Fatalf("%d waiting, want 1", n)
	}
	setDown(false)
	testwait.Until(t, "the retry to hand the change over", func() bool { return count() == 2 })
	mu.Lock()
	defer mu.Unlock()
	if got[0].Version != 1 || got[1].Version != 2 || got[0].Setting != SettingPermissions || got[0].ID == "" || got[0].ID == got[1].ID ||
		!slices.Equal(got[0].Keys, []string{"home_files"}) {
		t.Fatalf("handed over %+v", got)
	}
}

// A stored policy that a build cannot use is an *Error that says where it is.
func TestDBBrokenPolicy(t *testing.T) {
	for row, why := range map[string]string{`{"context.history_budget":5}`: "history_budget", `not json`: "not readable"} {
		d := openTestDB(t, t.TempDir())
		if _, err := d.db.Exec(`INSERT INTO settings(name, value, updated) VALUES ('permissions', ?, '')`, row); err != nil {
			t.Fatal(err)
		}
		var se *Error
		if _, _, err := d.Policy(); !errors.As(err, &se) || !strings.Contains(se.Why, why) || !strings.Contains(se.Fix, DBFile) {
			t.Errorf("%s: %v", row, err)
		}
		if _, err := Read(d); !errors.As(err, &se) {
			t.Errorf("%s: a snapshot of it: %v", row, err)
		}
	}
}

// A stored policy that holds commands, the switch retired in 0.5, reads with
// the rest of its changes, and the stored row is not rewritten by reading.
func TestDBRetiredCommandsKey(t *testing.T) {
	d := openTestDB(t, t.TempDir())
	row := `{"commands":false}`
	if _, err := d.db.Exec(`INSERT INTO settings(name, value, updated) VALUES ('permissions', ?, '')`, row); err != nil {
		t.Fatal(err)
	}
	p, _, err := d.Policy()
	if err != nil {
		t.Fatalf("policy: %+v %v", p, err)
	}
	if got := stored(t, d, SettingPermissions); got != row {
		t.Errorf("stored %s, want %s", got, row)
	}
}
