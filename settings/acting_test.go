package settings

import (
	"testing"
)

// A database made before 0.6.16, without the actor column, gets it when
// opened, and a stored change names who made it when the record takes it.
func TestStoredChangeNamesItsActor(t *testing.T) {
	dir := t.TempDir()
	d := openTestDB(t, dir)
	if _, err := d.db.Exec(`ALTER TABLE changes DROP COLUMN actor`); err != nil {
		t.Fatal(err)
	}
	d.Close()
	d = openTestDB(t, dir)
	by := `{"kind":"person","key_id":"key_0123456789abcdef","key_name":"deploy"}`
	if _, err := d.db.Exec(`INSERT INTO changes(id, time, setting, keys, version, actor) VALUES
		('evt_a', '2026-12-24T00:00:00Z', 'permissions', '["home_files"]', 1, ?),
		('evt_b', '2026-12-24T00:00:00Z', 'permissions', '["home_files"]', 2, '')`, by); err != nil {
		t.Fatal(err)
	}
	var got []Change
	d.SetSink(func(c Change) error { got = append(got, c); return nil }, nil)
	if len(got) != 2 || string(got[0].By) != by || len(got[1].By) != 0 {
		t.Fatalf("the sink got %+v", got)
	}
}
