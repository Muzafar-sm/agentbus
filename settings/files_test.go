package settings

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The file store, end to end: a missing file is the defaults; an edit by hand
// is read on the next call and changes the version; a broken file is an Error
// that says where and what. Protected names the data folder's own files.
func TestFilesPolicy(t *testing.T) {
	dir := t.TempDir()
	f := NewFiles(dir)
	path := filepath.Join(dir, PolicyFile)
	p, v0, err := f.Policy()
	if err != nil || v0 != noFile || !reflect.DeepEqual(p, DefaultPolicy()) {
		t.Fatalf("missing: %+v %q %v", p, v0, err)
	}
	writeFile(t, path, "home_files = [\"~/.npmrc\"]\n")
	got, v1, err := f.Policy()
	if err != nil || v1 == v0 || !slices.Equal(got.HomeFiles, []string{"~/.npmrc"}) {
		t.Fatalf("after an edit: %+v %q %v", got, v1, err)
	}
	writeFile(t, path, "# mine\nhome_files = mine\n")
	_, v2, err := f.Policy()
	var se *Error
	if !errors.As(err, &se) || se.Setting != "permissions" || !strings.Contains(se.Where, PolicyFile) || !strings.Contains(se.Why, "line 2") ||
		v2 == v1 || strings.Contains(err.Error(), dir) {
		t.Fatalf("a broken file: %#v", err)
	}
	want := []string{PolicyFile, AgentsFile, ToolsFile, "token", "turn_keys", "ab.sock", "turns_token", "enroll_token", "events.db", "jobs.db", DBFile, "address"}
	for i := range want {
		want[i] = filepath.Join(dir, want[i])
	}
	if got := f.Protected(); !slices.Equal(got, want) {
		t.Errorf("Protected %q, want %q", got, want)
	}
}

// A runner's store reads the server's settings with its own token, and
// turns every way of not having them into an Error that says
// why: not enrolled, a server that cannot be reached, one without the route,
// and one whose settings cannot be used.
func TestRemote(t *testing.T) {
	var status int
	var sawToken string
	var gone bool // the server has no settings route
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawToken = r.Header.Get("Authorization")
		if gone || r.URL.Path != "/api/v0/runner/settings" || r.Method != "GET" {
			http.NotFound(w, r)
			return
		}
		if status != 200 {
			w.WriteHeader(status)
			w.Write([]byte(`{"error":"the permissions file permissions.toml in the data folder cannot be used: line 2"}`))
			return
		}
		p := DefaultPolicy()
		p.HomeFiles = []string{"~/.gitconfig"}
		json.NewEncoder(w).Encode(RunnerSettings{Permissions: p, PermissionsVersion: "v1", SettingsVersion: 7})
	}))
	defer srv.Close()
	r := &Remote{Server: srv.URL, Local: "/data"}
	var se *Error
	if _, _, err := r.Policy(); !errors.As(err, &se) || !strings.Contains(se.Why, "not enrolled") {
		t.Fatalf("before enrolling: %v", err)
	}
	r.Enrolled("rn_1", "rt_secret")
	status = 200
	p, v, err := r.Policy()
	if err != nil || v != "v1" || !slices.Equal(p.HomeFiles, []string{"~/.gitconfig"}) || sawToken != "Bearer rt_secret" {
		t.Fatalf("Policy: %+v %q %v %q", p, v, err, sawToken)
	}
	// One read gives all of it, with the settings version a turn records.
	if sn, err := Read(r); err != nil || sn.Revision != 7 || sn.PolicyVersion != "v1" || sn.Policy.HomeFiles[0] != "~/.gitconfig" {
		t.Fatalf("Snapshot: %+v %v", sn, err)
	}
	if got := r.Protected(); !slices.Equal(got, []string{"/data/runner.json", "/data/events.db", "/data/folders.json", "/data/build"}) {
		t.Fatalf("Protected: %q", got)
	}
	status = 503
	if _, _, err := r.Policy(); !errors.As(err, &se) || !strings.Contains(se.Why, "line 2") || se.Where != remoteWhere {
		t.Fatalf("broken on the server: %v", err)
	}
	gone = true
	if _, _, err := r.Policy(); !errors.As(err, &se) || !strings.Contains(se.Why, "404") {
		t.Fatalf("no route: %v", err)
	}
	srv.Close()
	if _, _, err := r.Policy(); !errors.As(err, &se) || !strings.Contains(se.Why, "could not be reached") || strings.Contains(err.Error(), "rt_secret") {
		t.Fatalf("unreachable: %v", err)
	}
}

func writeFile(t *testing.T, path, s string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
}
