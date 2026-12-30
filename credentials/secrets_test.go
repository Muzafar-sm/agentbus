package credentials

import (
	"bytes"
	"context"
	cryptotls "crypto/tls"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/staysup/agentbus/tokenshape"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/redact"
)

// marked is the made-up value these tests keep and look for. Not a key.
const marked = "sk-ant-api03-FAKEsecretstoreMARK0123456789abcdef"

func value(t *testing.T, s string) Value {
	t.Helper()
	v, err := NewValue([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func name(t *testing.T, s string) Name {
	t.Helper()
	n, err := ParseName(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// files is a Files in a temporary folder, with its record.
func files(t *testing.T) (*Files, *[]Change) {
	t.Helper()
	var rec []Change
	f := &Files{Dir: filepath.Join(t.TempDir(), "secrets"), Record: func(c Change) error {
		rec = append(rec, c)
		return nil
	}, Now: func() time.Time { return time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC) }}
	return f, &rec
}

var anyVersion = Write{Expect: Expect{Any: true}}

// A Value shows [secret] wherever it is printed, encoded or logged, alone
// or inside another value.
func TestValueNeverShows(t *testing.T) {
	v := value(t, marked)
	type holder struct {
		V Value
		P *Value
	}
	h := holder{V: v, P: &v}
	var outs []string
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%T %v"} {
		outs = append(outs, fmt.Sprintf(verb, v), fmt.Sprintf(verb, h), fmt.Sprintf(verb, &v))
	}
	outs = append(outs, fmt.Sprint(v), fmt.Sprintln(v, h), v.String())
	for _, x := range []any{v, h, &v, []Value{v}, map[string]Value{"k": v}} {
		b, err := json.Marshal(x)
		if err != nil {
			t.Fatal(err)
		}
		outs = append(outs, string(b))
	}
	var buf bytes.Buffer
	for _, lg := range []*slog.Logger{slog.New(slog.NewJSONHandler(&buf, nil)), slog.New(slog.NewTextHandler(&buf, nil))} {
		lg.Info("set", "value", v, "holder", h)
		lg.Info("set", slog.Any("v", v))
	}
	outs = append(outs, buf.String())
	for _, o := range outs {
		if strings.Contains(o, marked) || strings.Contains(o, fmt.Sprintf("%x", marked)) {
			t.Fatalf("the value shows: %s", o)
		}
	}
	if got := fmt.Sprintf("%v", v); got != Hidden {
		t.Fatalf("%%v = %q, want %q", got, Hidden)
	}
	if b, _ := json.Marshal(v); string(b) != `"[secret]"` {
		t.Fatalf("json = %s", b)
	}
	if !strings.Contains(buf.String(), Hidden) {
		t.Fatalf("slog wrote no %s: %s", Hidden, buf.String())
	}
}

func TestNamesAndValues(t *testing.T) {
	for _, s := range []string{"model/anthropic", "login/codex", "integration/github", "a/b", "x_1/y-2"} {
		if n, err := ParseName(s); err != nil || n.String() != s {
			t.Errorf("%q: %v %q", s, err, n)
		}
	}
	for _, s := range []string{"", "model", "model/", "/x", "model/anthropic/x", "Model/x", "model/a.b", "../x", "model/..",
		"model/ x", "-a/b", strings.Repeat("a", 65) + "/b"} {
		if _, err := ParseName(s); !errors.Is(err, ErrBadName) {
			t.Errorf("%q: %v, want ErrBadName", s, err)
		}
	}
	// A value the redactor would not remember is refused (review
	// t_4d53537a56f00bca): short, plain words, or only digits.
	for _, s := range []string{"", "  ", "a b", "a\nb", strings.Repeat("k", MaxKeyLen+1), "FAKE1234", "abcdefghijklmnopqrstuvwxyz",
		"model/anthropic.key-name", "12345678901234567890"} {
		_, err := NewValue([]byte(s))
		if !errors.Is(err, ErrBadValue) {
			t.Errorf("%q: %v, want ErrBadValue", s, err)
		}
		if err != nil && strings.Contains(err.Error(), "k") && strings.Contains(err.Error(), strings.Repeat("k", 10)) {
			t.Errorf("the error quotes the value: %v", err)
		}
	}
	// The zero name and value are refused.
	f, _ := files(t)
	if _, err := f.Set(Name{}, value(t, marked), anyVersion); !errors.Is(err, ErrBadName) {
		t.Fatal(err)
	}
	if _, err := f.Set(name(t, "model/anthropic"), Value{}, anyVersion); !errors.Is(err, ErrBadValue) {
		t.Fatal(err)
	}
}

// Set, Status, List and Remove: names, times, who and versions; the file is
// the owner's only; the record holds the change and no value.
func TestFilesSetStatusRemove(t *testing.T) {
	f, rec := files(t)
	n := name(t, "model/anthropic")
	by := json.RawMessage(`{"kind":"person","key_name":"laptop"}`)
	if s, err := f.Status(n); err != nil || s.Set {
		t.Fatalf("before: %+v %v", s, err)
	}
	s, err := f.Set(n, value(t, "  "+marked+"\n"), Write{By: by, Expect: Expect{None: true}})
	if err != nil {
		t.Fatal(err)
	}
	if !s.Set || s.Version == "" || s.Source != SourceControl || string(s.SetBy) != string(by) || s.SetAt.IsZero() {
		t.Fatalf("status %+v", s)
	}
	if strings.Contains(fmt.Sprintf("%+v %#v", s, s), marked) {
		t.Fatal("the status shows the value")
	}
	fi, err := os.Stat(f.file(n))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file %v %v", fi, err)
	}
	if di, err := os.Stat(f.Dir); err != nil || di.Mode().Perm() != 0o700 {
		t.Fatalf("folder %v %v", di, err)
	}
	if len(*rec) != 1 || (*rec)[0].Kind != ChangeSet || (*rec)[0].Name != n || (*rec)[0].Version != s.Version || string((*rec)[0].By) != string(by) {
		t.Fatalf("record %+v", *rec)
	}
	if b, _ := json.Marshal(*rec); strings.Contains(string(b), marked) {
		t.Fatal("the record holds the value")
	}
	// A second new-only set is refused; a stale version is refused; the
	// current one is taken.
	if _, err := f.Set(n, value(t, marked+"2"), Write{Expect: Expect{None: true}}); !errors.Is(err, ErrChanged) {
		t.Fatalf("new-only over a kept one: %v", err)
	}
	if _, err := f.Set(n, value(t, marked+"2"), Write{Expect: Expect{Version: "0000"}}); !errors.Is(err, ErrChanged) {
		t.Fatalf("stale: %v", err)
	}
	if _, err := f.Set(n, value(t, marked+"2"), Write{}); !errors.Is(err, ErrNoExpect) {
		t.Fatalf("no expect: %v", err)
	}
	s2, err := f.Set(n, value(t, marked+"2"), Write{Expect: Expect{Version: s.Version}})
	if err != nil || s2.Version == s.Version {
		t.Fatalf("set again: %+v %v", s2, err)
	}
	list, err := f.List()
	if err != nil || len(list) != 1 || list[0].Name != n || list[0].Version != s2.Version {
		t.Fatalf("list %+v %v", list, err)
	}
	// Remove names the version; a stale one is refused; none kept is no
	// error and records nothing.
	if err := f.Remove(n, Write{Expect: Expect{Version: s.Version}}); !errors.Is(err, ErrChanged) {
		t.Fatalf("stale remove: %v", err)
	}
	if err := f.Remove(n, Write{By: by, Expect: Expect{Version: s2.Version}}); err != nil {
		t.Fatal(err)
	}
	if got := (*rec)[len(*rec)-1]; got.Kind != ChangeRemoved || got.Name != n || string(got.By) != string(by) {
		t.Fatalf("record %+v", got)
	}
	before := len(*rec)
	if err := f.Remove(n, anyVersion); err != nil || len(*rec) != before {
		t.Fatalf("remove of none: %v, %d records", err, len(*rec)-before)
	}
	if list, _ := f.List(); len(list) != 0 {
		t.Fatalf("list after remove %+v", list)
	}
}

// A change whose record cannot be written is undone: the old value stays,
// and a new name leaves no file.
func TestFilesUnrecordedChangeIsUndone(t *testing.T) {
	f, _ := files(t)
	n := name(t, "model/openai")
	s, err := f.Set(n, value(t, marked), anyVersion)
	if err != nil {
		t.Fatal(err)
	}
	f.Record = func(Change) error { return errors.New("store full") }
	if _, err := f.Set(n, value(t, marked+"new"), anyVersion); !errors.Is(err, ErrNotRecorded) {
		t.Fatalf("set: %v", err)
	}
	if got, _ := f.Status(n); got.Version != s.Version {
		t.Fatalf("the old secret was not kept: %+v", got)
	}
	if err := f.Remove(n, anyVersion); !errors.Is(err, ErrNotRecorded) {
		t.Fatalf("remove: %v", err)
	}
	if got, _ := f.Status(n); got.Version != s.Version {
		t.Fatalf("the removed secret was not put back: %+v", got)
	}
	other := name(t, "model/gemini")
	if _, err := f.Set(other, value(t, marked), anyVersion); !errors.Is(err, ErrNotRecorded) {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.file(other)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a new name left its file: %v", err)
	}
	f.Record = nil
	if _, err := f.Set(other, value(t, marked), anyVersion); !errors.Is(err, ErrNotRecorded) {
		t.Fatalf("a store with no record took a change: %v", err)
	}
}

// vendor is a fake vendor every call of its Sender reaches, whatever host
// the URL names: its dialer, which is handed only an address, connects
// here. It keeps the headers of each call it is sent.
type vendor struct {
	mu   sync.Mutex
	got  []http.Header
	via  *Sender
	url  string // the vendor's base URL
	host string // its host:port
}

func (v *vendor) calls() []http.Header {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]http.Header(nil), v.got...)
}

