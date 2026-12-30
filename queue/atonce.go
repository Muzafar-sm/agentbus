package queue

// Turns at once: how many delegated turns (turns agents started) one machine
// runs at once. It has one owner, the machine's row on control (his call,
// 2026-12-03; plans/PLAN_0_6_11_settings.md section 9). The row holds a
// value only when someone set one: the person, through the API
// (SetTurnsAtOnce), or an older release's upgrade, which carried a value set
// before 0.6.11. Otherwise the machine's default holds, which its
// runner works out and reports (inventory.turns; DESIGN_0_6_11 3.0: the
// runner manages its machine), so nobody has to set anything. Control works
// out no default of its own: a machine that reported none runs no delegated
// turn until it does.
//
// A take reads the row in its own transaction, so a change holds for the
// next take, with no restart. A runner's beat or enroll never writes it. Turns
// at once only makes delegated turns wait; it never refuses one.
//
// Prior art: OpenStack Placement keeps a provider's capacity on the
// provider's own inventory record, and an operator's adjustment (reserved,
// allocation_ratio) on that same record; Kubernetes keeps max-pods per node.
// Neither has a global number, and neither has one here.

import (
	"database/sql"
	"fmt"
)

// MaxTurnsAtOnce bounds a value set on a machine.
const MaxTurnsAtOnce = 64

// turnsAtOnce is a machine's turns at once: its row's value when one is set,
// else the default its runner reported, else 0.
func turnsAtOnce(set sql.NullInt64, caps *Capabilities) int {
	if set.Valid && set.Int64 >= 1 {
		return int(set.Int64)
	}
	if caps == nil || caps.Inventory == nil {
		return 0
	}
	return caps.Inventory.Turns.Total
}

// folderPlaces is how many folder jobs the runner's report says it runs at
// once (inventory.folder_jobs), or FolderCapacity for a report with none,
// such as a runner's enroll before its first report: control keeps no count
// of its own for a runner that reported one.
func (c *Capabilities) folderPlaces() int {
	if c == nil || c.Inventory == nil || c.Inventory.FolderJobs.Total < 1 {
		return FolderCapacity
	}
	return c.Inventory.FolderJobs.Total
}

// SetTurnsAtOnce sets machine's turns at once (its id, con_ and 16 hex
// digits) to n, 1 to MaxTurnsAtOnce, or with nil returns it to the machine's
// default. The value goes on the row that stands for the machine (Machine),
// and stays with the machine when it signs in again (adoptMachineTx). It
// answers ErrNotFound for no such machine of team (any other shape of id, a
// runner row's own id among them), ErrBadState for a value out of range.
func (q *Queue) SetTurnsAtOnce(team, machine string, n *int) (Runner, error) {
	return q.SetTurnsAtOnceBy(team, machine, n, nil)
}

// SetTurnsAtOnceBy is SetTurnsAtOnce asked by by:
// checked in the same transaction as the update, so a caller of whom a key
// was revoked first gets ErrTreeRevoked and writes nothing.
func (q *Queue) SetTurnsAtOnceBy(team, machine string, n *int, by *By) (Runner, error) {
	if n != nil && (*n < 1 || *n > MaxTurnsAtOnce) {
		return Runner{}, ErrBadState
	}
	var v any
	if n != nil {
		v = *n
	}
	if err := q.tx(func(tx *sql.Tx) error {
		if err := q.askerLive(tx, team, by); err != nil {
			return err
		}
		id, err := machineRowTx(tx, team, machine)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE runners SET at_once = ? WHERE id = ?`, v, id); err != nil {
			return fmt.Errorf("queue: write runner: %w", err)
		}
		return nil
	}); err != nil {
		return Runner{}, err
	}
	q.wake() // a raised value may let a waiting turn start
	return q.Machine(team, machine)
}
