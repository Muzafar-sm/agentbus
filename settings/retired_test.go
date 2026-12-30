package settings

import (
	"encoding/json"
	"slices"
	"testing"
)

// What 0.7.3 stored for a person who had set every value that left the
// settings since, in 0.7.4 and 0.7.7, and those that stayed (read off a store 0.7.3 made).
const (
	policy073 = `{"agent_api.apply":true,"allow":["go test"],"ask":["git push"],"context.history_budget":0.3,"forbid":["git push"],"home_files":["~/.aws/config"],` +
		`"limits.max_cost_usd_per_tree":2.5,"limits.max_minutes_per_agent_turn":45,"workspaces.archive_idle_days":7,"workspaces.put_away_after_minutes":20}`
	instructions073 = `{"text":"Be brief in {session}."}`
	rules073        = `{"allow":["go test"],"ask":["git push"],"forbid":["git push"],"home_files":["~/.aws/config"],` +
		`"limits":{"max_cost_usd_per_tree":2.5,"max_minutes_per_agent_turn":45},"agent_api":{"apply":true},"context":{"history_budget":0.3},` +
		`"workspaces":{"put_away_after_minutes":20,"archive_idle_days":7}}`
)

// store073 is the settings database of a data folder that ran 0.7.3.
func store073(t *testing.T, dir string) *DB {
	t.Helper()
	d := openTestDB(t, dir)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO settings(name, value, updated) VALUES ('permissions', ?, '2026-12-24T00:00:00Z'), ('instructions', ?, '2026-12-24T00:00:00Z')`, []any{policy073, instructions073}},
		{`CREATE TABLE rules(version TEXT PRIMARY KEY, policy TEXT NOT NULL, kept TEXT NOT NULL)`, nil},
		{`INSERT INTO rules(version, policy, kept) VALUES ('v', ?, '2026-12-24T00:00:00Z')`, []any{rules073}},
		{`INSERT INTO changes(id, time, setting, keys, version) VALUES ('evt_a', '2026-12-24T00:00:00Z', 'permissions', '["limits.max_cost_usd_per_tree"]', 1), ('evt_b', '2026-12-24T00:00:00Z', 'instructions', '["text"]', 2)`, nil},
		{`UPDATE meta SET value = '2' WHERE key = 'version'`, nil},
	} {
		if _, err := d.db.Exec(q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	d.Close()
	return openTestDB(t, dir)
}

// A store of 0.7.3 that holds every value 0.7.4 no longer knows still opens
// and reads: a cost cap and the like, an allow, ask or forbid list, and the
// Agents may apply switch. The values that stayed hold, the retired ones are
// read past, and its changes still reach the record. The rows stay as they
// are: reading changes nothing.
func TestStoreOf073IsRead(t *testing.T) {
	d := store073(t, t.TempDir())
	s, err := Read(d)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.Policy.HomeFiles, []string{"~/.aws/config"}) || s.Policy.HistoryBudget() != 0.3 {
		t.Errorf("the policy: %+v, want the values that stayed", s.Policy)
	}
	if s.Revision != 2 {
		t.Errorf("settings version %d, want 2", s.Revision)
	}
	var got []string
	d.SetSink(func(c Change) error { got = append(got, c.Setting); return nil }, nil)
	if !slices.Equal(got, []string{"permissions", "instructions"}) {
		t.Errorf("changes handed to the record: %v", got)
	}
	var row map[string]json.RawMessage
	if err := json.Unmarshal([]byte(stored(t, d, SettingPermissions)), &row); err != nil {
		t.Fatal(err)
	}
	if string(row["limits.max_cost_usd_per_tree"]) != "2.5" || string(row["limits.max_minutes_per_agent_turn"]) != "45" || string(row["workspaces.archive_idle_days"]) != "7" || string(row["workspaces.put_away_after_minutes"]) != "20" ||
		string(row["forbid"]) != `["git push"]` || string(row["ask"]) != `["git push"]` || string(row["allow"]) != `["go test"]` || string(row["agent_api.apply"]) != "true" {
		t.Errorf("a retired value left the store: %v", row)
	}
	if got := stored(t, d, "instructions"); got != instructions073 {
		t.Errorf("the instructions left the store: %s", got)
	}
}

// Settings a 0.7.3 control pinned on an attempt, or sends a runner, are read
// with the retired values left out.
func TestRunnerReadsSettingsOf073(t *testing.T) {
	var rs RunnerSettings
	if err := json.Unmarshal([]byte(`{"permissions":`+rules073+`,"permissions_version":"v","instructions":"Be brief.","instructions_version":"i","settings_version":2,"budget":0.3}`), &rs); err != nil {
		t.Fatal(err)
	}
	if s, err := FromRunner(rs); err != nil || s.Revision != 2 || s.HistoryBudget != 0.3 || !slices.Equal(s.Policy.HomeFiles, []string{"~/.aws/config"}) {
		t.Fatalf("%+v %v", s, err)
	}
}
