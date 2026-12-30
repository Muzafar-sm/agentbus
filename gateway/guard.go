package gateway

// The guard refuses a call of a tool, or of a tool in one mode, that an
// AgentBus tool replaces on this turn (harness.Info.Replacements). It works on
// the model's reply, before the agent sees the call, for Claude Code (Anthropic
// Messages) and codex (OpenAI Responses). It decides nothing else: what a turn
// may do is policy.Decide's, over the lines of the key it acts with, and what
// its commands can touch is its box's. No shell command is read here, and every
// other call passes byte for byte.
//
// The method was measured with real agents (Claude Code 2.1.319 on sonnet,
// codex-cli 0.164.0, 2026-11-08): the tool call's name is renamed in the
// reply, to AgentBusRefused_<name>, so the agent has no such tool and does
// not run it. On every later request the gateway puts the real name back and
// replaces that call's output with a plain refusal. Both agents accepted it
// and did not try another route. The prefix is the only marker, so the history
// is fixed on any request that carries it, whatever turn it belongs to.
//
// A call is held back from its first event until its last, the shortest span
// that shows its whole input before the agent can act on it: codex runs a call
// at its response.output_item.done, not at the reply's end. Nothing else is
// held back. Unstreamed replies are guarded too: Claude Code sends one after a
// stream has been idle 300 seconds.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"math/big"
	"slices"
	"strings"
	"sync"

	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
)

// Guard gives a run's turn's replaced tools.
type Guard interface {
	// Replaced are the run turn's tools, or modes of them, that another tool
	// replaces (harness.Info.Replacements): a call of one is refused, and its
	// refusal names the replacement. None for a turn without the tool server.
	Replaced(session, turn string) []harness.Replacement
}

// SetGuard sets the Guard. Call it before serving.
func (g *Gateway) SetGuard(gd Guard) { g.guard = gd }

// RefusedPrefix marks a refused tool call's name in the reply the agent gets.
const RefusedPrefix = "AgentBusRefused_"

// refusedCallText is what the model reads in place of the output of a refused
// call the gateway no longer remembers, as after a restart.
const refusedCallText = "Refused by the AgentBus gateway. The call did not run."

// replacedText is what the model reads in place of a call a replacement
// refused: what is replaced (the tool, or the tool in its mode only, so the
// model knows the tool itself still works) and the harness's own words for
// what to do instead.
func replacedText(r harness.Replacement) string {
	what := r.Tool
	if !r.Whole() {
		what += " with " + r.Field + "=" + r.Value
	}
	return "Refused by the AgentBus gateway: " + what + " is replaced by " + r.By + " here. " + r.Why + " The call did not run."
}

// replacedCall is the replacement that takes a call of the tool name with any
// of inputs: a whole tool by its name, a mode when an input's field holds the
// mode's value, compared as JSON values (jsonEqual). A mode whose Value is no
// JSON takes no call; the harness's tests refuse such an entry.
//
// The guard reads only the API formats it parses (Anthropic's tool_use and
// OpenAI's call items, decide): a replacement takes a call of
// either alike. A harness whose entries need another format needs that
// format read here first, or its entries take nothing. The input it matched is given back, or the first one for a
// whole tool (nil when there is none).
func replacedCall(rs []harness.Replacement, name string, inputs []json.RawMessage) (harness.Replacement, json.RawMessage, bool) {
	for _, r := range rs {
		if r.Tool != name {
			continue
		}
		if r.Whole() {
			var in json.RawMessage
			if len(inputs) > 0 {
				in = inputs[0]
			}
			return r, in, true
		}
		var want any
		if decodeJSON([]byte(r.Value), &want) != nil {
			continue
		}
		for _, in := range inputs {
			var obj map[string]any
			if decodeJSON(in, &obj) != nil {
				continue
			}
			if v, ok := obj[r.Field]; ok && jsonEqual(v, want) {
				return r, in, true
			}
		}
	}
	return harness.Replacement{}, nil, false
}

