package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// review_turn is gone, and the reviews field of a session with it (12-28): a
// review is ask_agent with a prompt that names what to review. A request that
// still sends reviews is refused as any unknown field is, and makes nothing.
func TestASessionThatSendsReviewsIsRefused(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	ref, machine := e.folderRef(t, t.TempDir())
	ws := e.makeWorkspace(t, ref, machine, false)
	before := sessionsCreated(t, e.store)
	for _, body := range []string{
		`{"workspace":"` + ws + `","reviews":"t_0000000000000001"}`,
		`{"workspace":"` + ws + `","reviews":"changes"}`,
		`{"workspace":"` + ws + `","reviews":""}`,
		`{"agent":"shell","reviews":"t_0000000000000001"}`,
	} {
		resp, raw := do(t, e.req(t, "POST", "/api/v0/sessions", strings.NewReader(body)))
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(raw, badSession) {
			t.Errorf("%s: %d %s, want 400 %q", body, resp.StatusCode, raw, badSession)
		}
	}
	if after := sessionsCreated(t, e.store); after != before {
		t.Errorf("the refused requests made %d sessions", after-before)
	}
}

// sessionsCreated counts the record's session.created events.
func sessionsCreated(t *testing.T, st *store.Store) int {
	t.Helper()
	recs, err := st.After(0, store.Filter{}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range recs {
		if r.Kind == event.SessionCreated {
			n++
		}
	}
	return n
}

// A session.created written before review_turn left, which names what it
// reviewed (reviews_turn, reviews_workspace), still reads: its session, its
// turns and its events show, and the stored event is left as it was.
func TestAnOldReviewSessionStillReads(t *testing.T) {
	t.Parallel()
	e := newMineEnv(t)
	e.session(t, "s_reviewer", []string{e.alice}, &event.Origin{Kind: event.OriginAsked, Session: "s_own", Turn: "t_0000000000000001"})
	job, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/f",
		Session: ids.SessionID("s_reviewer"), Prompt: "Review a change another agent made in turn t_0000000000000001."}, queue.Links{KeyID: e.alice})
	if err != nil {
		t.Fatal(err)
	}
	// The old shape, as 0.7.7 wrote it.
	db, err := sql.Open("sqlite", filepath.Join(filepath.Dir(e.db), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE events SET data = json_set(data, '$.reviews_turn', 't_0000000000000001', '$.reviews_workspace', 'ws_s_own')
		WHERE kind = ? AND session = 's_reviewer'`, string(event.SessionCreated)); err != nil {
		t.Fatal(err)
	}
	stored := func() string {
		t.Helper()
		var data string
		if err := db.QueryRow(`SELECT data FROM events WHERE kind = ? AND session = 's_reviewer'`, string(event.SessionCreated)).Scan(&data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	was := stored()
	if !strings.Contains(was, `"reviews_turn":"t_0000000000000001"`) {
		t.Fatalf("the old shape was not written: %s", was)
	}

	if one := e.get(t, aliceToken, "/api/v0/sessions/s_reviewer"); !strings.Contains(one, `"s_reviewer"`) {
		t.Errorf("the session: %s", one)
	}
	if list := e.get(t, aliceToken, "/api/v0/sessions"); !strings.Contains(list, `"s_reviewer"`) {
		t.Errorf("the sessions list leaves it out: %s", list)
	}
	if turns := e.get(t, aliceToken, "/api/v0/turns?session=s_reviewer"); !strings.Contains(turns, job.Turn) {
		t.Errorf("its turns leave out %s: %s", job.Turn, turns)
	}
	var one struct {
		Turn struct {
			ID      string `json:"id"`
			Session string `json:"session"`
			Prompt  string `json:"prompt"`
		} `json:"turn"`
	}
	if raw := e.get(t, aliceToken, "/api/v0/turns/"+job.Turn); json.Unmarshal([]byte(raw), &one) != nil ||
		one.Turn.ID != job.Turn || one.Turn.Session != "s_reviewer" || !strings.HasPrefix(one.Turn.Prompt, "Review a change") {
		t.Errorf("its turn: %s", raw)
	}
	var page struct {
		Events []map[string]any `json:"events"`
	}
	if raw := e.get(t, aliceToken, "/api/v0/sessions/s_reviewer/events"); json.Unmarshal([]byte(raw), &page) != nil || len(page.Events) == 0 ||
		page.Events[0]["kind"] != string(event.SessionCreated) {
		t.Errorf("its events: %s", raw)
	}
	if now := stored(); now != was {
		t.Errorf("reading changed the stored event:\n%s\nwas\n%s", now, was)
	}
}
