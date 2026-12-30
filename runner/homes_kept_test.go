package runner

// The runner never removes a session home on its own (disk step 1, his decision
// of 12-22, after Agy's reviews of rounds 9 to 11 each found a conversation
// lost). A home can hold a conversation the record cannot rebuild: agy keeps
// its own in .gemini, and a vendor's resume state lives there. So the home goes
// only when a person archives the session (removals_test.go).

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// An agy home (its conversation in .gemini) and a claude home stay after more
// than a year without use with free space plenty, after clearing under the full
// mark, and after the runner starts again.
func TestHomesStayWhateverTheDiskSays(t *testing.T) {
	r, root := storageRunner(t)
	storageControl(t, r)
	conv := filepath.Join(homeOf(t, root, "s_0123456789abcdef"), ".gemini", "conversations", "c1.json")
	writeN(t, conv, 2000)
	claude := homeOf(t, root, "s_fedcba9876543210")
	r.cfg.Storage.TestFree = plentyFree
	r.tidy(context.Background(), time.Now().Add(400*24*time.Hour))
	r.cfg.Storage.TestFree = func() (int64, error) { return 0, nil }
	r.storageStep(context.Background()) // at the full mark: clears under it too
	again := &Runner{cfg: r.cfg, meter: meter{kick: make(chan struct{}, 1)}}
	again.storageStep(context.Background())
	for _, p := range []string{conv, claude} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s: %v, want it kept", p, err)
		}
	}
}