// jsonEqual compares two values decoded with decodeJSON as JSON values:
// numbers by their value, so 3, 3.0 and 3e0 are one number, and objects and
// arrays member by member.
func jsonEqual(a, b any) bool {
	switch x := a.(type) {
	case json.Number:
		y, ok := b.(json.Number)
		if !ok {
			return false
		}
		rx, okx := new(big.Rat).SetString(x.String())
		ry, oky := new(big.Rat).SetString(y.String())
		return okx && oky && rx.Cmp(ry) == 0
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !jsonEqual(x[i], y[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			w, ok := y[k]
			if !ok || !jsonEqual(v, w) {
				return false
			}
		}
		return true
	}
	return a == b
}

// refusals remembers the refusal text for each refused call id, for fixHistory
// to put in place of the call's output. A call it does not know, as after a
// restart, gets a generic refusal.
type refusals struct {
	mu sync.Mutex
	m  map[string]string
}

// maxRefusals bounds the memory; past it the oldest names are forgotten.
const maxRefusals = 4096

func (r *refusals) add(id, text string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m == nil || len(r.m) >= maxRefusals {
		r.m = map[string]string{}
	}
	r.m[id] = text
}

// text is the refusal a call id was refused with, or the generic refusal when
// the call is not known.
func (r *refusals) text(id string) string {
	r.mu.Lock()
	t := r.m[id]
	r.mu.Unlock()
	if t == "" {
		return refusedCallText
	}
	return t
}

// decodeJSON reads b keeping numbers as written.
func decodeJSON(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	return d.Decode(v)
}

// encodeJSON writes v without escaping <, > and &.
func encodeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	e := json.NewEncoder(&buf)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// fixHistory puts back the real name of every refused call in a request and
// replaces its output with the refusal. ok is false when nothing changed.
//
// Only the refused calls and their outputs change. Every other byte of the
// request stays as the agent sent it: the system prompt, the tools and every
// other message, and the order of the keys inside a changed block. Replay
// names a turn's main thread by its system prompt's bytes and compares a
// fresh request's items with the history's byte for byte, and the vendor
// caches the request's prefix by its bytes. Decoding the whole request and
// encoding it again sorted every object's keys, so after one refusal the rest
// of the turn read as another thread (#247, 2026-12-06).
func (g *Gateway) fixHistory(vendor string, raw []byte) ([]byte, bool) {
	if !bytes.Contains(raw, []byte(RefusedPrefix)) {
		return raw, false
	}
	// The list of the conversation, the keys of a call's id and of its
	// output's, and how each block of it is reached: Anthropic's are the
	// content blocks of each message, OpenAI's the input items themselves.
	var list, idKey, outputIDKey string
	var isCall, isOutput func(typ string) bool
	var setOutput func(fs []body.Field, text json.RawMessage) []body.Field
	switch vendor {
	case "anthropic":
		list, idKey, outputIDKey = "messages", "id", "tool_use_id"
		isCall = func(t string) bool { return t == "tool_use" }
		isOutput = func(t string) bool { return t == "tool_result" }
		setOutput = func(fs []body.Field, text json.RawMessage) []body.Field {
			return setField(setField(fs, "content", text), "is_error", json.RawMessage("true"))
		}
	case "openai":
		list, idKey, outputIDKey = "input", "call_id", "call_id"
		isCall = func(t string) bool { return isCallItem(t) }
		isOutput = func(t string) bool { return strings.HasSuffix(t, "_call_output") }
		setOutput = func(fs []body.Field, text json.RawMessage) []body.Field {
			// A plain string: codex sent a list of parts, and the API
			// took the string every time (2026-11-08).
			return setField(fs, "output", text)
		}
	default:
		return raw, false
	}
	top, err := body.Fields(raw)
	if err != nil {
		return raw, false
	}
	at := slices.IndexFunc(top, func(f body.Field) bool { return f.Key == list })
	if at < 0 {
		return raw, false
	}
	// blocks edits every block of the conversation, keeping the bytes of
	// each one edit leaves as it is.
	blocks := func(edit func([]body.Field) ([]body.Field, bool)) {
		block := func(b json.RawMessage) (json.RawMessage, bool) { return editObject(b, edit) }
		if vendor == "anthropic" {
			top[at].Value, _ = editArray(top[at].Value, func(msg json.RawMessage) (json.RawMessage, bool) {
				return editObject(msg, func(fs []body.Field) ([]body.Field, bool) {
					i := slices.IndexFunc(fs, func(f body.Field) bool { return f.Key == "content" })
					if i < 0 {
						return fs, false
					}
					content, ok := editArray(fs[i].Value, block)
					fs[i].Value = content
					return fs, ok
				})
			})
		} else {
			top[at].Value, _ = editArray(top[at].Value, block)
		}
	}
	ids := map[string]bool{}
	blocks(func(fs []body.Field) ([]body.Field, bool) {
		if !isCall(stringField(fs, "type")) {
			return fs, false
		}
		real, ok := strings.CutPrefix(stringField(fs, "name"), RefusedPrefix)
		if !ok {
			return fs, false
		}
		if id := stringField(fs, idKey); id != "" {
			ids[id] = true
		}
		return setField(fs, "name", jsonText(real)), true
	})
	if len(ids) == 0 {
		return raw, false
	}
	blocks(func(fs []body.Field) ([]body.Field, bool) {
		id := stringField(fs, outputIDKey)
		if !isOutput(stringField(fs, "type")) || !ids[id] {
			return fs, false
		}
		return setOutput(fs, jsonText(g.refused.text(id))), true
	})
	return body.Object(top), true
}

// editObject edits the JSON object raw field by field. ok is false, and raw
// is given back as it is, when edit changed nothing or raw is no object.
func editObject(raw json.RawMessage, edit func([]body.Field) ([]body.Field, bool)) (json.RawMessage, bool) {
	fs, err := body.Fields(raw)
	if err != nil {
		return raw, false
	}
	fs, ok := edit(fs)
	if !ok {
		return raw, false
	}
	return body.Object(fs), true
}

// editArray edits each element of the JSON array raw, keeping the bytes of
// every element edit leaves as it is. ok is false, and raw is given back as
// it is, when edit changed none or raw is no array.
func editArray(raw json.RawMessage, edit func(json.RawMessage) (json.RawMessage, bool)) (json.RawMessage, bool) {
	els, ok := body.Elements(raw)
	if !ok {
		return raw, false
	}
	changed := false
	for i, e := range els {
		if out, ok := edit(e); ok {
			els[i], changed = out, true
		}
	}
	if !changed {
		return raw, false
	}
	var b bytes.Buffer
	b.WriteByte('[')
	for i, e := range els {
		if i > 0 {
			b.WriteByte(',')
		}
		b.Write(e)
	}
	b.WriteByte(']')
	return b.Bytes(), true
}

// stringField is the string value of key in fs, "" when it has none.
func stringField(fs []body.Field, key string) string {
	for _, f := range fs {
		if f.Key == key {
			var s string
			if json.Unmarshal(f.Value, &s) == nil {
				return s
			}
			return ""
		}
	}
	return ""
}

// setField sets key to v in place, or adds it last when fs has no key.
func setField(fs []body.Field, key string, v json.RawMessage) []body.Field {
	for i, f := range fs {
		if f.Key == key {
			fs[i].Value = v
			return fs
		}
	}
	return append(fs, body.Field{Key: key, Value: v})
}

func isCallItem(t any) bool {
	return t == "custom_tool_call" || t == "function_call" || t == "local_shell_call"
}

// guardBody is a reply as the agent gets it: every refused call renamed.
type guardBody struct {
	g        *Gateway
	ex       *exchange
	vendor   string
	replaced []harness.Replacement // the turn's replaced tools
	src      io.ReadCloser
	br       *bufio.Reader
	end      func(error)
	ended    sync.Once

	sniffed bool
	out     bytes.Buffer
	err     error

	held    [][]byte
	open    map[string]*openCall // by Anthropic block index or OpenAI item id
	refused map[string]string    // the same keys, refused: the refusal's text

	// retained is what held and open together hold now: the bytes of the
	// frames waiting to pass and the tool input built from their deltas. It
	// is bounded by maxRetained, so a block that opens and never closes
	// fails its one call instead of growing for the stream's whole life.
	retained int
}

type openCall struct {
	name, id string
	input    strings.Builder // Anthropic: the partial JSON so far
	start    json.RawMessage // Anthropic: the input content_block_start carried
}

// guardReply wraps src. end runs once, when the guard has read the whole
// reply or the reply is closed: every tool.refused is emitted by then. It is
// handed the guard's terminal error: io.EOF for a reply delivered whole,
// errTooLarge when the guard stopped it for its size, or the read error.
func (g *Gateway) guardReply(ex *exchange, src io.ReadCloser, end func(error)) io.ReadCloser {
	return &guardBody{g: g, ex: ex, vendor: g.adapter.Vendor(), replaced: ex.replaced, src: src, end: end,
		br: bufio.NewReaderSize(src, 64<<10), open: map[string]*openCall{}, refused: map[string]string{}}
}

func (b *guardBody) Close() error {
	err := b.src.Close()
	b.finished()
	return err
}

// finished reports the guard's terminal error to its caller once: io.EOF for
// a reply it delivered whole, errTooLarge when it stopped the reply for its
// size (a frame past maxFrame, or retained data past maxRetained), or the
// read error that ended it. The outcome travels with the callback so the
// recorder does not take a reply the guard aborted for one the agent got.
func (b *guardBody) finished() {
	if b.end != nil {
		b.ended.Do(func() { b.end(b.err) })
	}
}

func (b *guardBody) Read(p []byte) (int, error) {
	for b.out.Len() == 0 && b.err == nil {
		b.step()
	}
	if b.err != nil {
		b.finished()
	}
	if b.out.Len() > 0 {
		return b.out.Read(p)
	}
	return 0, b.err
}

// step reads one SSE frame, or the whole of an unstreamed reply. A refused call
// is renamed as it passes.
func (b *guardBody) step() {
	if !b.sniffed {
		b.sniffed = true
		// A JSON object is an unstreamed reply; anything else is a stream.
		// codex's replies can come without a Content-Type (2026-11-05).
		// Byte by byte: a stream may send a short first frame and then
		// wait, so Peek never asks for more than the next byte.
		if b.firstByte() == '{' {
			all, err := readBounded(b.br, maxDecoded)
			if err == errTooLarge {
				// A body cut at the bound is not a reply. Parsing the partial
				// JSON could rename half a call, and handing the bytes to the
				// agent would give it a truncated reply it cannot use, so end
				// the call here with the size error like a cut frame.
				b.err = err
				return
			}
			b.out.Write(b.rewriteJSON(all))
			b.err = err
			if b.err == nil {
				b.err = io.EOF
			}
			return
		}
	}
	frame, err := readFrame(b.br)
	if err == errTooLarge {
		// A frame cut at the bound is not a reply: it is neither forwarded nor
		// parsed. The call ends here with the size error instead.
		b.err = err
		return
	}
	if len(frame) > 0 {
		b.frame(frame)
		if b.err != nil {
			// The frame ended the call for its size. A read error or EOF that
			// came with it must not turn that into a clean end.
			return
		}
	}
	if err != nil {
		b.flush()
		b.err = err
	}
}

// firstByte is the reply's first byte that is not white space, or 0.
func (b *guardBody) firstByte() byte {
	for n := 1; ; n++ {
		p, _ := b.br.Peek(n)
		if len(p) < n {
			return 0
		}
		if c := p[n-1]; c != ' ' && c != '\t' && c != '\r' && c != '\n' {
			return c
		}
	}
}

// maxFrame bounds one SSE frame, at the same 64 MiB the adapters' stream
// scanners allow a line: a vendor line that never ends is cut at the bound
// instead of growing in memory for as long as the stream lasts (443).
const maxFrame = maxDecoded

// maxRetained bounds what the guard keeps of one reply: the frames it holds
// while a tool call is open, and the tool input it builds from their deltas.
// Each frame is bounded by maxFrame, but a block that opens and never closes
// would hold every frame after it, and grow with the stream's whole life
// (443). Past the bound the call fails and the held data is dropped.
const maxRetained = maxDecoded

// readFrame reads one SSE frame, up to and including its blank line. A frame
// past maxFrame is cut at the bound and returns errTooLarge.
func readFrame(br *bufio.Reader) ([]byte, error) {
	var f []byte
	start := 0 // where the current physical line begins in f
	for {
		line, err := br.ReadSlice('\n')
		f = append(f, line...)
		if len(f) > maxFrame {
			return f[:maxFrame], errTooLarge
		}
		if err == bufio.ErrBufferFull {
			// The line is longer than the buffer and has no newline yet.
			continue
		}
		if err != nil {
			return f, err
		}
		// Blankness is a property of the whole physical line, not of the last
		// chunk: a line whose content fills the buffer exactly ends in a chunk
		// that holds only its line feed.
		if len(bytes.TrimRight(f[start:], "\r\n")) == 0 {
			return f, nil
		}
		start = len(f)
	}
}

// frameData is the JSON of a frame's data lines, and the frame's event name.
func frameData(f []byte) (data []byte, ev string) {
	for _, line := range bytes.Split(f, []byte("\n")) {
		line = bytes.TrimRight(line, "\r")
		if d, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if data != nil {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimPrefix(d, []byte(" "))...)
		} else if e, ok := bytes.CutPrefix(line, []byte("event:")); ok {
			ev = string(bytes.TrimSpace(e))
		}
	}
	return data, ev
}

