package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/staysup/agentbus/tokenshape"
)

// shortHome is a data folder whose socket path fits every system's limit:
// t.TempDir's names, from the test's name, can be too long for one.
func shortHome(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	if err := os.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	if p := filepath.Join(d, openSocketFile); len(p) > maxSocketPath {
		t.Fatalf("no short folder here: %s is %d bytes", p, len(p))
	}
	return d
}

// sockCall sends method path on home's socket with the proof up wrote in
// home, as agentbus open does.
func sockCall(t *testing.T, home, method, path string) (int, string, error) {
	t.Helper()
	raw, _ := os.ReadFile(filepath.Join(home, openProofFile))
	return sockCallWith(t, home, method, path, `{"proof":"`+strings.TrimSpace(string(raw))+`"}`)
}

// sockCallWith sends method path on home's socket with body.
func sockCallWith(t *testing.T, home, method, path, body string) (int, string, error) {
	t.Helper()
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", filepath.Join(home, openSocketFile))
	}}}
	req, _ := http.NewRequest(method, "http://agentbus"+path, strings.NewReader(body))
	resp, err := c.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), nil
}

type sockLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *sockLog) logf(f string, a ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, f)
}

// The socket is made owner-only (0600, the service's own user), answers
// POST /code with a link, refuses every other request, and is removed by a
// clean stop. The peer check here is the kernel's own (LOCAL_PEERCRED on
// macOS, SO_PEERCRED on Linux): this test's own uid is let in.
func TestOpenSocketIsOwnerOnlyAndMakesCodesOnly(t *testing.T) {
	t.Parallel()
	home := shortHome(t)
	var log sockLog
	n := 0
	s, say := listenOpenSocket(home, kernelPeerUID, true, func() string { n++; return "http://127.0.0.1:1/?t=code" }, log.logf)
	if say != "" {
		t.Fatalf("no socket: %s", say)
	}
	info, err := os.Lstat(filepath.Join(home, openSocketFile))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Type() != os.ModeSocket || info.Mode().Perm() != 0o600 {
		t.Fatalf("the socket's mode: %v, want a socket, 0600", info.Mode())
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() {
		t.Fatalf("the socket's owner: %v", info.Sys())
	}
	for _, c := range []struct{ method, path string }{
		{"GET", "/code"}, {"PUT", "/code"}, {"POST", "/"}, {"POST", "/code/x"}, {"POST", "/code?x=1"},
		{"POST", "/api/v0/keys"}, {"GET", "/api/v0/sessions"}, {"POST", "/api/v0/signin/codes"},
	} {
		code, body, err := sockCall(t, home, c.method, c.path)
		if err != nil || code != http.StatusForbidden || !strings.Contains(body, openSocketOnly) {
			t.Errorf("%s %s: %d %q %v, want 403", c.method, c.path, code, body, err)
		}
	}
	if n != 0 {
		t.Fatalf("a refused request made %d codes", n)
	}
	code, body, err := sockCall(t, home, "POST", "/code")
	if err != nil || code != http.StatusOK || !strings.Contains(body, `"link":"http://127.0.0.1:1/?t=code"`) || n != 1 {
		t.Fatalf("POST /code: %d %q %v (%d codes)", code, body, err, n)
	}
	s.close()
	if _, err := os.Lstat(filepath.Join(home, openSocketFile)); err == nil {
		t.Error("a clean stop left the socket")
	}
}

// A stop removes only its own socket: when a later start on the same data
// folder has made its own, the earlier stop leaves it in place.
func TestOpenSocketStopKeepsALaterStartsSocket(t *testing.T) {
	t.Parallel()
	home := shortHome(t)
	var log sockLog
	self := func(net.Conn) (int, error) { return os.Getuid(), nil }
	first, say := listenOpenSocket(home, self, true, func() string { return "http://127.0.0.1:1/?t=a" }, log.logf)
	if say != "" {
		t.Fatal(say)
	}
	// The path taken over by a later start, as after a stop that left it.
	if err := os.Remove(filepath.Join(home, openSocketFile)); err != nil {
		t.Fatal(err)
	}
	second, say := listenOpenSocket(home, self, true, func() string { return "http://127.0.0.1:1/?t=b" }, log.logf)
	if say != "" {
		t.Fatal(say)
	}
	defer second.close()
	first.close()
	if code, body, err := sockCall(t, home, "POST", "/code"); err != nil || code != http.StatusOK || !strings.Contains(body, "t=b") {
		t.Fatalf("the later start's socket after the earlier stop: %d %q %v", code, body, err)
	}
}

// A stop removes the proof only while it still holds the value this start
// wrote, never by the file's identity. A later start's proof in a file of
// the same identity, as Linux gives one when it reuses the freed inode at
// once (ext4, tmpfs; found 2026-12-09), stays, and agentbus open still gets
// its code. The proof is rewritten in the same file here, so the identity
// is the same on every system.
func TestOpenSocketStopKeepsALaterStartsProof(t *testing.T) {
	t.Parallel()
	home := shortHome(t)
	var log sockLog
	self := func(net.Conn) (int, error) { return os.Getuid(), nil }
	first, say := listenOpenSocket(home, self, true, func() string { return "http://127.0.0.1:1/?t=a" }, log.logf)
	if say != "" {
		t.Fatal(say)
	}
	proofPath := filepath.Join(home, openProofFile)
	later := tokenshape.OpenProofPrefix + strings.Repeat("1", 64)
	f, err := os.OpenFile(proofPath, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(later + "\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	first.close()
	if got, err := readOpenProof(proofPath); err != nil || got != later {
		t.Fatalf("the later start's proof after the earlier stop: %q %v, want it kept", got, err)
	}
	// Its own proof a stop removes, as before.
	second, say := listenOpenSocket(home, self, true, func() string { return "http://127.0.0.1:1/?t=b" }, log.logf)
	if say != "" {
		t.Fatal(say)
	}
	if code, body, err := sockCall(t, home, "POST", "/code"); err != nil || code != http.StatusOK || !strings.Contains(body, "t=b") {
		t.Fatalf("the next start's socket: %d %q %v", code, body, err)
	}
	second.close()
	if _, err := os.Lstat(proofPath); err == nil {
		t.Error("a clean stop left its own proof")
	}
}

// A peer of another uid is closed unread and makes no code. The peer check
// is a stand-in returning another uid: a test cannot connect as another
// user.
func TestOpenSocketRefusesAnotherUser(t *testing.T) {
	t.Parallel()
	home := shortHome(t)
	var log sockLog
	n := 0
	other := func(net.Conn) (int, error) { return os.Getuid() + 1, nil }
	s, say := listenOpenSocket(home, other, true, func() string { n++; return "http://127.0.0.1:1/?t=code" }, log.logf)
	if say != "" {
		t.Fatalf("no socket: %s", say)
	}
	defer s.close()
	if code, _, err := sockCall(t, home, "POST", "/code"); err == nil {
		t.Fatalf("another user's POST /code: %d, want the connection closed", code)
	}
	if n != 0 {
		t.Fatal("another user made a code")
	}
}

// A caller of the person's own uid that cannot read the data folder -- a
// Copy turn, whose wall hides the folder but on macOS cannot shut
// one Unix path (srt 0.0.83: no network filter is (allow network*)) -- gets
// no code: POST /code needs the proof from the data folder (found
// 2026-12-09, a real wall on macOS). The proof is 0600, new at each start,
// and removed by a clean stop; an older start's proof is refused.
func TestOpenSocketNeedsTheProof(t *testing.T) {
	t.Parallel()
	home := shortHome(t)
	var log sockLog
	n := 0
	s, say := listenOpenSocket(home, kernelPeerUID, true, func() string { n++; return "http://127.0.0.1:1/?t=code" }, log.logf)
	if say != "" {
		t.Fatalf("no socket: %s", say)
	}
	proofPath := filepath.Join(home, openProofFile)
	info, err := os.Stat(proofPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the proof file: %v %v, want 0600", info, err)
	}
	raw, _ := os.ReadFile(proofPath)
	first := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(first, tokenshape.OpenProofPrefix) || len(first) != len(tokenshape.OpenProofPrefix)+64 {
		t.Fatalf("the proof's shape: %d bytes", len(first))
	}
	for name, body := range map[string]string{
		"no body":       "",
		"no proof":      `{}`,
		"empty proof":   `{"proof":""}`,
		"a wrong proof": `{"proof":"` + tokenshape.OpenProofPrefix + strings.Repeat("0", 64) + `"}`,
		"not JSON":      first,
	} {
		code, out, err := sockCallWith(t, home, "POST", "/code", body)
		if err != nil || code != http.StatusForbidden || !strings.Contains(out, openSocketNoProof) {
			t.Errorf("%s: %d %q %v, want 403", name, code, out, err)
		}
	}
	if n != 0 {
		t.Fatalf("a call without the proof made %d codes", n)
	}
	if got, err := askOpenSocket(home); err != nil || got.Link == "" || n != 1 {
		t.Fatalf("agentbus open's own call: %+v %v", got, err)
	}
	s.close()
	if _, err := os.Stat(proofPath); err == nil {
		t.Error("a clean stop left the proof")
	}
	s2, say := listenOpenSocket(home, kernelPeerUID, true, func() string { n++; return "http://127.0.0.1:1/?t=code" }, log.logf)
	if say != "" {
		t.Fatal(say)
	}
	defer s2.close()
	if code, _, _ := sockCallWith(t, home, "POST", "/code", `{"proof":"`+first+`"}`); code != http.StatusForbidden {
		t.Errorf("an older start's proof: %d, want 403", code)
	}
}

// No socket where the data folder's path is too long, or where there is no
// peer check: up says why, in fixed words, and runs on.
func TestOpenSocketSaysWhyThereIsNone(t *testing.T) {
	t.Parallel()
	var log sockLog
	long := filepath.Join(shortHome(t), strings.Repeat("d", maxSocketPath))
	if s, say := listenOpenSocket(long, kernelPeerUID, true, func() string { return "" }, log.logf); s != nil || say != openSocketTooLong {
		t.Errorf("a long path: %v %q", s, say)
	}
	if s, say := listenOpenSocket(shortHome(t), nil, true, func() string { return "" }, log.logf); s != nil || say != openSocketNoOSHere {
		t.Errorf("no peer check: %v %q", s, say)
	}
}
