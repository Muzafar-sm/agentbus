package api

import (
	"bufio"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/testwait"
)

// keyStream is the lines key is sent on a stream it opens now, until the stream
// ends.
func keyStream(t *testing.T, e *env, key, query string) <-chan string {
	t.Helper()
	req := e.req(t, "GET", "/api/v0/events"+query, nil)
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("the stream: %v %v", resp, err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	lines := make(chan string, 4096)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			lines <- sc.Text()
		}
	}()
	return lines
}

// upTo reads lines until one holds want, or the stream ends: ok is false then.
func upTo(t *testing.T, lines <-chan string, want string) (read string, ok bool) {
	t.Helper()
	var b strings.Builder
	for {
		line, more := testwait.Recv2(t, "the stream's next line", lines)
		if !more {
			return b.String(), false
		}
		b.WriteString(line + "\n")
		if strings.Contains(line, want) {
			return b.String(), true
		}
	}
}

func mark(t *testing.T, e *env, session, text string) {
	t.Helper()
	if code, raw := with(t, e, token, "POST", "/api/v0/events", `{"kind":"x.test.mark","session":"`+session+`","text":"`+text+`"}`); code != http.StatusCreated {
		t.Fatalf("an event: %d %s", code, raw)
	}
}

// A key that ends, by itself or with one above it, ends its open stream: at the
// next event, which it is not sent, and at a ping when none comes.
func TestARevokeEndsTheOpenStream(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		ping  time.Duration
		event bool
	}{"at the next event": {time.Hour, true}, "at a ping": {20 * time.Millisecond, false}} {
		for _, which := range []string{"its own", "the one above"} {
			t.Run(name+", "+which, func(t *testing.T) {
				t.Parallel()
				x := newSessionRuleEnv(t)
				x.api.cfg.Ping = c.ping
				above := keyWith(t, x.env, token, "above", "")
				k := keyWith(t, x.env, above.Key, "reads", "")
				lines := keyStream(t, x.env, k.Key, "")
				mark(t, x.env, x.s1, "mark one")
				if _, ok := upTo(t, lines, "mark one"); !ok {
					t.Fatal("the stream ended with its key alive")
				}
				gone := k.ID
				if which != "its own" {
					gone = above.ID
				}
				if _, err := x.q.RevokeKey(queue.DefaultTeam, gone); err != nil { // no event of it yet
					t.Fatal(err)
				}
				if c.event {
					mark(t, x.env, x.s1, "mark two")
				}
				if got, ok := upTo(t, lines, "mark two"); ok || strings.Contains(got, "data:") {
					t.Errorf("a revoked key's stream went on:\n%s", got)
				}
			})
		}
	}
}

// A changed key's lines hold on its open stream from the next event, those of a
// session it was sent before too; one that may open no stream any more is closed.
func TestAChangedPolicyHoldsOnTheOpenStream(t *testing.T) {
	t.Parallel()
	x := newSessionRuleEnv(t)
	k := keyWith(t, x.env, token, "reads", "")
	lines := keyStream(t, x.env, k.Key, "")
	mark(t, x.env, x.s1, "before")
	if _, ok := upTo(t, lines, "before"); !ok {
		t.Fatal("s1's event did not come")
	}
	patch := func(version, policy string) {
		t.Helper()
		if code, raw := with(t, x.env, token, "PATCH", "/api/v0/keys/"+k.ID, `{"version":`+version+`,"policy":`+policy+`}`); code != http.StatusOK {
			t.Fatalf("change the key: %d %s", code, raw)
		}
	}
	patch("1", `{"forbid":[{"action":"read","on":"Session::`+x.s1+`"}]}`)
	mark(t, x.env, x.s1, "hidden")
	mark(t, x.env, x.s2, "shown")
	if got, ok := upTo(t, lines, "shown"); !ok || strings.Contains(got, "hidden") {
		t.Errorf("after the change (ended %v):\n%s", !ok, got)
	}
	patch("2", `{"allow":[]}`)
	mark(t, x.env, x.s2, "last")
	if got, ok := upTo(t, lines, "last"); ok || strings.Contains(got, "data:") {
		t.Errorf("a key that may do nothing is still sent:\n%s", got)
	}
}

// countedKeys counts the reads of a key by its value.
type countedKeys struct {
	KeyStore
	n atomic.Int64
}

func (c *countedKeys) KeyByHash(h string) (queue.Key, error) {
	c.n.Add(1)
	return c.KeyStore.KeyByHash(h)
}

// The key is read once for a page of events, not for each; and a turn's caller
// is not asked again at all.
func TestTheStreamReadsItsKeyOnceAPage(t *testing.T) {
	t.Parallel()
	x := newSessionRuleEnv(t)
	for range 40 {
		mark(t, x.env, x.s1, "many")
	}
	mark(t, x.env, x.s1, "the end")
	counted := &countedKeys{KeyStore: x.api.cfg.Keys}
	x.api.cfg.Keys, x.api.cfg.Ping = counted, time.Hour
	if _, ok := upTo(t, keyStream(t, x.env, token, "?after=0&store="+x.store.ID()), "the end"); !ok {
		t.Fatal("the stream ended")
	}
	if n := counted.n.Load(); n != 2 { // the door, and the one page
		t.Errorf("the key was read %d times for one page, want 2", n)
	}
	r, _ := http.NewRequest("GET", "http://x/api/v0/events", io.NopCloser(strings.NewReader("")))
	c := &caller{Grant: run.Grant{Turn: "t_1", Acts: "key_x"}}
	if now, ok := x.api.keyAgain(r, c); !ok || now != c {
		t.Error("a turn's stream asks for a key again")
	}
}