func (b *guardBody) frame(f []byte) {
	data, _ := frameData(f)
	var d map[string]any
	_ = decodeJSON(data, &d) // a frame that is not JSON, such as [DONE], has no type
	typ, _ := d["type"].(string)
	if b.vendor == "anthropic" {
		idx := string(jsonText(d["index"]))
		switch typ {
		case "content_block_start":
			if cb, _ := d["content_block"].(map[string]any); cb["type"] == "tool_use" {
				name, _ := cb["name"].(string)
				id, _ := cb["id"].(string)
				oc := &openCall{name: name, id: id}
				if v, ok := cb["input"]; ok {
					oc.start = jsonText(v)
				}
				b.open[idx] = oc
			}
		case "content_block_delta":
			if c := b.open[idx]; c != nil {
				dl, _ := d["delta"].(map[string]any)
				s, _ := dl["partial_json"].(string)
				if !b.retain(len(s)) {
					return
				}
				c.input.WriteString(s)
			}
		case "content_block_stop":
			if c := b.open[idx]; c != nil {
				b.retained -= c.input.Len()
				delete(b.open, idx)
				b.decide(idx, c.id, c.name, c.inputs())
			}
		}
	} else {
		switch typ {
		case "response.output_item.added":
			if it, _ := d["item"].(map[string]any); isCallItem(it["type"]) {
				id, _ := it["id"].(string)
				b.open[id] = &openCall{}
			}
		case "response.output_item.done":
			it, _ := d["item"].(map[string]any)
			id, _ := it["id"].(string)
			if b.open[id] != nil {
				delete(b.open, id)
				callID, _ := it["call_id"].(string)
				name, _ := it["name"].(string)
				b.decide(id, callID, name, []json.RawMessage{inputOf(it)})
			}
		}
	}
	if len(b.open) > 0 || len(b.held) > 0 {
		if !b.retain(len(f)) {
			return
		}
		b.held = append(b.held, f)
		if len(b.open) == 0 {
			b.flush()
		}
		return
	}
	b.pass(f)
}

