package api

import (
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
)

// Every field of TurnRequest is in its fingerprint, but the key it is kept
// under: each one set alone changes it. A field added to TurnRequest and
// left out of turnFingerprint fails here, whatever its tags say.
func TestTurnFingerprintTakesEveryField(t *testing.T) {
	t.Parallel()
	zero := turnFingerprint(TurnRequest{})
	seen := map[string]string{"": zero}
	typ := reflect.TypeOf(TurnRequest{})
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if f.Name == "IdempotencyKey" {
			continue // what the fingerprint is kept under
		}
		var b TurnRequest
		v := reflect.ValueOf(&b).Elem().Field(i)
		switch v.Kind() {
		case reflect.String:
			v.SetString("x")
		case reflect.Int, reflect.Int64, reflect.Int32:
			v.SetInt(7)
		case reflect.Bool:
			v.SetBool(true)
		default:
			t.Fatalf("TurnRequest.%s is a %s: teach this test to set it, and turnFingerprint to take it", f.Name, v.Kind())
		}
		got := turnFingerprint(b)
		for other, h := range seen {
			if h == got {
				t.Errorf("TurnRequest.%s set alone fingerprints as %q does: it is left out of turnFingerprint, or not told apart", f.Name, other)
			}
		}
		seen[f.Name] = got
	}
	// The same value in two fields is two requests.
	if turnFingerprint(TurnRequest{Folder: "x"}) == turnFingerprint(TurnRequest{On: "x"}) {
		t.Error("folder x and on x fingerprint alike")
	}
}

// A keyed first turn's retry with any one field changed is 409, not the
// key's turn: the key's fingerprint is the request exactly as sent. The
// identical request still gets its turn.
func TestOneCallFirstTurnEachFieldChangedIsAConflict(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Copier","harness":"claude","access":"subscription","mode":"direct"}`)
	saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Other","harness":"claude","access":"subscription","mode":"direct"}`)
	soloRef, m := e.folderRef(t, namedDir(t, "solo"))
	otherRef, _ := e.folderRef(t, namedDir(t, "other"))
	on := machineName(t, e, m)
	type req struct{ agent, folder, ref, on, prompt, model, timeout string }
	body := func(r req, key string) string {
		place := fmt.Sprintf(`"folder":%q`, r.folder)
		if r.ref != "" {
			place = fmt.Sprintf(`"folder_ref":%q`, r.ref)
		}
		return fmt.Sprintf(`{"agent":%q,%s,"on":%q,"prompt":%q,"model":%q,"timeout_minutes":%s,"idempotency_key":%q}`,
			r.agent, place, r.on, r.prompt, r.model, r.timeout, key)
	}
	byName := req{"Copier", "solo", "", on, "hi", "m-1", "5"}
	byRef := req{"Copier", "", soloRef, on, "hi", "m-1", "5"}
	for _, first := range []struct {
		key  string
		base req
	}{{"k-name", byName}, {"k-ref", byRef}} {
		code, made, raw := postTurnBody(t, e, body(first.base, first.key))
		if code != http.StatusAccepted {
			t.Fatalf("%s: the first turn: %d %s", first.key, code, raw)
		}
		if code, again, raw := postTurnBody(t, e, body(first.base, first.key)); code != http.StatusAccepted || again.Turn != made.Turn || !again.Existing {
			t.Fatalf("%s: the identical request: %d %s, want turn %s", first.key, code, raw, made.Turn)
		}
	}
	for _, c := range []struct {
		name, key string
		r         req
	}{
		{"agent", "k-name", req{"Other", "solo", "", on, "hi", "m-1", "5"}},
		{"folder", "k-name", req{"Copier", "other", "", on, "hi", "m-1", "5"}},
		{"folder_ref", "k-ref", req{"Copier", "", otherRef, on, "hi", "m-1", "5"}},
		{"on", "k-name", req{"Copier", "solo", "", m, "hi", "m-1", "5"}},
		{"timeout_minutes", "k-name", req{"Copier", "solo", "", on, "hi", "m-1", "6"}},
		{"prompt", "k-name", req{"Copier", "solo", "", on, "bye", "m-1", "5"}},
		{"model", "k-name", req{"Copier", "solo", "", on, "hi", "m-2", "5"}},
	} {
		before := leftNow(t, e)
		if code, _, raw := postTurnBody(t, e, body(c.r, c.key)); code != http.StatusConflict {
			t.Errorf("%s changed alone: %d %s, want 409", c.name, code, raw)
		}
		if now := leftNow(t, e); now != before {
			t.Errorf("%s changed alone wrote %+v from %+v", c.name, now, before)
		}
	}
}

