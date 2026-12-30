package queue

import (
	"encoding/json"
	"strings"
	"testing"
)

// The first turn's key of a page of sessions is one search of
// jobs_session_latest per session, never a scan of jobs, however many jobs the
// queue holds: the session list asks it for every page (api's withMine).
func TestFirstTurnKeysUseTheirIndex(t *testing.T) {
	q, _ := open(t)
	names, _ := json.Marshal([]string{"s1", "s2"})
	rows, err := q.db.Query("EXPLAIN QUERY PLAN "+firstTurnKeysSQL, DefaultTeam, string(names))
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	all := strings.Join(plan, " | ")
	if !strings.Contains(all, "USING INDEX jobs_session_latest (team=? AND session=? AND kind=?)") ||
		!strings.Contains(all, "USING INTEGER PRIMARY KEY (rowid=?)") || len(scansOf(all, firstTurnKeysSQL, "jobs")) > 0 {
		t.Fatalf("plan %q: want one search of jobs_session_latest per session, and jobs read by rowid", all)
	}
}