// retain counts n more bytes of the reply the guard is holding, and answers
// false when they pass maxRetained: the call ends with errTooLarge and every
// held frame and open tool input is dropped, so a block that never closes
// fails one call instead of growing until the gateway dies (443).
func (b *guardBody) retain(n int) bool {
	b.retained += n
	if b.retained <= maxRetained {
		return true
	}
	b.held = nil
	b.open = map[string]*openCall{}
	b.retained = 0
	b.err = errTooLarge
	return false
}

// inputOf is an OpenAI call item's input, as JSON, for the event.
func inputOf(it map[string]any) json.RawMessage {
	for _, k := range []string{"input", "arguments", "action"} {
		if v, ok := it[k]; ok {
			if s, ok := v.(string); ok && k == "arguments" {
				return json.RawMessage(s)
			}
			return jsonText(v)
		}
	}
	return nil
}

func jsonText(v any) []byte {
	b, _ := encodeJSON(v)
	return b
}

// inputs are the inputs a finished streamed tool_use may be acting on: the one
// built from its input_json_delta frames and the one its content_block_start
// carried. A client may run either, so both are read. An empty or non-object
// input is left out.
func (c *openCall) inputs() []json.RawMessage {
	var out []json.RawMessage
	for _, in := range []json.RawMessage{json.RawMessage(c.input.String()), c.start} {
		var v map[string]any
		if len(bytes.TrimSpace(in)) > 0 && decodeJSON(in, &v) == nil && v != nil {
			out = append(out, in)
		}
	}
	return out
}

