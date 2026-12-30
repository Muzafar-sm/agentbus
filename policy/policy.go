// Package policy is what an actor may do. Two things live here:
//
//   - The words of a saved agent's and a workspace's mode (Direct, Copy).
//   - The lines (Spec, Rule) a key holds, and the one function that decides
//     every action of a key or a turn by them (Decide), up the key's whole
//     chain (DESIGN_policy.md, sections 3 to 6).
//
// The package imports nothing of the module, so every package may use it:
// the queue (which keeps the keys and decides a turn's box) and the API (which decides at its door).
package policy

// The modes, the same words as settings.ModeDirect and ModeCopy.
const (
	// Direct works in the person's folder as it is.
	Direct = "direct"
	// Copy worked in a copy of it. Copy is retired (0.7.7): the word is read
	// from what an earlier release stored, and never written.
	Copy = "copy"
)

// StoredMode is a mode read from what an earlier release stored: sandbox, the
// mode 0.7.4 removed, is Copy. It had Copy's wall, and the rules it
// added are gone. Any other word is itself. No request may name it.
func StoredMode(mode string) string {
	if mode == "sandbox" {
		return Copy
	}
	return mode
}

// BoxNone is an agent's ask for no box (box: none), and the one object of type
// Box: Box::none. Any other word, and none, is the box.
const BoxNone = "none"

// BoxAsker is an agent that runs in the box of whoever asks it (box: asker):
// in the box when the turn that asks is in it, with none when that turn or the
// person has none. The queue reads it once, as the turn is made (queue/box.go),
// so no job holds the word.
const BoxAsker = "asker"

// BoxAsk is the question of a turn that asks for no box: may it run without
// one. Holding the line drops no box by itself; the agent must ask too.
func BoxAsk() Ask { return Ask{Action: "box", On: Named(Box, BoxNone)} }
