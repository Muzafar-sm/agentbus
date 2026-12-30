package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/api"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/redact"
)

// ofPerson are the keys of ks that are no agent's.
func ofPerson(ks []queue.Key) (out []queue.Key) {
	for _, k := range ks {
		if k.Agent == "" {
			out = append(out, k)
		}
	}
	return out
}

func keysService(t *testing.T, home string) *service {
	t.Helper()
	ownEnv(t).Setenv("ANTHROPIC_BASE_URL", "")
	ownEnv(t).Setenv("OPENAI_BASE_URL", "")
	loginFake(t)
	svc, err := startT(t, config{listen: "127.0.0.1:0", home: home, upstream: mustURL("http://127.0.0.1:1"),
		chatgpt: mustURL("http://127.0.0.1:1"), logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.stop)
	return svc
}

func keyCall(t *testing.T, svc *service, key, method, path, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, "http://"+svc.addr+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp.StatusCode, string(b)
}

// An upgrade: the token an older control made becomes key one, kept as a
// hash, and still works; nothing breaks. The next start makes no other.
func TestUpgradeTurnsTheOldTokenIntoKeyOne(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	const old = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	if err := os.WriteFile(filepath.Join(home, tokenFile), []byte(old+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := keysService(t, home)
	if code, raw := keyCall(t, svc, old, "GET", "/api/v0/sessions", ""); code != http.StatusOK {
		t.Fatalf("the old token after the upgrade: %d %s", code, raw)
	}
	code, raw := keyCall(t, svc, old, "GET", "/api/v0/keys", "")
	var l struct{ Keys []queue.Key }
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &l) != nil || len(ofPerson(l.Keys)) != 1 || l.Keys[0].Name != firstKeyName {
		t.Fatalf("keys after the upgrade: %d %s", code, raw)
	}
	svc.stop()
	svc2 := keysService(t, home)
	if code, raw := keyCall(t, svc2, old, "GET", "/api/v0/keys", ""); code != http.StatusOK || json.Unmarshal([]byte(raw), &l) != nil || len(ofPerson(l.Keys)) != 1 {
		t.Fatalf("keys after a restart: %d %s", code, raw)
	}
}

// The upgrade's turn keys derive from no key: not from the old token, which
// is now a key the person may revoke. A revoked key must leave nothing it
// could sign (found in review, 2026-12-09).
func TestUpgradeTurnKeysDeriveFromNoKey(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	const old = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	if err := os.WriteFile(filepath.Join(home, tokenFile), []byte(old+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	keysService(t, home).stop()
	got, err := loadTurnKeys(home)
	if err != nil {
		t.Fatal(err)
	}
	if got == jobs.TurnKeysOf(old) {
		t.Fatal("the turn keys derive from the old token, now a revocable key")
	}
	if got == (jobs.TurnKeys{}) {
		t.Fatal("no turn keys were made")
	}
}

// A key made before 0.6.15 has no prefix to know it by. Once its value is
// gone from the data folder, a start pins its hash, so the value is hidden
// wherever it appears: revoked or not, never seen by this process before.
func TestOldKeyHiddenByItsHash(t *testing.T) {
	t.Parallel()
	q, err := queue.Open(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	// Made up for this run, so never pinned in this process: redact.Known
	// is the process's, and a fixed value stayed pinned from the run
	// before under -count=2.
	raw := make([]byte, 32)
	rand.Read(raw)
	old := hex.EncodeToString(raw)
	k, err := q.CreateKey(queue.DefaultTeam, firstKeyName, policy.Root(), nil, api.HashOf(old), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.RevokeKey(queue.DefaultTeam, k.ID); err != nil {
		t.Fatal(err)
	}
	text := "export AGENTBUS_TOKEN=" + old + " # mine"
	if got := redact.Known.Hide(text); got != text {
		t.Fatalf("hidden before any start pinned it: %q", got)
	}
	if err := pinKeyHashes(q); err != nil {
		t.Fatal(err)
	}
	if got := redact.Known.Hide(text); strings.Contains(got, old) {
		t.Fatalf("the old key's value after a start: %q", got)
	}
}

// The first key is printed on a terminal only. A pipe, a file, /dev/null
// and a buffer are no terminal: there up names the file that holds the key
// and never prints it, since the output may be a log (found in review,
// 2026-12-09).
func TestFirstKeyPrintedOnATerminalOnly(t *testing.T) {
	t.Parallel()
	const key = "abp_00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"
	const file = "/data/token"
	if got := firstKeyOutput(key, file, true); strings.Count(got, key) != 1 {
		t.Errorf("on a terminal: %q, want the key once", got)
	}
	if got := firstKeyOutput(key, file, false); strings.Contains(got, key) || strings.Contains(got, key[4:20]) || !strings.Contains(got, file) {
		t.Errorf("not a terminal: %q, want the file and no key", got)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	plain, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	for name, out := range map[string]io.Writer{"a pipe": w, "/dev/null": null, "a file": plain, "a buffer": &strings.Builder{}} {
		if terminal(out) {
			t.Errorf("%s is taken for a terminal", name)
		}
	}
}

// signInWith trades a sign-in code at svc, as the cockpit does, and answers
// the cockpit's new key.
func signInWith(t *testing.T, svc *service, code string) string {
	t.Helper()
	base := "http://" + svc.addr
	req, _ := http.NewRequest("POST", base+api.SignInPath, strings.NewReader(`{"code":"`+code+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", base)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var in api.SignedIn
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&in) != nil || in.Token == "" {
		t.Fatalf("the sign-in: %d", resp.StatusCode)
	}
	return in.Token
}

// A fresh install: the first start shows the first key once (the lines up
// prints), the key works, and the sign-in link signs the cockpit in with a
// sign-in of it. The next start shows no key. The value is written to the
// token file (0600) for the person to save, and only its hash is kept: once
// the person removes the file, the key still works.
func TestFirstKeyWorksAfterItsFileIsRemoved(t *testing.T) {
	t.Parallel()
	ownEnv(t).Setenv(newFolderEnv, "1")
	home := t.TempDir()
	svc := keysService(t, home)
	key := readToken(t, home)
	if !strings.HasPrefix(key, "abp_") {
		t.Fatalf("the first key's shape: %d bytes", len(key))
	}
	if svc.newKey != key || !strings.Contains(firstKeyLines(svc.newKey, filepath.Join(home, tokenFile)), key) {
		t.Fatal("the first start does not show the first key")
	}
	if code, raw := keyCall(t, svc, key, "GET", "/api/v0/sessions", ""); code != http.StatusOK {
		t.Fatalf("the first key: %d %s", code, raw)
	}
	cockpit := signInWith(t, svc, svc.api.NewSignInCode())
	if code, raw := keyCall(t, svc, cockpit, "GET", "/api/v0/keys/me", ""); code != http.StatusOK || !strings.Contains(raw, `"name":"first key"`) || !strings.Contains(raw, `"label":"cockpit, `) {
		t.Fatalf("the cockpit's sign-in of the first key: %d %s", code, raw)
	}
	wantMode(t, filepath.Join(home, tokenFile), 0o600)
	svc.stop()
	if err := os.Remove(filepath.Join(home, tokenFile)); err != nil {
		t.Fatal(err)
	}
	svc2 := keysService(t, home)
	if svc2.newKey != "" {
		t.Error("a second start shows a key again")
	}
	if code, raw := keyCall(t, svc2, key, "GET", "/api/v0/sessions", ""); code != http.StatusOK {
		t.Fatalf("the first key with its file removed: %d %s", code, raw)
	}
	if _, err := os.Stat(filepath.Join(home, tokenFile)); err == nil {
		t.Error("a start wrote the token file again")
	}
}

// With every key revoked and the token file gone, agentbus open on the
// machine still makes a sign-in link, with no key, and the link signs the
// cockpit in: the way back in. A start after that makes no new first key.
func TestOpenSignsInWithEveryKeyRevoked(t *testing.T) {
	t.Parallel()
	home := shortHome(t)
	svc := keysService(t, home)
	if say := svc.listenOpen(home, kernelPeerUID, true); say != "" {
		t.Fatal(say)
	}
	key := readToken(t, home)
	code, raw := keyCall(t, svc, key, "GET", "/api/v0/keys", "")
	var l struct{ Keys []queue.Key }
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &l) != nil || len(ofPerson(l.Keys)) != 1 {
		t.Fatalf("keys: %d %s", code, raw)
	}
	if code, raw := keyCall(t, svc, key, "DELETE", "/api/v0/keys/"+l.Keys[0].ID, ""); code != http.StatusNoContent {
		t.Fatalf("revoke the only key: %d %s", code, raw)
	}
	if code, _ := keyCall(t, svc, key, "GET", "/api/v0/sessions", ""); code != http.StatusUnauthorized {
		t.Fatalf("the revoked key: %d", code)
	}
	if err := os.Remove(filepath.Join(home, tokenFile)); err != nil {
		t.Fatal(err)
	}
	signIn := func(svc *service) {
		t.Helper()
		rc, out, errb := runOpenTest(home, nil)
		m := regexp.MustCompile(`(?:/\?t=|"code":")([0-9a-f]+)`).FindStringSubmatch(out)
		if rc != 0 || m == nil {
			t.Fatalf("agentbus open with every key revoked: %d %q %q", rc, out, errb)
		}
		cockpit := signInWith(t, svc, m[1])
		if code, raw := keyCall(t, svc, cockpit, "GET", "/api/v0/sessions", ""); code != http.StatusOK {
			t.Fatalf("the cockpit's key: %d %s", code, raw)
		}
	}
	signIn(svc)
	// The token file holding a revoked key changes nothing either.
	if err := os.WriteFile(filepath.Join(home, tokenFile), []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	signIn(svc)
	svc.stop()
	if _, err := os.Lstat(filepath.Join(home, openSocketFile)); err == nil {
		t.Error("a clean stop left the socket")
	}
	svc2 := keysService(t, home)
	if say := svc2.listenOpen(home, kernelPeerUID, true); say != "" {
		t.Fatal(say)
	}
	if svc2.newKey != "" {
		t.Error("a start with every key revoked made a new first key")
	}
	if code, _ := keyCall(t, svc2, key, "GET", "/api/v0/sessions", ""); code != http.StatusUnauthorized {
		t.Errorf("the revoked key after a restart: %d", code)
	}
	signIn(svc2)
}

// Every call made with a key has its service.log line, which names the key
// and never holds its value. No file of the data folder holds a made key's
// value, and none but the token file the first key's.
func TestKeyCallsAreLoggedByName(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := keysService(t, home)
	first := readToken(t, home)
	code, raw := keyCall(t, svc, first, "POST", "/api/v0/keys", `{"name":"v1 advisor"}`)
	var made struct{ Key string }
	if code != http.StatusCreated || json.Unmarshal([]byte(raw), &made) != nil || made.Key == "" {
		t.Fatalf("make: %d", code)
	}
	if code, _ := keyCall(t, svc, made.Key, "GET", "/api/v0/sessions", ""); code != http.StatusOK {
		t.Fatalf("use: %d", code)
	}
	waitLog(t, home, `path=/api/v0/sessions status=200`, `by=person key_name="v1 advisor"`, `key_name="first key"`)
	svc.stop()
	for name, v := range map[string]string{"the first key": first, "the made key": made.Key} {
		hex := strings.TrimPrefix(v, "abp_")
		filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || (name == "the first key" && p == filepath.Join(home, tokenFile)) {
				return nil
			}
			b, _ := os.ReadFile(p)
			if strings.Contains(string(b), hex) {
				t.Errorf("%s holds %s", p, name)
			}
			return nil
		})
	}
}