// A turn token's key is its session's own: a sibling in the same request
// tree that sends another turn's key and fields gets no turn of the other's
// back, but a turn of its own, in a session of its own.
func TestOneCallFirstTurnSiblingKeyIsAnotherKey(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	grants := map[string]run.Grant{}
	e.api.cfg.RunnerTokens = fakeTurns(e.store, grants)
	saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Copier","harness":"claude","access":"subscription","mode":"direct"}`)
	held, m := e.folderRef(t, namedDir(t, "held"))
	a := e.makeSession(t, e.makeWorkspace(t, held, m, false))
	b := e.makeSession(t, e.makeWorkspace(t, held, m, false))
	grants["tok_a"] = run.Grant{Session: a, Turn: "t_a", Root: "s_root", Depth: 1}
	grants["tok_b"] = run.Grant{Session: b, Turn: "t_b", Root: "s_root", Depth: 1}
	const sent = `{"agent":"Copier","folder":"held","prompt":"hi","idempotency_key":"k-shared"}`
	post := func(tok string) Started {
		t.Helper()
		code, raw := callAs(t, e, tok, "POST", "/api/v0/turns", sent)
		var st Started
		if code != http.StatusAccepted || decodeInto(raw, &st) != nil {
			t.Fatalf("%s: %d %s", tok, code, raw)
		}
		return st
	}
	first := post("tok_a")
	sibling := post("tok_b")
	if sibling.Turn == first.Turn || sibling.Session == first.Session || sibling.Message == first.Message || sibling.Existing {
		t.Fatalf("the sibling got %+v, the other turn's %+v: a key is its caller's", sibling, first)
	}
	if again := post("tok_a"); again.Turn != first.Turn || !again.Existing {
		t.Fatalf("the first token's own retry: %+v, want turn %s", again, first.Turn)
	}
	if found, err := e.q.HasKey(queue.DefaultTeam, "k-shared"); err != nil || found {
		t.Fatalf("a turn token's key is kept in the person's scope (%v)", err)
	}
}

// tokenTree is a jobs env with the Copier agent and a folder, held, and a
// tree of turn tokens: tok_p in a session of the person's, and tok_c in the
// session tok_p's first turn opens (a child of tok_p's session).
func tokenTree(t *testing.T) (e *env, grants map[string]run.Grant, childSess string) {
	t.Helper()
	e = newJobsEnv(t)
	withAgents(t, e)
	grants = map[string]run.Grant{}
	e.api.cfg.RunnerTokens = fakeTurns(e.store, grants)
	saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Copier","harness":"claude","access":"subscription","mode":"direct"}`)
	held, m := e.folderRef(t, namedDir(t, "held"))
	p := e.makeSession(t, e.makeWorkspace(t, held, m, false))
	grants["tok_p"] = asTurn(t, e, run.Grant{Session: p, Root: p, InFolder: true}, "Copier")
	code, raw := callAs(t, e, "tok_p", "POST", "/api/v0/turns", `{"agent":"Copier","folder":"held","prompt":"open","idempotency_key":"k-open"}`)
	var st Started
	if code != http.StatusAccepted || decodeInto(raw, &st) != nil {
		t.Fatalf("the parent opens the child's session: %d %s", code, raw)
	}
	grants["tok_c"] = asTurn(t, e, run.Grant{Session: st.Session, Root: p, Depth: 1, InFolder: true}, "Copier")
	return e, grants, st.Session
}

