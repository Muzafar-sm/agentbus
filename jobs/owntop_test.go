package jobs

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/redact"
)

// splitManifest is a protocol-14 call manifest for top: its large values as
// pieces between the skeleton's text, as the runner sends it (wireCall).
func splitManifest(t *testing.T, top []byte, pieces []RecordPiece) (hc string, parts []RecordPart, tops []string) {
	t.Helper()
	skel, ps := body.SplitTop(top)
	if len(ps) == 0 {
		t.Fatal("the top has no large value")
	}
	cm := CallManifest{Vendor: "anthropic", Time: time.Now().UTC(), Size: len(top), Pieces: pieces}
	for i, text := range body.TopText(skel, ps) {
		cm.TopParts = append(cm.TopParts, TopPart{Text: string(text)})
		if i < len(ps) {
			h, pp := partsOf(ps[i].JSON)
			cm.TopParts = append(cm.TopParts, TopPart{Hash: h})
			parts = append(parts, pp...)
			tops = append(tops, h)
		}
	}
	hc, pc := manifest(t, cm)
	return hc, append(parts, pc...), tops
}

// A runner of protocol 14 sends a call's top split: control joins it, keeps
// the call with its top byte for byte, and holds no piece of the whole top
// beside the call's row. A large value control holds already is answered
// held at its first part, so a list resent on every call is not sent again.
func TestOwnLoginSplitTopKeptOnce(t *testing.T) {
	w := newOwnWorld(t, true)
	sys := []byte(`{"type":"text","text":"be brief"}`)
	hs, ps := partsOf(sys)
	entry := func(i int) string {
		return fmt.Sprintf(`{"id":%d,"text":%q}`, i, strings.Repeat("e", 2*body.TopInline))
	}
	top1 := []byte(`{"model":"m","list":[` + entry(1) + `]}`)
	top2 := []byte(`{"model":"m","list":[` + entry(1) + `,` + entry(2) + `]}`)

	hc, pc, tops1 := splitManifest(t, top1, []RecordPiece{{Kind: "system", Hash: hs}})
	code, ack := w.record(t, RecordBatch{Events: []json.RawMessage{w.requested("evt_1", "x-1")}, Parts: slices.Concat(ps, pc),
		Bodies: []RecordBody{{Exchange: "x-1", Kind: BodyCall, Hash: hc}}})
	if code != 200 || len(ack.Missing) != 0 || len(ack.Refused) != 0 {
		t.Fatalf("a split top: %d %+v", code, ack)
	}
	c, found, err := w.st.CallContext("x-1", true)
	if err != nil || !found || string(c.Request) != string(top1) || len(c.Pieces) != 1 {
		t.Fatalf("the call on control: %s %v %v", c.Request, found, err)
	}
	whole, _ := partsOf(top1)
	if _, found, _ := w.st.PieceBytes(whole); found {
		t.Fatal("control holds the whole top as a piece too")
	}

	// The next call resends entry 1: its first part is answered held.
	hc2, pc2, tops2 := splitManifest(t, top2, []RecordPiece{{Kind: "system", Hash: hs}})
	if tops2[0] != tops1[0] {
		t.Fatal("the same entry hashed apart")
	}
	code, ack = w.record(t, RecordBatch{Events: []json.RawMessage{w.requested("evt_2", "x-2")}, Parts: pc2,
		Bodies: []RecordBody{{Exchange: "x-2", Kind: BodyCall, Hash: hc2}}})
	if code != 200 || !slices.Contains(ack.Held, tops1[0]) || len(ack.Missing) != 0 {
		t.Fatalf("the next call: %d %+v", code, ack)
	}
	if c, _, err := w.st.CallContext("x-2", true); err != nil || string(c.Request) != string(top2) {
		t.Fatalf("the next call on control: %s %v", c.Request, err)
	}
}

// A small top goes as text only, with no piece (CodeRabbit asked): control
// keeps the call with its top as sent.
func TestOwnLoginTextOnlyTopKept(t *testing.T) {
	w := newOwnWorld(t, true)
	top := `{"model":"m","stream":true}`
	hc, pc := manifest(t, CallManifest{Vendor: "anthropic", Time: time.Now().UTC(), Size: 10,
		TopParts: []TopPart{{Text: top}}})
	code, ack := w.record(t, RecordBatch{Events: []json.RawMessage{w.requested("evt_1", "x-1")}, Parts: pc,
		Bodies: []RecordBody{{Exchange: "x-1", Kind: BodyCall, Hash: hc}}})
	if code != 200 || len(ack.Missing) != 0 || len(ack.Refused) != 0 {
		t.Fatalf("a text-only top: %d %+v", code, ack)
	}
	if c, found, err := w.st.CallContext("x-1", true); err != nil || !found || string(c.Request) != top {
		t.Fatalf("the call on control: %s %v %v", c.Request, found, err)
	}
}

