package api

import (
	"bufio"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/testwait"
)

// signInWith trades a code made with key for a sign-in's token.
func signInWith(t *testing.T, e *env, key string) string {
	t.Helper()
	code, raw := with(t, e, key, "POST", "/api/v0/signin/codes", "")
	var made SignInCode
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &made) != nil {
		t.Fatalf("a code made with the key: %d %s", code, raw)
	}
	resp, body := trade(t, e.srv, made.Code, e.srv.URL, nil)
	var in SignedIn
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(body), &in) != nil || in.Token == "" {
		t.Fatalf("the trade: %d %s", resp.StatusCode, body)
	}
	return in.Token
}

// me is GET /api/v0/keys/me with token.
func me(t *testing.T, e *env, token string) KeyView {
	t.Helper()
	code, raw := with(t, e, token, "GET", "/api/v0/keys/me", "")
	var v KeyView
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &v) != nil {
		t.Fatalf("GET /api/v0/keys/me: %d %s", code, raw)
	}
	return v
}

// recorded are the events of e's record of kind.
func recorded(t *testing.T, e *env, kind event.Kind) []event.Event {
	t.Helper()
	recs, err := e.store.After(0, store.Filter{}, 10000)
	if err != nil {
		t.Fatal(err)
	}
	var out []event.Event
	for _, r := range recs {
		var ev event.Event
		if r.Kind == kind && json.Unmarshal(r.Data, &ev) == nil {
			out = append(out, ev)
		}
	}
	return out
}

// A cockpit sign-in is a login of its key, not a key: GET /api/v0/keys/me
// answers the key, with the sign-in beside it, GET /api/v0/keys lists no new
// key, and its key lists it. What is made through it is made by the key, and
// the record names the key, with by.signin. Signing out ends that browser
// alone: the key and what it made work on, and the record says who ended it.
func TestASignInIsALoginOfItsKey(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	held := makeKeyAs(t, e, token, "held")
	before, _ := listKeysAs(t, e, token)
	browser := signInWith(t, e, held.Key)
	v := me(t, e, browser)
	if v.ID != held.ID || v.SignIn == nil || v.SignIn.Key != held.ID || !strings.HasPrefix(v.SignIn.ID, "si_") {
		t.Fatalf("GET /api/v0/keys/me through the sign-in: %+v, want %s with the sign-in", v, held.ID)
	}
	if mine := me(t, e, held.Key); mine.SignIn != nil {
		t.Errorf("GET /api/v0/keys/me with the key itself names a sign-in: %+v", mine.SignIn)
	}
	signIn := v.SignIn.ID
	if after, raw := listKeysAs(t, e, token); len(after.Keys) != len(before.Keys) {
		t.Errorf("the keys after a sign-in: %s, want %d: a sign-in is no key", raw, len(before.Keys))
	}
	code, raw := with(t, e, held.Key, "GET", "/api/v0/keys/"+held.ID+"/signins", "")
	var list SignInList
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &list) != nil || len(list.SignIns) != 1 || list.SignIns[0].ID != signIn {
		t.Fatalf("the key's sign-ins: %d %s", code, raw)
	}
	made := makeKeyAs(t, e, browser, "from the browser")
	if made.MadeBy != held.ID {
		t.Errorf("a key made through the sign-in is made by %s, want %s", made.MadeBy, held.ID)
	}
	if code, raw := with(t, e, browser, "DELETE", "/api/v0/keys/"+held.ID+"/signins/"+signIn, ""); code != http.StatusNoContent {
		t.Fatalf("sign out: %d %s", code, raw)
	}
	if code, _ := with(t, e, browser, "GET", "/api/v0/sessions", ""); code != http.StatusUnauthorized {
		t.Errorf("the browser after it signed out: %d, want 401", code)
	}
	for _, k := range []string{held.Key, made.Key} {
		if code, _ := with(t, e, k, "GET", "/api/v0/sessions", ""); code != http.StatusOK {
			t.Errorf("a key after the sign-in ended: %d, want 200", code)
		}
	}
	created, ended := recorded(t, e, event.SignInCreated), recorded(t, e, event.SignInEnded)
	if len(created) != 1 || created[0].KeyID != held.ID || created[0].KeyName != "held" || created[0].SignIn == nil || created[0].SignIn.ID != signIn ||
		!strings.HasPrefix(created[0].SignIn.Label, "cockpit") || created[0].By == nil || created[0].By.KeyID != held.ID {
		t.Errorf("signin.created: %+v, want one, of held, by held", created)
	}
	if len(ended) != 1 || ended[0].SignIn == nil || ended[0].SignIn.ID != signIn || ended[0].SignIn.Reason != "ended" || ended[0].By == nil || ended[0].By.SignIn != signIn || ended[0].By.KeyID != held.ID {
		t.Errorf("signin.ended: %+v, want one, by the sign-in itself", ended)
	}
	var byBrowser *event.By
	for _, ev := range recorded(t, e, event.KeyCreated) {
		if ev.KeyID == made.ID {
			byBrowser = ev.By
		}
	}
	if byBrowser == nil || byBrowser.KeyID != held.ID || byBrowser.KeyName != "held" || byBrowser.SignIn != signIn {
		t.Errorf("key.created of the key made in the browser by: %+v, want held, through the sign-in", byBrowser)
	}
}