// decide refuses a finished call of a tool the turn's harness has replaced, or
// of one in a replaced mode, whichever of its inputs names it.
func (b *guardBody) decide(key, callID, name string, inputs []json.RawMessage) {
	if r, in, ok := replacedCall(b.replaced, name, inputs); ok {
		b.refuse(key, callID, name, in, r.Rule(), replacedText(r))
	}
}

// refuse renames a call so the agent cannot run it and tells the model text in
// place of its output. rule names the replacement (for the event); text is kept
// so fixHistory and a local_shell_call's rewrite both use it.
func (b *guardBody) refuse(key, callID, name string, input json.RawMessage, rule, text string) {
	b.refused[key] = text
	if callID != "" {
		b.g.refused.add(callID, text)
	}
	in := input
	if !json.Valid(in) {
		in = nil
	}
	b.g.emit(b.ex, []event.Event{{Kind: event.ToolRefused, ToolID: callID, ToolName: name,
		ToolInput: in, Rule: rule, Text: text}})
}

// flush hands on every held frame, renamed where refused.
func (b *guardBody) flush() {
	for _, f := range b.held {
		b.retained -= len(f)
		b.pass(f)
	}
	b.held = nil
}

// pass writes a frame, renamed when it names a refused call.
func (b *guardBody) pass(f []byte) {
	if len(b.refused) > 0 {
		f = b.rename(f)
	}
	b.out.Write(f)
}

