package main

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/staysup/agentbus/store"
)

// A start's steps are logged with their milliseconds: those before the log
// opens once it opens, in order, the store's own steps among them, and the
// later ones as they end. Each line is fixed wording: a step name and a
// number.
func TestStartClockLogsEachStep(t *testing.T) {
	at := time.Unix(0, 0)
	clk := newStartClock(func() time.Time { return at })
	at = at.Add(7 * time.Millisecond)
	clk.step("settings")
	at = at.Add(1500 * time.Millisecond)
	clk.step("store_open")
	clk.store([]store.OpenStep{{Name: "schema", Took: 1400 * time.Millisecond}, {Name: "last_seq", Took: 0}})
	var lines []string
	logf := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	if len(lines) != 0 {
		t.Fatal("logged before the log opened")
	}
	clk.to(logf)
	at = at.Add(3 * time.Millisecond)
	clk.step("listen")
	clk.done()
	want := []string{
		"startup.step step=settings ms=7",
		"startup.step step=store_open ms=1500",
		"startup.step step=store.schema ms=1400",
		"startup.step step=store.last_seq ms=0",
		"startup.step step=listen ms=3",
		"startup.done ms=1510",
	}
	if !reflect.DeepEqual(lines, want) {
		t.Fatalf("lines:\n%q\nwant:\n%q", lines, want)
	}
}

// A wall clock set back during the start logs a step, and the whole start,
// as no time, never as negative milliseconds.
func TestStartClockNeverLogsANegativeTime(t *testing.T) {
	at := time.Unix(100, 0)
	clk := newStartClock(func() time.Time { return at })
	var lines []string
	clk.to(func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) })
	at = at.Add(-5 * time.Second)
	clk.step("settings")
	at = at.Add(2 * time.Millisecond)
	clk.step("listen")
	clk.done()
	want := []string{
		"startup.step step=settings ms=0",
		"startup.step step=listen ms=2",
		"startup.done ms=0",
	}
	if !reflect.DeepEqual(lines, want) {
		t.Fatalf("lines:\n%q\nwant:\n%q", lines, want)
	}
}

// A store opens with its own steps timed, named from a fixed list.
func TestStoreOpenNamesItsSteps(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/events.db")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var names []string
	for _, s := range st.OpenSteps() {
		names = append(names, s.Name)
	}
	want := []string{"schema", "rename_runs", "ids", "claim_calls", "plan_readings", "left_runs", "last_seq", "commit"}
	if !reflect.DeepEqual(names, want) {
		t.Fatalf("steps %v, want %v", names, want)
	}
}