// A protocol-14 top quoting a credential control knows and the runner does
// not: control holds it nowhere, neither in the manifest piece while it
// waits for its call nor in the call's top (Fable t_22f2d2290ae8dee0 P2: as
// base64 text, the manifest piece kept it).
func TestOwnLoginSplitTopHidesControlsCredential(t *testing.T) {
	const tok = "abc_only-control-knows-split-0123456789abcdef"
	redact.Known.Pin(tok)
	w := newOwnWorld(t, true)
	top := []byte(`{"model":"m","key":"` + tok + `","list":["` + strings.Repeat("v", 2*body.TopInline) + `"]}`)
	hc, pc, _ := splitManifest(t, top, nil)
	// The parts first, the body in a later batch: the manifest waits.
	code, ack := w.record(t, RecordBatch{Events: []json.RawMessage{w.requested("evt_1", "x-1")}, Parts: pc})
	if code != 200 || !slices.Contains(ack.Held, hc) {
		t.Fatalf("the parts of a split top quoting control's credential: %d %+v", code, ack)
	}
	if b, found, _ := w.st.PieceBytes(hc); !found || strings.Contains(string(b), tok) {
		t.Fatalf("the manifest piece on control: %q %v", b, found)
	}
	code, ack = w.record(t, RecordBatch{Bodies: []RecordBody{{Exchange: "x-1", Kind: BodyCall, Hash: hc}}})
	if code != 200 || len(ack.Missing) != 0 || len(ack.Refused) != 0 {
		t.Fatalf("a split top quoting control's credential: %d %+v", code, ack)
	}
	c, found, err := w.st.CallContext("x-1", true)
	if err != nil || !found || strings.Contains(string(c.Request), tok) || !strings.Contains(string(c.Request), `"model":"m"`) {
		t.Fatalf("the call on control: %s %v %v", c.Request, found, err)
	}
}

// Once control has read a runner's manifest and kept the call, the
// manifest is not stored, nor a protocol-13 runner's whole top, nor a
// reply's manifest: the call and reply rows and their content pieces are
// all control keeps (2026-12-14: 1.8 GB of a live record's pieces were
// such transport copies). A body named again later finds its manifest
// missing, and the runner sends it again.
func TestOwnLoginTransportCopiesNotKept(t *testing.T) {
	w := newOwnWorld(t, true)
	msg := []byte(`{"role":"user","content":"hello"}`)
	hm, pm := partsOf(msg)
	top := []byte(`{"model":"m","list":["` + strings.Repeat("o", 2*body.TopInline) + `"]}`)
	ht, pt := partsOf(top)
	hc, pc := manifest(t, CallManifest{Vendor: "anthropic", Time: time.Now().UTC(), Size: 10, Top: ht,
		Pieces: []RecordPiece{{Kind: body.Message, Label: "user", Hash: hm}}})
	answer := []byte(`{"role":"assistant","content":[{"type":"text","text":"hi"}]}`)
	ha, pa := partsOf(answer)
	hr, pr := manifest(t, ReplyManifest{Status: 200, Time: time.Now().UTC(), Message: ha})
	code, ack := w.record(t, RecordBatch{Events: []json.RawMessage{w.requested("evt_1", "x-1")}, Parts: slices.Concat(pm, pt, pc, pa, pr),
		Bodies: []RecordBody{{Exchange: "x-1", Kind: BodyCall, Hash: hc}, {Exchange: "x-1", Kind: BodyReply, Hash: hr}}})
	if code != 200 || len(ack.Missing) != 0 || len(ack.Refused) != 0 {
		t.Fatalf("a call and its reply: %d %+v", code, ack)
	}
	c, found, err := w.st.CallContext("x-1", true)
	if err != nil || !found || string(c.Request) != string(top) || len(c.Pieces) != 1 || string(c.Pieces[0].JSON) != string(msg) ||
		c.Reply == nil || string(c.Reply.JSON) != string(answer) {
		t.Fatalf("the call on control: %+v %v %v", c, found, err)
	}
	for name, h := range map[string]string{"the call's manifest": hc, "the whole top": ht, "the reply's manifest": hr} {
		if _, found, _ := w.st.PieceBytes(h); found {
			t.Errorf("control holds %s after the body was kept", name)
		}
	}
	for name, h := range map[string]string{"the message": hm, "the reply": ha} {
		if _, found, _ := w.st.PieceBytes(h); !found {
			t.Errorf("control lost %s", name)
		}
	}
	// The same body named again: its manifest is missing, so nothing is
	// kept twice and the runner sends the manifest again.
	code, ack = w.record(t, RecordBatch{Bodies: []RecordBody{{Exchange: "x-1", Kind: BodyCall, Hash: hc}}})
	if code != 200 || !slices.Contains(ack.Missing, hc) {
		t.Fatalf("the body named again: %d %+v", code, ack)
	}
}