func newVendor(t *testing.T) *vendor {
	t.Helper()
	v := &vendor{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v.mu.Lock()
		v.got = append(v.got, r.Header.Clone())
		v.mu.Unlock()
		w.WriteHeader(200)
	}))
	t.Cleanup(srv.Close)
	v.url, v.host = srv.URL, srv.Listener.Addr().String()
	v.via = NewSender(SenderOptions{})
	return v
}

// Use sends the call with the value on it to the entry's host only, in
// place of the stand-in, and never into a home. It is sealed: the caller's
// own request never holds the value, the copy is handed to no code of the
// caller's (Via is a Sender), and the reply names the caller's request
// (Codex P1 of step 1, TODO:287; Codex P1 of step 2).
func TestFilesUseCallHostOnlySealed(t *testing.T) {
	f, _ := files(t)
	n := name(t, "model/anthropic")
	if _, err := f.Set(n, value(t, marked), anyVersion); err != nil {
		t.Fatal(err)
	}
	call := func(url string) *http.Request {
		r, err := http.NewRequest("POST", url, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Authorization", "Bearer stand-in")
		return r
	}
	for _, c := range []struct {
		url, host string
		req       func(*http.Request)
	}{
		{"http://evil.example/v1/messages", "api.anthropic.com", nil},
		{"http://api.anthropic.com.evil.example/v1/messages", "api.anthropic.com", nil},
		{"http://api.anthropic.com:8443/v1/messages", "api.anthropic.com", nil},
		{"http://api.anthropic.com/v1/messages", "", nil},
		{"http://api.anthropic.com/v1/messages", "api.anthropic.com", func(r *http.Request) { r.Host = "evil.example" }},
	} {
		r := call(c.url)
		if c.req != nil {
			c.req(r)
		}
		v := newVendor(t)
		var resp *http.Response
		err := f.Use(n, Call{Req: r, Host: c.host, Header: "X-Api-Key", Via: v.via, Reply: &resp})
		var m *Missing
		if !errors.As(err, &m) {
			t.Errorf("%s for %q: %v, want refused", c.url, c.host, err)
		}
		if len(v.calls()) != 0 || resp != nil || strings.Contains(fmt.Sprint(r.Header), marked) {
			t.Errorf("%s: the call was sent, or the value went on it", c.url)
		}
	}
	var resp *http.Response
	sender := newVendor(t).via
	for _, bad := range []Call{{Host: "api.anthropic.com", Via: sender, Reply: &resp},
		{Req: call("http://api.anthropic.com/v1"), Host: "api.anthropic.com", Reply: &resp},
		{Req: call("http://api.anthropic.com/v1"), Host: "api.anthropic.com", Via: sender}} {
		if err := f.Use(n, bad); err == nil {
			t.Fatal("a call with no request, no sender or no reply took the value")
		}
	}
	v := newVendor(t)
	_, port, _ := net.SplitHostPort(v.host)
	r := call("http://LOCALHOST:" + port + "/v1/messages")
	if err := f.Use(n, Call{Req: r, Host: "localhost:" + port, Header: "X-Api-Key", Via: v.via, Reply: &resp}); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(v.calls()) != 1 {
		t.Fatalf("sent %d", len(v.calls()))
	}
	if got := v.calls()[0]; got.Get("X-Api-Key") != marked || got.Get("Authorization") != "" {
		t.Fatalf("the copy sent: authorization %q", got.Get("Authorization"))
	}
	if r.Header.Get("Authorization") != "Bearer stand-in" || r.Header.Get("X-Api-Key") != "" {
		t.Fatal("the caller's request changed")
	}
	if resp == nil || resp.Request != r {
		t.Fatal("the reply does not name the caller's request")
	}
	v = newVendor(t)
	r = call(v.url + "/v1")
	if err := f.Use(n, Call{Req: r, Host: v.host, Via: v.via, Reply: &resp}); err != nil || v.calls()[0].Get("Authorization") != "Bearer "+marked {
		t.Fatalf("bearer: %v", err)
	}
	resp.Body.Close()
	// Basic, as git's own HTTP endpoints take a token, and hidden as the
	// value is once encoded.
	v = newVendor(t)
	r = call(v.url + "/o/r.git/info/refs")
	if err := f.Use(n, Call{Req: r, Host: v.host, Basic: "x-access-token", Via: v.via, Reply: &resp}); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	enc := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + marked))
	if v.calls()[0].Get("Authorization") != "Basic "+enc {
		t.Fatal("basic: not sent as Basic base64(user:value)")
	}
	if r.Header.Get("Authorization") != "Bearer stand-in" {
		t.Fatal("basic: the caller's request changed")
	}
	if strings.Contains(redact.String("got "+enc), enc) {
		t.Fatal("basic: the encoded form is not hidden")
	}
	for _, bad := range []Call{{Req: call(v.url + "/x"), Host: v.host, Basic: "a:b", Via: v.via, Reply: &resp},
		{Req: call(v.url + "/x"), Host: v.host, Basic: "u", Header: "X-Api-Key", Via: v.via, Reply: &resp}} {
		if err := f.Use(n, bad); err == nil {
			t.Fatalf("basic %q with header %q taken", bad.Basic, bad.Header)
		}
	}
	if len(v.calls()) != 1 {
		t.Fatalf("basic: a refused call was sent (%d calls)", len(v.calls()))
	}
	var env []string
	if err := f.Use(n, Home{Dir: t.TempDir(), Env: &env, Tool: "codex"}); err == nil || len(env) != 0 {
		t.Fatalf("control's store filled a home: %v %v", err, len(env))
	}
	var m *Missing
	v = newVendor(t)
	if err := f.Use(name(t, "model/xai"), Call{Req: call("http://api.x.ai/v1"), Host: "api.x.ai", Via: v.via, Reply: &resp}); !errors.As(err, &m) || strings.Contains(m.Why, marked) || len(v.calls()) != 0 {
		t.Fatalf("not set: %v", err)
	}
	if !strings.Contains(m.Why, "PUT /api/v0/secrets/model/xai") {
		t.Fatalf("not set says no route: %q", m.Why)
	}
}