func (b *guardBody) rename(f []byte) []byte {
	data, ev := frameData(f)
	var d map[string]any
	if decodeJSON(data, &d) != nil {
		return f
	}
	changed := false
	ren := func(it map[string]any, key string) {
		if text, ok := b.refused[key]; ok && refuseItem(it, text) {
			changed = true
		}
	}
	item := func(v any) {
		if it, ok := v.(map[string]any); ok {
			id, _ := it["id"].(string)
			ren(it, id)
		}
	}
	switch d["type"] {
	case "content_block_start":
		if cb, ok := d["content_block"].(map[string]any); ok {
			ren(cb, string(jsonText(d["index"])))
		}
	case "response.output_item.added", "response.output_item.done":
		item(d["item"])
	case "response.completed", "response.incomplete", "response.done", "response.failed":
		resp, _ := d["response"].(map[string]any)
		outs, _ := resp["output"].([]any)
		for _, o := range outs {
			item(o)
		}
	}
	if !changed {
		return f
	}
	j, err := encodeJSON(d)
	if err != nil {
		return f
	}
	var s bytes.Buffer
	if ev != "" {
		s.WriteString("event: " + ev + "\n")
	}
	s.WriteString("data: ")
	s.Write(j)
	s.WriteString("\n\n")
	return s.Bytes()
}

// refuseItem makes a refused call one the agent cannot run as written, and
// says whether it changed it. A named call is renamed. A local_shell_call has
// no name, so its command becomes one that prints the refusal and fails.
func refuseItem(it map[string]any, text string) bool {
	if name, ok := it["name"].(string); ok {
		if strings.HasPrefix(name, RefusedPrefix) {
			return false
		}
		it["name"] = RefusedPrefix + name
		return true
	}
	if a, ok := it["action"].(map[string]any); ok && it["type"] == "local_shell_call" {
		// A local_shell_call has no name, so it becomes a command that prints the
		// refusal and fails.
		a["command"] = []any{"sh", "-c", `printf '%s\n' "$1" >&2; exit 1`, "sh", text}
		return true
	}
	return false
}

// jsonCalls returns the vendor's reply items that are tool calls, by vendor.
func (b *guardBody) jsonCalls(all []byte) (m map[string]any, items []map[string]any, ids []string) {
	if decodeJSON(all, &m) != nil {
		return nil, nil, nil
	}
	key := "output"
	if b.vendor == "anthropic" {
		key = "content"
	}
	list, _ := m[key].([]any)
	for _, v := range list {
		it, ok := v.(map[string]any)
		if !ok {
			continue
		}
		var callID string
		switch {
		case b.vendor == "anthropic" && it["type"] == "tool_use":
			callID, _ = it["id"].(string)
		case b.vendor == "openai" && isCallItem(it["type"]):
			callID, _ = it["call_id"].(string)
		default:
			continue
		}
		items = append(items, it)
		ids = append(ids, callID)
	}
	return m, items, ids
}

// rewriteJSON decides each call of an unstreamed reply, then returns the reply
// with every refused call renamed. Unchanged when nothing is refused.
func (b *guardBody) rewriteJSON(all []byte) []byte {
	m, items, ids := b.jsonCalls(all)
	if m == nil {
		return all
	}
	for i, it := range items {
		name, _ := it["name"].(string)
		var input json.RawMessage
		if b.vendor == "anthropic" {
			input = jsonText(it["input"])
		} else {
			input = inputOf(it)
		}
		b.decide(ids[i], ids[i], name, []json.RawMessage{input})
	}
	changed := false
	for i, it := range items {
		if text, ok := b.refused[ids[i]]; ok && refuseItem(it, text) {
			changed = true
		}
	}
	if !changed {
		return all
	}
	out, err := encodeJSON(m)
	if err != nil {
		return all
	}
	return out
}