// An event stream a browser holds open closes when its sign-in ends, before the
// next event it would send, as one open with a key closes when the key ends.
func TestEndingASignInClosesItsStream(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	held := makeKeyAs(t, e, token, "held")
	browser := signInWith(t, e, held.Key)
	signIn := me(t, e, browser).SignIn.ID
	req := e.req(t, "GET", "/api/v0/events", nil)
	req.Header.Set("Authorization", "Bearer "+browser)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("open a stream: %v %v", resp, err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(nil, 1<<20)
	if _, _, err := e.store.Append(event.Event{ID: "evt_before", Kind: "x.before", Time: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	for !strings.Contains(sc.Text(), "x.before") {
		if !sc.Scan() {
			t.Fatalf("the stream closed before the sign-in ended: %v", sc.Err())
		}
	}
	if code, raw := with(t, e, token, "DELETE", "/api/v0/keys/"+held.ID+"/signins/"+signIn, ""); code != http.StatusNoContent {
		t.Fatalf("end the sign-in: %d %s", code, raw)
	}
	if _, _, err := e.store.Append(event.Event{ID: "evt_after", Kind: "x.after", Time: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	for sc.Scan() {
		if strings.Contains(sc.Text(), "x.after") {
			t.Fatalf("the ended sign-in's open stream went on: %s", sc.Text())
		}
	}
	if err := sc.Err(); err != nil {
		t.Errorf("the stream broke and was not closed: %v", err)
	}
	if code, _ := with(t, e, held.Key, "GET", "/api/v0/sessions", ""); code != http.StatusOK {
		t.Errorf("the key after its sign-in ended: %d, want 200", code)
	}
}

// Who may list or end a key's sign-ins is who may end the key: a key beside it
// may not, nor a key below it (an agent's turn asks as its agent's key, which
// queue's TestWhoMayEndASignIn holds). A revoke of the key ends its sign-ins, and GET /api/v0/keys/{id}/made says
// how many go with it first.
func TestWhoMayEndASignInOnTheAPI(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	held := makeKeyAs(t, e, token, "held")
	beside := makeKeyAs(t, e, token, "beside")
	below := makeKeyAs(t, e, held.Key, "below")
	browser := signInWith(t, e, held.Key)
	signInWith(t, e, below.Key)
	signIn := me(t, e, browser).SignIn.ID
	for who, k := range map[string]string{"a key beside": beside.Key, "a key below": below.Key} {
		if code, raw := with(t, e, k, "GET", "/api/v0/keys/"+held.ID+"/signins", ""); code != http.StatusForbidden {
			t.Errorf("%s lists the sign-ins: %d %s, want 403", who, code, raw)
		}
		if code, raw := with(t, e, k, "DELETE", "/api/v0/keys/"+held.ID+"/signins/"+signIn, ""); code != http.StatusForbidden {
			t.Errorf("%s ends the sign-in: %d %s, want 403", who, code, raw)
		}
	}
	if code, _ := with(t, e, browser, "GET", "/api/v0/sessions", ""); code != http.StatusOK {
		t.Fatalf("the sign-in after the refusals: %d, want 200", code)
	}
	code, raw := with(t, e, token, "GET", "/api/v0/keys/"+held.ID+"/made", "")
	var m KeyMade
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &m) != nil || m.Ends.SignIns != 2 {
		t.Fatalf("what a revoke of held ends: %d %s, want its sign-in and below's", code, raw)
	}
	if code, raw := with(t, e, token, "DELETE", "/api/v0/keys/"+held.ID, ""); code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", code, raw)
	}
	if code, _ := with(t, e, browser, "GET", "/api/v0/sessions", ""); code != http.StatusUnauthorized {
		t.Errorf("a sign-in of the revoked key: %d, want 401", code)
	}
}

// A line may name a key by its id or by its name, and ending a sign-in of it asks both,
// as revoking it does.
func TestEndingASignInAsksItsKeysName(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	for _, c := range []struct {
		name, policy string
		want         int
	}{
		{"forbidden by name", `{"forbid":[{"action":"revokeKey","on":"Key::forbidden by name"}]}`, http.StatusForbidden},
		{"allowed by name", `{"allow":[{"action":"getKey"},{"action":"createKey"},{"action":"revokeKey","on":"Key::allowed by name"}]}`, http.StatusNoContent},
	} {
		code, raw := with(t, e, token, "POST", "/api/v0/keys", `{"name":"`+c.name+`","policy":`+c.policy+`}`)
		var held MadeKey
		if code != http.StatusCreated || json.Unmarshal([]byte(raw), &held) != nil {
			t.Fatalf("%s: make the key: %d %s", c.name, code, raw)
		}
		s, _, err := e.q.CreateSignIn(queue.DefaultTeam, "cockpit", queue.PersonBy(queue.Cause{}, held.ID, held.Name, ""), HashOf("browser of "+c.name), nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if code, raw := with(t, e, held.Key, "DELETE", "/api/v0/keys/"+held.ID+"/signins/"+s.ID, ""); code != c.want {
			t.Errorf("%s: %d %s, want %d", c.name, code, raw, c.want)
		}
	}
}

// An agent's own key is among those its revoke ends: its sign-ins count once.
func TestAnAgentsKeyCountsItsSignInsOnce(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	code, raw := with(t, e, token, "POST", "/api/v0/agents", `{"name":"Counted","harness":"claude","access":"subscription","mode":"direct"}`)
	var ag SavedAgent
	if code/100 != 2 || json.Unmarshal([]byte(raw), &ag) != nil || ag.KeyID == "" {
		t.Fatalf("make an agent: %d %s", code, raw)
	}
	if _, _, err := e.q.CreateSignIn(queue.DefaultTeam, "cockpit", queue.PersonBy(queue.Cause{}, ag.KeyID, "", ""), HashOf("its browser"), nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	code, raw = with(t, e, token, "GET", "/api/v0/keys/"+ag.KeyID+"/made", "")
	var m KeyMade
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &m) != nil || m.Ends.SignIns != 1 {
		t.Errorf("what a revoke of the agent's key ends: %d %s, want its one sign-in", code, raw)
	}
}

// A turn asked for in the browser names the sign-in beside its key, from its asking to
// its end.
func TestATurnNamesTheSignInItWasAskedThrough(t *testing.T) {
	t.Parallel()
	e := keyStack(t)
	held := makeKeyAs(t, e, token, "held")
	browser := signInWith(t, e, held.Key)
	signIn := me(t, e, browser).SignIn.ID
	ref, machine := e.folderRef(t, t.TempDir())
	sess := e.makeSession(t, e.makeWorkspace(t, ref, machine, false))
	code, raw := with(t, e, browser, "POST", "/api/v0/turns", `{"session":"`+sess+`","agent":"claude","prompt":"hi"}`)
	var st Started
	if code/100 != 2 || json.Unmarshal([]byte(raw), &st) != nil || st.Turn == "" {
		t.Fatalf("start a turn in the browser: %d %s", code, raw)
	}
	for _, kind := range []event.Kind{event.TurnAsked, event.TurnEnded} {
		testwait.Until(t, string(kind), func() bool {
			for _, ev := range recorded(t, e, kind) {
				if ev.Turn != st.Turn {
					continue
				}
				if ev.KeyID != held.ID || ev.SignIn == nil || ev.SignIn.ID != signIn {
					t.Fatalf("%s: key %s, sign-in %+v, want %s through %s", kind, ev.KeyID, ev.SignIn, held.ID, signIn)
				}
				return true
			}
			return false
		})
	}
}

// An on registered in the browser names the sign-in beside its key.
func TestAnOnNamesTheSignInItWasRegisteredThrough(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	held := makeKeyAs(t, e, token, "held")
	browser := signInWith(t, e, held.Key)
	signIn := me(t, e, browser).SignIn.ID
	ref, machine := e.folderRef(t, t.TempDir())
	from, to := e.makeSession(t, e.makeWorkspace(t, ref, machine, false)), e.makeSession(t, e.makeWorkspace(t, ref, machine, false))
	body := `{"event":"turn.completed","filter":{"session":"` + from + `"},"session":"` + to + `"}`
	if code, raw := with(t, e, browser, "POST", "/api/v0/ons", body); code != http.StatusCreated {
		t.Fatalf("register an on: %d %s", code, raw)
	}
	if _, err := jobs.RecordDue(e.q, e.store, nil); err != nil {
		t.Fatal(err)
	}
	evs := recorded(t, e, event.OnRegistered)
	if len(evs) != 1 {
		t.Fatalf("%d on.registered, want 1", len(evs))
	}
	if by := evs[0].By; by == nil || by.KeyID != held.ID || by.SignIn != signIn {
		t.Errorf("on.registered by %+v, want %s through %s", by, held.ID, signIn)
	}
}

// What a revoke ends counts the sign-ins of the keys the caller may read, as it lists
// those keys alone.
func TestWhatARevokeEndsCountsTheSignInsOfKeysTheCallerReads(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	held := makeKeyAs(t, e, token, "held")
	shown, hidden := makeKeyAs(t, e, held.Key, "shown"), makeKeyAs(t, e, held.Key, "hidden")
	for _, k := range []MadeKey{shown, hidden} {
		signInWith(t, e, k.Key)
	}
	code, raw := with(t, e, token, "POST", "/api/v0/keys", `{"name":"reader","policy":{"forbid":[{"action":"getKey","on":"Key::hidden"}]}}`)
	var reader MadeKey
	if code != http.StatusCreated || json.Unmarshal([]byte(raw), &reader) != nil {
		t.Fatalf("make the reader: %d %s", code, raw)
	}
	for _, c := range []struct {
		who, key string
		want     int
	}{{"the person", token, 2}, {"a reader that may not read one", reader.Key, 1}} {
		code, raw := with(t, e, c.key, "GET", "/api/v0/keys/"+held.ID+"/made", "")
		var m KeyMade
		if code != http.StatusOK || json.Unmarshal([]byte(raw), &m) != nil || m.Ends.SignIns != c.want || len(m.Ends.Keys) != c.want {
			t.Errorf("%s: %d %s, want %d sign-ins and keys", c.who, code, raw, c.want)
		}
	}
}