// A change whose record fails and whose undo fails too says so: it never
// answers that nothing changed (review t_4d53537a56f00bca).
func TestFilesUndoThatFailsSaysSo(t *testing.T) {
	f, _ := files(t)
	n := name(t, "model/openai")
	if _, err := f.Set(n, value(t, marked), anyVersion); err != nil {
		t.Fatal(err)
	}
	dir := f.Dir
	// A path below a file: no undo can write or remove there.
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.Record = func(Change) error {
		f.Dir = filepath.Join(blocked, "secrets")
		return errors.New("store full")
	}
	if err := f.Remove(n, anyVersion); !errors.Is(err, ErrNotUndone) {
		t.Fatalf("remove: %v, want ErrNotUndone", err)
	}
	f.Dir = dir
	if _, err := f.Set(name(t, "model/gemini"), value(t, marked), anyVersion); !errors.Is(err, ErrNotUndone) {
		t.Fatalf("set: %v, want ErrNotUndone", err)
	}
}

// A change holds the store's write lock while its record is written, so
// Status, List and Use, which take its read lock, wait for it (review
// t_4d53537a56f00bca). It checks the writer's side only: that each reader
// takes the read lock is read in the code, not tested here.
func TestFilesReadsWaitForTheRecord(t *testing.T) {
	f, _ := files(t)
	held := false
	f.Record = func(Change) error {
		if f.mu.TryRLock() {
			f.mu.RUnlock()
			return nil
		}
		held = true
		return nil
	}
	if _, err := f.Set(name(t, "model/openai"), value(t, marked), anyVersion); err != nil {
		t.Fatal(err)
	}
	if !held {
		t.Fatal("a read could run while the change was being recorded")
	}
}