// A manifest that names the whole top as one piece is kept, its top split in the
// row. And control takes a runner of MinProtocol to ProtocolVersion, no other.
func TestOwnLoginWholeTopKeptAndProtocolsTaken(t *testing.T) {
	w := newOwnWorld(t, true)
	top := []byte(`{"model":"m","list":["` + strings.Repeat("o", 2*body.TopInline) + `"]}`)
	ht, pt := partsOf(top)
	hc, pc := manifest(t, CallManifest{Vendor: "anthropic", Time: time.Now().UTC(), Size: 10, Top: ht})
	code, ack := w.record(t, RecordBatch{Events: []json.RawMessage{w.requested("evt_1", "x-1")}, Parts: slices.Concat(pt, pc),
		Bodies: []RecordBody{{Exchange: "x-1", Kind: BodyCall, Hash: hc}}})
	if code != 200 || len(ack.Missing) != 0 || len(ack.Refused) != 0 {
		t.Fatalf("a body with its whole top: %d %+v", code, ack)
	}
	if c, found, err := w.st.CallContext("x-1", true); err != nil || !found || string(c.Request) != string(top) {
		t.Fatalf("the call on control: %s %v %v", c.Request, found, err)
	}
	// And its register, take and heartbeat.
	rearm(t, w.srv)
	if code := send(t, w.srv, enrollTok, "POST", "/api/v0/runner/register", EnrollRequest{Name: "old", Capacity: 1, Protocol: MinProtocol}, nil); code != 201 {
		t.Fatalf("register of protocol %d: %d", MinProtocol, code)
	}
	if code := send(t, w.srv, w.token, "POST", "/api/v0/runner/heartbeat", RunnerBeat{Protocol: MinProtocol}, nil); code != 200 {
		t.Fatalf("heartbeat of protocol %d: %d", MinProtocol, code)
	}
	if code := send(t, w.srv, w.token, "POST", "/api/v0/runner/take", TakeRequest{Protocol: MinProtocol, Lane: queue.LaneInteractive}, nil); code != 204 {
		t.Fatalf("take of protocol %d: %d", MinProtocol, code)
	}
	if code := send(t, w.srv, w.token, "POST", "/api/v0/runner/take", TakeRequest{Protocol: MinProtocol - 1, Lane: queue.LaneInteractive}, nil); code != 400 {
		t.Fatalf("take of protocol %d: %d", MinProtocol-1, code)
	}
	// 23 ran a boxed scratch's command with no box, and 24 still made new copies.
	for _, old := range []int{23, 24} {
		if code := send(t, w.srv, w.token, "POST", "/api/v0/runner/take", TakeRequest{Protocol: old, Lane: queue.LaneInteractive}, nil); code != 400 {
			t.Fatalf("take of protocol %d: %d", old, code)
		}
	}
	if code := send(t, w.srv, w.token, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion + 1, Lane: queue.LaneInteractive}, nil); code != 400 {
		t.Fatalf("take of protocol %d: %d", ProtocolVersion+1, code)
	}
}

// A manifest whose top is both whole and in parts, neither, a part that is
// both text and a piece, or parts that join to no JSON, is refused for good.
func TestOwnLoginBadTopPartsRefused(t *testing.T) {
	w := newOwnWorld(t, true)
	piece := []byte(`"` + strings.Repeat("p", 2*body.TopInline) + `"`)
	hp, pp := partsOf(piece)
	for i, cm := range []CallManifest{
		{Top: hp, TopParts: []TopPart{{Text: `{}`}}},
		{},
		{TopParts: []TopPart{{Text: `{"a":`, Hash: hp}, {Text: `}`}}},
		{TopParts: []TopPart{{Text: `{"a":`}, {Hash: hp}}},
		{TopParts: []TopPart{{Text: `{"a":`}, {Hash: "nohash"}, {Text: `}`}}},
	} {
		x := fmt.Sprintf("x-%d", i)
		h, pc := manifest(t, cm)
		code, ack := w.record(t, RecordBatch{Events: []json.RawMessage{w.requested(fmt.Sprintf("evt_%d", i), x)}, Parts: slices.Concat(pp, pc),
			Bodies: []RecordBody{{Exchange: x, Kind: BodyCall, Hash: h}}})
		if code != 200 || !slices.Contains(ack.Refused, h) {
			t.Fatalf("manifest %d: %d %+v", i, code, ack)
		}
		if _, found, _ := w.st.CallContext(x, true); found {
			t.Fatalf("manifest %d: a call was kept", i)
		}
	}
}
