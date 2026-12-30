package event

import (
	"encoding/json"
	"testing"
)

// The events of a copy that releases before 0.7.7 wrote are read as they were
// written: every field comes back, though nothing writes one any more.
func TestACopysOldEventsAreReadWhole(t *testing.T) {
	for _, old := range []string{
		`{"id":"evt_1","time":"2026-12-01T10:00:00Z","kind":"workspace.applied","session":"s_1","workspace":"ws_1","turn":"t_2","applied":{"turns":["t_1","t_2"],"from":"c1","to":"c2","against":{"update":"u1","markers":["u1"],"left":[{"path":"b.txt","sha256":"h","update":"u1"}]},"result":"applied","files":["a.txt"],"count":1}}`,
		`{"id":"evt_2","time":"2026-12-01T10:00:00Z","kind":"workspace.updated","workspace":"ws_1","updated":{"result":"merged","from":"c1","to":"c2","folded_turns":["t_1"],"head_turn":"t_2","unresolved":["b.txt"],"left":[{"path":"b.txt","sha256":"h"}]}}`,
		`{"id":"evt_3","time":"2026-12-01T10:00:00Z","kind":"workspace.snapshot","workspace":"ws_1","snapshot":{"turns":[{"turn":"t_1","changeset":"c1","checkpoint":"cp1"}],"unrecorded":["t_2"],"mark":0,"applied_turn":"t_1","applied_to":"c1","applied":true,"update":{"from":"c1","to":"c2"},"discarded_at":"2026-12-01T09:00:00Z","changed":["t_1"],"turn_checkpoints":{"c1":"cp1"},"merge_checkpoints":{}}}`,
	} {
		var e Event
		if err := json.Unmarshal([]byte(old), &e); err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		var was, now map[string]any
		_ = json.Unmarshal([]byte(old), &was)
		_ = json.Unmarshal(b, &now)
		for k, v := range was {
			w, _ := json.Marshal(v)
			n, _ := json.Marshal(now[k])
			if string(w) != string(n) {
				t.Errorf("%s: %s read back as\n%s, want\n%s", e.Kind, k, n, w)
			}
		}
	}
}
