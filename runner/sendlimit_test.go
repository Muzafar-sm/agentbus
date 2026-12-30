package runner

import (
	"testing"
)

// A refusal halves the size; a run of sends that went through grows it
// back, up to the caller's max, where none is learned any more.
func TestLimitHalvesAndGrowsBack(t *testing.T) {
	var l sendLimit
	const max = 1 << 20
	if c := l.Cap(max); c != max {
		t.Fatalf("no size learned: %d, want %d", c, max)
	}
	if now, smaller := l.Refused(max); !smaller || now != max/2 || l.Cap(max) != max/2 {
		t.Fatalf("one refusal: %d %v, cap %d", now, smaller, l.Cap(max))
	}
	for range limitGrowFrom - 1 {
		l.Went(max, l.Cap(max))
	}
	if c := l.Cap(max); c != max/2 {
		t.Fatalf("before a run went through: %d, want %d", c, max/2)
	}
	l.Went(max, l.Cap(max))
	if c := l.Cap(max); c != max {
		t.Fatalf("after a run went through: %d, want %d", c, max)
	}
}

// Behind a real limit, a refusal comes once in a run that grows longer each
// time: over 10,000 sends, a few dozen refusals, never one on every try.
func TestLimitBehindARealLimitRefusesRarely(t *testing.T) {
	var l sendLimit
	const max, real = 8 << 20, 300 << 10
	refused := 0
	for range 10000 {
		if c := l.Cap(max); c > real {
			l.Refused(c)
			refused++
			continue
		}
		l.Went(max, l.Cap(max))
	}
	if refused > 40 {
		t.Fatalf("%d refusals in 10,000 sends behind a real limit", refused)
	}
	if c := l.Cap(max); c > real {
		t.Fatalf("the size is %d, past the real limit %d", c, real)
	}
}

// Sends far below the learned size say nothing of the limit: a run of them
// does not grow it, and a run of sends of at least half of it does.
// (Fable on f094287c: small batches grew the size back to a limit they
// never tried.)
func TestSendsFarBelowTheLearnedSizeDoNotGrowIt(t *testing.T) {
	var l sendLimit
	const max = 8 << 20
	l.Refused(1 << 20)
	learned := l.Cap(max)
	for range 10 * limitGrowFrom {
		l.Went(max, 4<<10)
	}
	if c := l.Cap(max); c != learned {
		t.Fatalf("after small sends the size is %d, want %d", c, learned)
	}
	for range limitGrowFrom {
		l.Went(max, learned/2)
	}
	if c := l.Cap(max); c != 2*learned {
		t.Fatalf("after sends of half the size, it is %d, want %d", c, 2*learned)
	}
}