// postAs sends body as tok and answers what it started.
func postAs(t *testing.T, e *env, tok, body string) Started {
	t.Helper()
	code, raw := callAs(t, e, tok, "POST", "/api/v0/turns", body)
	var st Started
	if code != http.StatusAccepted || decodeInto(raw, &st) != nil {
		t.Fatalf("%s: %d %s", tok, code, raw)
	}
	return st
}

// A child's turn token that sends its parent's key, with the parent's
// fields, gets a turn of its own, as does the person with the same key: a
// key is its caller's. Each caller's own retry still gets its own turn.
func TestOneCallFirstTurnKeyIsItsCallersOwn(t *testing.T) {
	t.Parallel()
	e, _, _ := tokenTree(t)
	const body = `{"agent":"Copier","folder":"held","prompt":"hi","idempotency_key":"k-one"}`
	parent := postAs(t, e, "tok_p", body)
	child := postAs(t, e, "tok_c", body)
	code, person, raw := postTurnBody(t, e, body)
	if code != http.StatusAccepted {
		t.Fatalf("the person: %d %s", code, raw)
	}
	seen := map[string]string{}
	for who, st := range map[string]Started{"parent": parent, "child": child, "person": person} {
		if st.Existing {
			t.Errorf("%s got an existing turn %s: a key is its caller's", who, st.Turn)
		}
		if other, ok := seen[st.Turn]; ok {
			t.Errorf("%s and %s got one turn %s", who, other, st.Turn)
		}
		seen[st.Turn] = who
	}
	for tok, own := range map[string]Started{"tok_p": parent, "tok_c": child} {
		if again := postAs(t, e, tok, body); again.Turn != own.Turn || !again.Existing {
			t.Errorf("%s's own retry: %+v, want its turn %s", tok, again, own.Turn)
		}
	}
	if code, again, raw := postTurnBody(t, e, body); code != http.StatusAccepted || again.Turn != person.Turn || !again.Existing {
		t.Errorf("the person's own retry: %d %s, want turn %s", code, raw, person.Turn)
	}
}

// On a session that is there, too, a key is its caller's: the parent's and
// the child's turn tokens, and the person, each send the same request with
// the same key into a session all three reach, and each gets a turn of its
// own; each one's retry gets its own back.
func TestSessionTurnKeyIsItsCallersOwn(t *testing.T) {
	t.Parallel()
	e, _, _ := tokenTree(t)
	s := postAs(t, e, "tok_c", `{"agent":"Copier","folder":"held","prompt":"open","idempotency_key":"k-open-s"}`).Session
	body := fmt.Sprintf(`{"session":%q,"agent":"Copier","prompt":"next","idempotency_key":"k-s"}`, s)
	got := map[string]Started{"tok_p": postAs(t, e, "tok_p", body), "tok_c": postAs(t, e, "tok_c", body)}
	code, person, raw := postTurnBody(t, e, body)
	if code != http.StatusAccepted {
		t.Fatalf("the person: %d %s", code, raw)
	}
	got["person"] = person
	seen := map[string]string{}
	for who, st := range got {
		if st.Existing || st.Session != s {
			t.Errorf("%s: %+v, want a turn of its own in %s", who, st, s)
		}
		if other, ok := seen[st.Turn]; ok {
			t.Errorf("%s and %s got one turn %s", who, other, st.Turn)
		}
		seen[st.Turn] = who
	}
	for _, tok := range []string{"tok_p", "tok_c"} {
		if again := postAs(t, e, tok, body); again.Turn != got[tok].Turn || !again.Existing {
			t.Errorf("%s's own retry: %+v, want its turn %s", tok, again, got[tok].Turn)
		}
	}
	if code, again, raw := postTurnBody(t, e, body); code != http.StatusAccepted || again.Turn != person.Turn || !again.Existing {
		t.Errorf("the person's own retry: %d %s, want turn %s", code, raw, person.Turn)
	}
	// Changed alone, a field is another request on this path too.
	if code, _, raw := postTurnBody(t, e, fmt.Sprintf(`{"session":%q,"agent":"Copier","prompt":"next","timeout_minutes":3,"idempotency_key":"k-s"}`, s)); code != http.StatusConflict {
		t.Errorf("timeout_minutes changed alone on a session: %d %s, want 409", code, raw)
	}
}
