package main

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/staysup/agentbus/api"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/queue/queuetest"
	"github.com/staysup/agentbus/tokenshape"
)

// usedHome is AGENTBUS_HOME for a service on the data folder home, with the
// general agents saved there first (saveGeneral).
func usedHome(t testing.TB, home string) string {
	t.Helper()
	saveGeneral(t, home)
	return "AGENTBUS_HOME=" + home
}

// newFolderEnv, set in a test's own environment, starts its services on a data
// folder as a new install has it, with nothing saved.
const newFolderEnv = "ABTEST_NEW_FOLDER"

// saveGeneral gives a data folder no service has used the person's first key and
// the agents claude, codex and agy (queuetest.General), so a test may name one. A folder with a jobs.db is
// left as it is, and so is every one of a test that sets newFolderEnv.
func saveGeneral(t testing.TB, home string) {
	t.Helper()
	path := filepath.Join(home, "jobs.db")
	if ownEnv(t).Getenv(newFolderEnv) != "" {
		return
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	tok, err := loadToken(filepath.Join(home, tokenFile), tokenshape.PersonTokenPrefix)
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(path, nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if _, err := q.CreateKey(queue.DefaultTeam, firstKeyName, policy.Root(), nil, api.HashOf(tok), time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := queuetest.General(q, "own_0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
}