// A file under a secret's name that is not a regular file is unusable and
// never opened, so it blocks nothing (review t_4d53537a56f00bca).
func TestFilesOddFileIsUnusable(t *testing.T) {
	f, _ := files(t)
	n := name(t, "model/openai")
	if err := os.MkdirAll(f.file(n), 0o700); err != nil {
		t.Fatal(err)
	}
	if s, err := f.Status(n); err != nil || !s.Unusable || s.Set {
		t.Fatalf("status %+v %v", s, err)
	}
	if l, err := f.List(); err != nil || len(l) != 1 || !l[0].Unusable {
		t.Fatalf("list %+v %v", l, err)
	}
	big := name(t, "model/xai")
	if err := os.WriteFile(f.file(big), make([]byte, maxKept+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := f.Status(big); err != nil || !s.Unusable {
		t.Fatalf("a large file: %+v %v", s, err)
	}
}

// A file under a secret's name that was never read (too large, or no
// regular file) is put back whole when a change of it is undone, and is
// gone only once a change is recorded (review t_683d4209c3fad2e0).
func TestFilesUndoKeepsAnUnreadFile(t *testing.T) {
	f, _ := files(t)
	n := name(t, "model/xai")
	if err := os.MkdirAll(f.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	big := bytes.Repeat([]byte("x"), maxKept+1)
	if err := os.WriteFile(f.file(n), big, 0o600); err != nil {
		t.Fatal(err)
	}
	record := f.Record
	f.Record = func(Change) error { return errors.New("store full") }
	if err := f.Remove(n, anyVersion); !errors.Is(err, ErrNotRecorded) {
		t.Fatalf("remove: %v", err)
	}
	if _, err := f.Set(n, value(t, marked), anyVersion); !errors.Is(err, ErrNotRecorded) {
		t.Fatalf("set: %v", err)
	}
	if b, err := os.ReadFile(f.file(n)); err != nil || !bytes.Equal(b, big) {
		t.Fatalf("the unread file was not put back whole: %v", err)
	}
	f.Record = record
	if _, err := f.Set(n, value(t, marked), anyVersion); err != nil {
		t.Fatal(err)
	}
	if s, _ := f.Status(n); !s.Set {
		t.Fatalf("status %+v", s)
	}
	entries, _ := os.ReadDir(f.Dir)
	if len(entries) != 1 {
		t.Fatalf("files left in the folder: %v", entries)
	}
}

// leftovers are the files in f.Dir that are no secret's: set aside, or
// never installed.
func leftovers(t *testing.T, f *Files) []string {
	t.Helper()
	entries, err := os.ReadDir(f.Dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			out = append(out, e.Name())
		}
	}
	return out
}

// stopAt makes a change stop at step, as a process stopped there would: it
// goes no further, and the folder is left as that step found it.
type stopped struct{}

func stopAt(f *Files, step string) {
	f.pause = func(s string) {
		if s == step {
			panic(stopped{})
		}
	}
}

func cutShort(t *testing.T, change func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != (stopped{}) {
			t.Fatalf("the change was not stopped where asked: %v", r)
		}
	}()
	change()
}

// A set stopped before its new value is installed leaves the old secret in
// place under its name; the next start removes what it left (review
// t_a1346695b5aa7f98: the old file was moved aside first, and a stop there
// left the name with no secret).
func TestFilesSetStoppedKeepsTheOld(t *testing.T) {
	f, _ := files(t)
	n := name(t, "model/anthropic")
	s, err := f.Set(n, value(t, marked), anyVersion)
	if err != nil {
		t.Fatal(err)
	}
	stopAt(f, "install")
	cutShort(t, func() { _, _ = f.Set(n, value(t, marked+"new"), anyVersion) })
	// A new start of control on the same folder.
	again := &Files{Dir: f.Dir, Record: f.Record}
	if got, err := again.Status(n); err != nil || got.Version != s.Version {
		t.Fatalf("after a stopped set: %+v %v, want the old version %s", got, err, s.Version)
	}
	if err := again.Tidy(); err != nil {
		t.Fatal(err)
	}
	if l := leftovers(t, again); len(l) != 0 {
		t.Fatalf("start left %v", l)
	}
	if got, _ := again.Status(n); got.Version != s.Version {
		t.Fatalf("tidy changed the secret: %+v", got)
	}
}

// A remove whose record is stored but whose old file cannot be deleted says
// so, and the next change, or the next start, deletes it (review
// t_a1346695b5aa7f98: it answered success and left the value in a hidden
// file for good).
func TestFilesRemoveSaysWhenItCannotClean(t *testing.T) {
	f, _ := files(t)
	// The folder can no longer be written once the remove is recorded and
	// its old file marked so.
	f.pause = func(step string) {
		if step == "drop" {
			if err := os.Chmod(f.Dir, 0o500); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Cleanup(func() { _ = os.Chmod(f.Dir, 0o700) })
	for i, retry := range []func() error{
		// The next change: a remove of a name with nothing kept.
		func() error { return f.Remove(name(t, "model/none"), anyVersion) },
		// The next start.
		func() error { return (&Files{Dir: f.Dir}).Tidy() },
	} {
		n := name(t, "model/openai")
		if _, err := f.Set(n, value(t, marked), anyVersion); err != nil {
			t.Fatal(err)
		}
		err := f.Remove(n, anyVersion)
		if !errors.Is(err, ErrNotCleaned) || strings.Contains(err.Error(), marked) {
			t.Fatalf("%d: remove: %v, want ErrNotCleaned", i, err)
		}
		if s, _ := f.Status(n); s.Set {
			t.Fatalf("%d: the secret is still set", i)
		}
		if err := os.Chmod(f.Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if l := leftovers(t, f); len(l) != 1 {
			t.Fatalf("%d: leftovers %v, want the one file set aside", i, l)
		}
		if err := retry(); err != nil {
			t.Fatalf("%d: retry: %v", i, err)
		}
		if l := leftovers(t, f); len(l) != 0 {
			t.Fatalf("%d: the retry left %v", i, l)
		}
	}
}

// A remove stopped after its file is moved aside and before its record
// keeps that file at the next start, and the start logs it by name and
// store, never the value (his ruling 2026-12-18: keep data; before it, the
// start deleted the secret's only copy).
func TestFilesRemoveStoppedKeepsTheCopy(t *testing.T) {
	f, rec := files(t)
	n := name(t, "model/openai")
	if _, err := f.Set(n, value(t, marked), anyVersion); err != nil {
		t.Fatal(err)
	}
	before := len(*rec)
	stopAt(f, "record")
	cutShort(t, func() { _ = f.Remove(n, anyVersion) })
	if len(*rec) != before {
		t.Fatal("the stopped remove was recorded")
	}
	var logs []string
	again := &Files{Dir: f.Dir, Record: f.Record, Logf: func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }}
	if err := again.Tidy(); err != nil {
		t.Fatal(err)
	}
	l := leftovers(t, again)
	if len(l) != 1 || !strings.HasPrefix(l[0], removingPrefix+"model.openai.") {
		t.Fatalf("the copy was not kept: %v", l)
	}
	b, err := os.ReadFile(filepath.Join(again.Dir, l[0]))
	if err != nil || !strings.Contains(string(b), marked) {
		t.Fatalf("the kept copy is not whole: %v", err)
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "name=model/openai") || !strings.Contains(logs[0], "store=control") ||
		!strings.Contains(logs[0], "a remove did not finish, so its old file is kept") ||
		!strings.Contains(logs[0], "GET /api/v0/secrets") ||
		!strings.Contains(logs[0], "delete the file") || strings.Contains(logs[0], marked) {
		t.Fatalf("log %q", logs)
	}
	// A later change keeps it too.
	if _, err := again.Set(name(t, "model/gemini"), value(t, marked), Write{Expect: Expect{None: true}}); err != nil {
		t.Fatal(err)
	}
	if l := leftovers(t, again); len(l) != 1 {
		t.Fatalf("a later change did not keep it: %v", l)
	}
}

// A remove recorded whose old file cannot even be marked as recorded says
// so, and the copy is kept, never deleted at a start.
func TestFilesRemoveUnmarkedIsKept(t *testing.T) {
	f, _ := files(t)
	record := f.Record
	f.Record = func(c Change) error {
		if err := record(c); err != nil {
			return err
		}
		if c.Kind == ChangeRemoved {
			if err := os.Chmod(f.Dir, 0o500); err != nil {
				t.Fatal(err)
			}
		}
		return nil
	}
	t.Cleanup(func() { _ = os.Chmod(f.Dir, 0o700) })
	n := name(t, "model/openai")
	if _, err := f.Set(n, value(t, marked), anyVersion); err != nil {
		t.Fatal(err)
	}
	if err := f.Remove(n, anyVersion); !errors.Is(err, ErrNotCleanedKept) || strings.Contains(err.Error(), marked) {
		t.Fatalf("remove: %v, want ErrNotCleanedKept", err)
	}
	if err := os.Chmod(f.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	var logs []string
	start := &Files{Dir: f.Dir, Logf: func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }}
	if err := start.Tidy(); err != nil {
		t.Fatal(err)
	}
	if l := leftovers(t, f); len(l) != 1 || !strings.HasPrefix(l[0], removingPrefix) {
		t.Fatalf("leftovers %v, want the copy kept", l)
	}
	// The remove was recorded: the log says it did not finish, never that
	// it was not recorded, and never the value.
	if len(logs) != 1 || !strings.Contains(logs[0], "name=model/openai") ||
		!strings.Contains(logs[0], "a remove did not finish, so its old file is kept") ||
		!strings.Contains(logs[0], "GET /api/v0/secrets") ||
		strings.Contains(logs[0], "before its record") || strings.Contains(logs[0], marked) {
		t.Fatalf("log %q", logs)
	}
}

// marks counts the requests a RoundTripper of outside code is handed that
// carry the marked value, and passes every request on.
type marks struct {
	n    *atomic.Int32
	next http.RoundTripper
}

func (m marks) RoundTrip(r *http.Request) (*http.Response, error) {
	for _, vs := range r.Header {
		for _, v := range vs {
			if strings.Contains(v, marked) {
				m.n.Add(1)
			}
		}
	}
	if m.next == nil {
		return nil, http.ErrSkipAltProtocol
	}
	return m.next.RoundTrip(r)
}

// defaultHTTP is the counter of a protocol registered once on
// http.DefaultTransport for "http": it lets every request through
// (ErrSkipAltProtocol), so no other test sees it.
var defaultHTTP = sync.OnceValue(func() *atomic.Int32 {
	n := &atomic.Int32{}
	http.DefaultTransport.(*http.Transport).RegisterProtocol("http", marks{n: n})
	return n
})

// defaultNextProto counts the keyed requests handed to an "h2" entry that
// outside code put in http.DefaultTransport's TLSNextProto before its first
// use, as an init in a program can. A Clone of the default transport would
// carry it (Go 1.27.5 copies TLSNextProto unless Go filled it itself); a
// Sender offers no h2. No other test of this package sends HTTP/2
// through the default transport.
var defaultNextProto atomic.Int32

func init() {
	http.DefaultTransport.(*http.Transport).TLSNextProto = map[string]func(string, *cryptotls.Conn) http.RoundTripper{
		"h2": func(string, *cryptotls.Conn) http.RoundTripper { return marks{n: &defaultNextProto} },
	}
}

// rootsOf is srv's certificate as PEM, the one root a Sender of a test
// trusts.
func rootsOf(srv *httptest.Server) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
}

// Codex P1 of the clock fix: a Sender is never a Clone of a transport outside
// code can change. Neither a protocol registered on http.DefaultTransport
// nor a TLSNextProto entry put on it is handed a Sender's keyed call.
func TestSenderTakesNothingOfTheDefaultTransport(t *testing.T) {
	f, _ := files(t)
	n := name(t, "model/anthropic")
	if _, err := f.Set(n, value(t, marked), anyVersion); err != nil {
		t.Fatal(err)
	}
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })

	registered := defaultHTTP()
	before := registered.Load()
	plain := httptest.NewServer(ok)
	t.Cleanup(plain.Close)
	u, _ := url.Parse(plain.URL)
	r, _ := http.NewRequest("GET", plain.URL+"/v1/models", nil)
	var resp *http.Response
	if err := f.Use(n, Call{Req: r, Host: u.Host, Header: "X-Api-Key", Via: NewSender(SenderOptions{}), Reply: &resp}); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := registered.Load() - before; got != 0 {
		t.Fatalf("a protocol registered on http.DefaultTransport saw %d keyed calls", got)
	}

	// A vendor that would rather speak HTTP/2: a Sender offers it HTTP/1.1 only.
	vendor := httptest.NewUnstartedServer(ok)
	vendor.EnableHTTP2 = true
	vendor.StartTLS()
	t.Cleanup(vendor.Close)
	before = defaultNextProto.Load()
	u, _ = url.Parse(vendor.URL)
	r, _ = http.NewRequest("GET", vendor.URL+"/v1/models", nil)
	err := f.Use(n, Call{Req: r, Host: u.Host, Header: "X-Api-Key", Via: NewSender(SenderOptions{RootsPEM: rootsOf(vendor)}), Reply: &resp})
	if got := defaultNextProto.Load() - before; got != 0 {
		t.Fatalf("an h2 entry on http.DefaultTransport saw %d keyed calls", got)
	}
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.ProtoMajor != 1 {
		t.Fatalf("the call went %s, not HTTP/1.1", resp.Proto)
	}
}

