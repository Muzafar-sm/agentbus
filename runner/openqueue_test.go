package runner

import (
	"time"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/queue/queuetest"
)

// openQueue is queuetest.Open with the agents this package's tests name.
func openQueue(path string, now func() time.Time, owner ids.OwnerID) (*queue.Queue, error) {
	return queuetest.Open(path, now, owner, "a1", "a_0123456789abcdef", "opencode")
}
