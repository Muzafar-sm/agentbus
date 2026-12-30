package settings

import (
	"path/filepath"
	"testing"

	"github.com/staysup/agentbus/settings/settingstest"
)

// A read of the database takes the settings version and the value from one
// transaction: another handle that writes between the two reads is not seen
// by either. Read one query after the other, the version would be the old
// one and the value the new one.
func TestDBReadOneTransaction(t *testing.T) {
	dir := t.TempDir()
	a := openTestDB(t, dir)
	before, err := Read(a)
	if err != nil {
		t.Fatal(err)
	}
	afterVersionRead = func() { settingstest.Set(t, filepath.Join(dir, DBFile), `{"home_files":["~/written-in-between"]}`) }
	got, err := Read(a)
	afterVersionRead = nil
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != before.Revision || got.PolicyVersion != before.PolicyVersion {
		t.Fatalf("read %q at settings version %d; that version held %q at %d", got.PolicyVersion, got.Revision, before.PolicyVersion, before.Revision)
	}
	// The write is there for the next read.
	if got, _ := Read(a); got.Revision <= before.Revision || len(got.Policy.HomeFiles) != 1 {
		t.Fatalf("the write in between is missing: %+v", got)
	}
}