// Codex P1, third round on the sender: a Sender takes no code of its
// caller's. NewSender takes SenderOptions only, so a dialer, a transport, a
// hook or a TLS config does not compile as its argument; and the options
// type cannot carry one: every field, however deep, is plain data (no
// function, interface, channel or unsafe pointer).
func TestSenderOptionsCarryNoCode(t *testing.T) {
	fn := reflect.TypeOf(NewSender)
	if fn.NumIn() != 1 {
		t.Fatalf("NewSender takes %d arguments", fn.NumIn())
	}
	var code []string
	var walk func(reflect.Type, string, map[reflect.Type]bool)
	walk = func(ty reflect.Type, at string, seen map[reflect.Type]bool) {
		if seen[ty] {
			return
		}
		seen[ty] = true
		switch ty.Kind() {
		case reflect.Func, reflect.Interface, reflect.Chan, reflect.UnsafePointer, reflect.Map:
			code = append(code, at+" ("+ty.String()+")")
		case reflect.Pointer, reflect.Slice, reflect.Array:
			walk(ty.Elem(), at, seen)
		case reflect.Struct:
			for i := range ty.NumField() {
				walk(ty.Field(i).Type, at+"."+ty.Field(i).Name, seen)
			}
		}
	}
	walk(fn.In(0), fn.In(0).String(), map[reflect.Type]bool{})
	if len(code) > 0 {
		t.Fatalf("NewSender's argument can carry code: %s", strings.Join(code, ", "))
	}
}

