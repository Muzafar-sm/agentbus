package replay

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/store"
)

// keptSplit keeps each of src's calls in a real store, whose top is split
// into pieces there (body.SplitTop), and puts back what the store reads, so
// the replay reads calls kept the new way. Each call's top must be split:
// one large value at least.
func keptSplit(t *testing.T, src *fakeSource) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	for x, cc := range src.calls {
		if _, ps := body.SplitTop(cc.Request); len(ps) == 0 {
			t.Fatalf("call %s: its top has no large value, so it is not split", x)
		}
		c := body.Call{Exchange: x, Session: "s", Vendor: cc.Vendor, Time: time.Unix(1793858039, 0), Size: 1,
			Request: body.Request{Top: cc.Request}}
		for _, p := range cc.Pieces {
			c.Pieces = append(c.Pieces, body.Piece{Kind: p.Kind, Label: p.Label, JSON: p.JSON})
		}
		if err := st.KeepCall(c); err != nil {
			t.Fatal(err)
		}
		got, found, err := st.CallContext(x, true)
		if err != nil || !found {
			t.Fatalf("call %s: found %v, %v", x, found, err)
		}
		if !bytes.Equal(got.Request, cc.Request) {
			t.Fatalf("call %s: top\n got %s\nwant %s", x, got.Request, cc.Request)
		}
		src.calls[x] = got
	}
}

// widen adds a large top-level field to each of src's calls, so their tops
// split.
func widen(src *fakeSource) {
	for x, cc := range src.calls {
		f, _ := body.Fields(cc.Request)
		f = append(f, body.Field{Key: "x_large", Value: []byte(`"` + strings.Repeat("w", 2*body.TopInline) + `"`)})
		cc.Request = body.Object(f)
		src.calls[x] = cc
	}
}

// sameRewrite says a replay that reads calls kept the new way rewrites req
// byte for byte as one that reads them whole, and splices.
func sameRewrite(t *testing.T, src *fakeSource, mk func(Source) *Replayer, req string) []byte {
	t.Helper()
	want := mk(src).Rewrite("s", "t2", []byte(req), allBetas)
	if want.Refuse != nil || want.Body == nil {
		t.Fatalf("not spliced from whole tops: %+v", want.Events)
	}
	keptSplit(t, src)
	got := mk(src).Rewrite("s", "t2", []byte(req), allBetas)
	if !bytes.Equal(got.Body, want.Body) || got.Replayed != want.Replayed {
		t.Fatalf("a replay from split tops differs\n got %s\nwant %s", got.Body, want.Body)
	}
	return got.Body
}

// Claude: the earlier turn's prior_turn_context, which grew the store, is
// read from a top kept in pieces and carried into the replayed turn.
func TestReplayClaudeFromSplitTop(t *testing.T) {
	long := strings.Repeat("c", 3*body.TopInline)
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.addCall(t, "t1", "x-1", strings.Replace(t1Last, `"context":"c1"`, `"context":"`+long+`"`, 1), t1Reply, "end_turn")
	src.addTurn("t2", "which word?", "t1")
	out := sameRewrite(t, src, func(s Source) *Replayer { return New(s) }, t2First("which word?"))
	if !strings.Contains(string(out), long) {
		t.Fatal("the earlier turn's prior_turn_context is not carried")
	}
}

// Codex: the thread id read from the kept top survives the split.
func TestReplayCodexFromSplitTop(t *testing.T) {
	src, _ := codexTwoTurns(t)
	widen(src)
	sameRewrite(t, src, func(s Source) *Replayer { return NewCodex(s) },
		codexReq(thread2, append(context("b", "read-only"), prompt("b", p2))...))
}

// OpenCode (chat completions): the model read from the kept top survives the
// split.
func TestReplayOpenCodeFromSplitTop(t *testing.T) {
	src, _ := chatTwoTurns(t)
	widen(src)
	sameRewrite(t, src, func(s Source) *Replayer { return NewChatCompletions(s) },
		chatReq("glm", chatSysMsg(chatSys), chatUser(chatP2)))
}