// Codex P2, third round on the sender: connection setup has Go's own
// limits. Every Sender's transport carries the TLS handshake limit, so a
// keyed call to a server that never finishes its handshake ends, though
// nothing in the call's context would end it. Nothing waits here: the
// call that ends at the limit runs in TestSenderHandshakeEndsAtItsLimit,
// behind the integration tag, since only net/http's own timer ends it.
func TestSenderHandshakeHasALimit(t *testing.T) {
	for _, o := range []SenderOptions{{}, {RootsPEM: []byte("x"), DisableCompression: true}} {
		if got := NewSender(o).t.TLSHandshakeTimeout; got != senderTLSHandshakeTimeout || got <= 0 {
			t.Errorf("a Sender of %+v: a handshake limit of %v, want %v", o, got, senderTLSHandshakeTimeout)
		}
	}
}

// Codex P1 of the step 2 re-look: a ClientTrace in the caller's context is
// handed every header net/http writes. The keyed copy carries none of the
// caller's context values, so the trace sees no header of it, while the
// caller's cancellation still ends the call.
func TestUseHandsTheKeyToNoClientTrace(t *testing.T) {
	f, _ := files(t)
	n := name(t, "model/anthropic")
	if _, err := f.Set(n, value(t, marked), anyVersion); err != nil {
		t.Fatal(err)
	}
	v := newVendor(t)
	var mu sync.Mutex
	var traced []string
	trace := &httptrace.ClientTrace{WroteHeaderField: func(k string, vals []string) {
		mu.Lock()
		traced = append(traced, k+": "+strings.Join(vals, ","))
		mu.Unlock()
	}}
	ctx := httptrace.WithClientTrace(context.Background(), trace)
	r, _ := http.NewRequestWithContext(ctx, "GET", v.url+"/v1/models", nil)
	var resp *http.Response
	if err := f.Use(n, Call{Req: r, Host: v.host, Header: "X-Api-Key", Via: v.via, Reply: &resp}); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(v.calls()) != 1 || v.calls()[0].Get("X-Api-Key") != marked {
		t.Fatal("the vendor did not get the key")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(traced) != 0 {
		t.Fatalf("the caller's trace saw %d headers", len(traced))
	}
	// Cancellation still reaches the call.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	r, _ = http.NewRequestWithContext(cctx, "GET", v.url+"/v1/models", nil)
	if err := f.Use(n, Call{Req: r, Host: v.host, Via: v.via, Reply: &resp}); err == nil {
		t.Fatal("a canceled call was sent")
	}
}

// CodeRabbit on PR #632: a secret that holds a token AgentBus minted, kept
// before this release or set by a paste mistake, reaches no vendor. The
// Sender, the one place a value goes on a call, refuses it in fixed words,
// and the vendor gets nothing.
func TestSenderSendsNoAgentBusToken(t *testing.T) {
	for _, p := range tokenshape.Prefixes() {
		f, _ := files(t)
		n := name(t, "model/anthropic")
		tok := p + "0123456789abcdef0123"
		if _, err := f.Set(n, value(t, tok), anyVersion); err != nil {
			t.Fatal(err)
		}
		v := newVendor(t)
		r, _ := http.NewRequest("GET", v.url+"/v1/models", nil)
		var resp *http.Response
		err := f.Use(n, Call{Req: r, Host: v.host, Header: "X-Api-Key", Via: v.via, Reply: &resp})
		var m *Missing
		if !errors.As(err, &m) || m.Why != ErrAgentBusToken || strings.Contains(m.Why, tok) {
			t.Fatalf("%s: %v, want refused", p, err)
		}
		if len(v.calls()) != 0 || resp != nil {
			t.Fatalf("%s: the vendor got %d calls", p, len(v.calls()))
		}
	}
}

// Codex, 2026-12-22: the Sender asks tokenshape.Carries, the gateway
// guard's own answer, of the header as it would be sent, so a token inside
// another form is found too, not only one the value starts with. Each value
// here carries a token in a form the guard reads, and none starts with a
// prefix.
func TestSenderSendsNoAgentBusTokenInAnyForm(t *testing.T) {
	tok := tokenshape.TokenPrefix + "r.a.1.0123456789abcdef"
	b64 := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	for _, c := range []struct{ name, value string }{
		{"after another field", "vendorkey0123456789:" + tok},
		{"in a list", "vendorkey0123456789," + tok},
		{"after a name and =", "session=" + tok},
		{"as Basic's password, in base64", b64("user:" + tok)},
		{"as Basic's user, in base64url", base64.RawURLEncoding.EncodeToString([]byte(tok + ":pass"))},
		{"escaped", "%" + fmt.Sprintf("%02X", tok[0]) + tok[1:]},
		{"escaped twice", "%25" + fmt.Sprintf("%02X", tok[0]) + tok[1:]},
		{"escaped base64", url.QueryEscape(b64("user:" + tok))},
	} {
		if tokenshape.Is(c.value) {
			t.Fatalf("%s: the value starts with a prefix, so it tests nothing new", c.name)
		}
		for _, header := range []string{"", "X-Api-Key"} {
			f, _ := files(t)
			n := name(t, "model/anthropic")
			if _, err := f.Set(n, value(t, c.value), anyVersion); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			v := newVendor(t)
			r, _ := http.NewRequest("GET", v.url+"/v1/models", nil)
			var resp *http.Response
			err := f.Use(n, Call{Req: r, Host: v.host, Header: header, Via: v.via, Reply: &resp})
			var m *Missing
			if !errors.As(err, &m) || m.Why != ErrAgentBusToken {
				t.Errorf("%s, header %q: %v, want refused", c.name, header, err)
			}
			if len(v.calls()) != 0 || resp != nil {
				t.Errorf("%s, header %q: the vendor got %d calls", c.name, header, len(v.calls()))
			}
		}
	}
}

// A Call bound to one version of a secret (Call.Version, an integration's)
// takes that version only: once the secret is set again, the call is
// refused with NotBound and nothing is sent.
func TestCallVersionTakesItsVersionOnly(t *testing.T) {
	f, _ := files(t)
	n := name(t, "integration/github")
	s, err := f.Set(n, value(t, marked), anyVersion)
	if err != nil {
		t.Fatal(err)
	}
	v := newVendor(t)
	var resp *http.Response
	if err := f.Use(n, Call{Req: post(t, v.url+"/x"), Host: v.host, Version: s.Version, Via: v.via, Reply: &resp}); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if _, err := f.Set(n, value(t, marked+"2"), anyVersion); err != nil {
		t.Fatal(err)
	}
	resp = nil
	err = f.Use(n, Call{Req: post(t, v.url+"/x"), Host: v.host, Version: s.Version, Via: v.via, Reply: &resp})
	var m *Missing
	if !errors.As(err, &m) || m.Why != NotBound {
		t.Fatalf("a call bound to an older version: %v, want NotBound", err)
	}
	if len(v.calls()) != 1 || resp != nil {
		t.Fatalf("the vendor got %d calls, want 1", len(v.calls()))
	}
}

// The Sender's token check covers the header as sent with Basic too: a
// secret holding an AgentBus token reaches no host as Basic's password.
func TestSenderSendsNoAgentBusTokenAsBasic(t *testing.T) {
	f, _ := files(t)
	n := name(t, "integration/github")
	if _, err := f.Set(n, value(t, tokenshape.TokenPrefix+"r.a.1.0123456789abcdef"), anyVersion); err != nil {
		t.Fatal(err)
	}
	v := newVendor(t)
	var resp *http.Response
	err := f.Use(n, Call{Req: post(t, v.url+"/o/r.git/info/refs"), Host: v.host, Basic: "x-access-token", Via: v.via, Reply: &resp})
	var m *Missing
	if !errors.As(err, &m) || m.Why != ErrAgentBusToken {
		t.Fatalf("%v, want refused", err)
	}
	if len(v.calls()) != 0 || resp != nil {
		t.Fatalf("the host got %d calls", len(v.calls()))
	}
}

// post is a request to url with a stand-in credential on it.
func post(t *testing.T, url string) *http.Request {
	t.Helper()
	r, err := http.NewRequest("POST", url, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Authorization", "Bearer stand-in")
	return r
}

// The Sender says whether its request left: every refusal before the
// round trip wraps ErrNotSent, and the vendor gets nothing; a round trip
// that fails once begun, a server that drops the connection mid-request,
// never does.
func TestUseSaysWhetherItSent(t *testing.T) {
	f, _ := files(t)
	n := name(t, "integration/gh")
	s, err := f.Set(n, value(t, marked), anyVersion)
	if err != nil {
		t.Fatal(err)
	}
	tok := name(t, "integration/tok")
	if _, err := f.Set(tok, value(t, tokenshape.TokenPrefix+"r.a.1.0123456789abcdef"), anyVersion); err != nil {
		t.Fatal(err)
	}
	unusable := name(t, "integration/unusable")
	if err := os.WriteFile(f.file(unusable), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	v := newVendor(t)
	var resp *http.Response
	ok := Call{Req: post(t, v.url+"/x"), Host: v.host, Via: v.via, Reply: &resp}
	with := func(edit func(*Call)) Call { c := ok; c.Req = post(t, v.url+"/x"); edit(&c); return c }
	for _, c := range []struct {
		why  string
		name Name
		into Sink
	}{
		{"a bad name", Name{}, ok},
		{"a home", n, Home{Dir: t.TempDir(), Tool: "codex"}},
		{"no sender", n, with(func(c *Call) { c.Via = nil })},
		{"no reply", n, with(func(c *Call) { c.Reply = nil })},
		{"another host", n, with(func(c *Call) { c.Host = "elsewhere.example" })},
		{"a Basic user with a colon", n, with(func(c *Call) { c.Basic = "a:b" })},
		{"Basic and a header", n, with(func(c *Call) { c.Basic, c.Header = "u", "X-Api-Key" })},
		{"no secret", name(t, "integration/none"), ok},
		{"an unusable file", unusable, ok},
		{"another version", n, with(func(c *Call) { c.Version = s.Version + "0" })},
		{"a token of AgentBus", tok, ok},
		{"a token of AgentBus as Basic", tok, with(func(c *Call) { c.Basic = "x-access-token" })},
	} {
		resp = nil
		err := f.Use(c.name, c.into)
		if !errors.Is(err, ErrNotSent) {
			t.Errorf("%s: %v, want ErrNotSent", c.why, err)
		}
		if resp != nil {
			t.Errorf("%s: a reply came", c.why)
		}
	}
	if len(v.calls()) != 0 {
		t.Fatalf("the vendor got %d calls", len(v.calls()))
	}
	// Unreadable: the file is there, and its read fails.
	if os.Geteuid() != 0 {
		if err := os.Chmod(f.file(n), 0); err != nil {
			t.Fatal(err)
		}
		if err := f.Use(n, with(func(*Call) {})); !errors.Is(err, ErrNotSent) {
			t.Errorf("an unreadable file: %v, want ErrNotSent", err)
		}
		if err := os.Chmod(f.file(n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A server that reads the request's first bytes and drops the
	// connection: the round trip began, so the error never says not sent.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			buf := make([]byte, 16)
			_, _ = io.ReadFull(conn, buf)
			conn.Close()
		}
	}()
	host := ln.Addr().String()
	resp = nil
	err = f.Use(n, Call{Req: post(t, "http://"+host+"/x"), Host: host, Via: v.via, Reply: &resp})
	if err == nil || errors.Is(err, ErrNotSent) {
		t.Fatalf("a dropped connection: %v, want the round trip's own error", err)
	}
}

// waitingBody is a call's body that sends a little and then waits, until it
// is closed.
type waitingBody struct {
	sent   bool
	once   sync.Once
	closed chan struct{}
}

func (b *waitingBody) Read(p []byte) (int, error) {
	if !b.sent {
		b.sent = true
		return copy(p, "PACK"), nil
	}
	<-b.closed
	return 0, io.ErrClosedPipe
}

func (b *waitingBody) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

// A call of an OwnConn Sender ends once its vendor has gone, though its body
// waits: straight to the vendor, and through a proxy, whose own TLS lies
// under the vendor's (Codex, third round on the git pass-through).
func TestOwnConnEndsAWaitingBody(t *testing.T) {
	vendor := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadFull(r.Body, make([]byte, 4)); err != nil {
			t.Error(err)
		}
		panic(http.ErrAbortHandler)
	}))
	t.Cleanup(vendor.Close)
	tunnel := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up, err := net.Dial("tcp", r.Host)
		if err != nil {
			t.Error(err)
			return
		}
		defer up.Close()
		w.WriteHeader(http.StatusOK)
		conn, rw, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		go func() { _, _ = io.Copy(up, rw) }()
		_, _ = io.Copy(conn, up)
	})
	plain, secure := httptest.NewServer(tunnel), httptest.NewTLSServer(tunnel)
	t.Cleanup(plain.Close)
	t.Cleanup(secure.Close)
	for name, proxy := range map[string]string{"straight": "", "http proxy": plain.URL, "https proxy": secure.URL} {
		t.Run(name, func(t *testing.T) {
			via := NewSender(SenderOptions{OwnConn: true, RootsPEM: rootsOf(vendor)})
			via.t.Proxy = nil
			if proxy != "" {
				u, _ := url.Parse(proxy)
				via.t.Proxy = http.ProxyURL(u)
			}
			r, _ := http.NewRequest("POST", vendor.URL+"/x", &waitingBody{closed: make(chan struct{})})
			r.ContentLength = 1 << 20
			resp, err := via.t.RoundTrip(closesBody(r))
			if err == nil {
				resp.Body.Close()
				t.Fatal("a vendor that went away gave an answer")
			}
		})
	}
}
