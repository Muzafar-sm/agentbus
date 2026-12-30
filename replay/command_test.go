package replay

import (
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
)

// A prompt that runs a slash command or a skill ("/hello world"): Claude Code
// 2.1.352 sends no text block that is the prompt. In its place, one block
// names the command and its arguments, and the next holds the command's own
// text with the arguments filled in. Seen 2026-12-18 against a local
// listener, for a command in .claude/commands, one in a subfolder
// (/team:review) and a skill (/greet):
//
//	[user: context, the command's block, the command's text] [system] ...
//
// The arguments block is left out when there are none ("/hello"). Synthetic,
// in that exact shape.

const (
	helloBlock = "<command-message>hello</command-message>\n<command-name>/hello</command-name>\n<command-args>world</command-args>\n"
	helloText  = "Say hello to world.\n"
)

// commandRequest is a request in that layout, the command's block cmd and its
// text, then the system message, then rest.
func commandRequest(cmd, text, system string, rest ...string) string {
	msgs := []string{`{"role":"user","content":[` + reminder + `,{"type":"text","text":` + jsonQuote(cmd) +
		`},{"type":"text","text":` + jsonQuote(text) + `}]}`, system}
	msgs = append(msgs, rest...)
	return `{"model":"claude-x","messages":[` + strings.Join(msgs, ",") + `],` + top +
		`,"safeguards":[{"type":"s","classifier_context":{"v":1,"classifier_facts":[]}}],"stream":true}`
}

// The command's block is the prompt's own: a request in that layout is the
// main thread's, in the fresh layout, for its own prompt only. Each block is
// one 2.1.352 sent for its prompt.
func TestCommandBlockIsThePrompt(t *testing.T) {
	block := func(name, args string) string {
		b := "<command-message>" + name + "</command-message>\n<command-name>/" + name + "</command-name>\n"
		if args != "" {
			b += "<command-args>" + args + "</command-args>\n"
		}
		return b
	}
	plain := block("plain", "")
	for _, c := range []struct {
		name, cmd, prompt string
		want              bool
	}{
		{"with arguments", helloBlock, "/hello world", true},
		{"spaces and a tab around the arguments", helloBlock, "/hello\t  world  ", true},
		{"a line break after the name", helloBlock, "/hello\nworld", true},
		{"arguments with markup, quotes and a line break", block("hello", "a <b> & \"c\" 'd'\nline two"), "/hello a <b> & \"c\" 'd'\nline two", true},
		{"no arguments", plain, "/plain", true},
		{"a command in a subfolder", block("team:review", "the PR"), "/team:review the PR", true},
		{"a plugin's command", block("myplug:phello", "friend"), "/myplug:phello friend", true},
		{"other arguments", helloBlock, "/hello there", false},
		{"no arguments in the prompt", helloBlock, "/hello", false},
		{"arguments the block does not have", plain, "/plain more", false},
		{"another command", helloBlock, "/bye world", false},
		{"the prompt without its slash", helloBlock, "hello world", false},
	} {
		req := commandRequest(c.cmd, helloText, `{"role":"system","content":"`+sys2+`"}`)
		in, ok := claude{}.split([]byte(req))
		if !ok {
			t.Fatalf("%s: the request does not parse", c.name)
		}
		got := claude{}.parts(in, c.prompt)
		if got.prompted != c.want || got.main != c.want || got.fresh != c.want {
			t.Errorf("%s: prompted %v, main %v, fresh %v; want all %v", c.name, got.prompted, got.main, got.fresh, c.want)
		}
		person := mustElements(t, field([]byte(req), "messages"))[0]
		if is := (claude{}).isPrompt(person, c.prompt); is != c.want {
			t.Errorf("%s: isPrompt %v, want %v", c.name, is, c.want)
		}
	}
}

// A prompt that starts with a slash but names no command Claude Code knows
// is sent as it is (2.1.352: "/tmp/x.txt has a bug", "/nosuch arg"), and is
// read as before, as is a slash with no name after it.
func TestSlashPromptThatIsNoCommand(t *testing.T) {
	for _, prompt := range []string{"/tmp/x.txt has a bug", "/nosuch arg", "/", "/ arg"} {
		in, ok := claude{}.split([]byte(t2First(prompt)))
		if !ok {
			t.Fatalf("%q: the request does not parse", prompt)
		}
		if req := (claude{}).parts(in, prompt); !req.prompted || !req.main || !req.fresh {
			t.Errorf("%q: prompted %v, main %v, fresh %v; want all true", prompt, req.prompted, req.main, req.fresh)
		}
	}
}

// A space, tab or line break before the slash runs no command: Claude Code
// 2.1.352 sends such a prompt as typed (" /hello world", 2026-12-20, passed
// as the harness passes it). The request with the prompt as typed is the
// turn's, and one with the block of /hello world, as a hook's `claude -p
// "/hello world"` sends, is not.
func TestSpaceBeforeTheSlashRunsNoCommand(t *testing.T) {
	for _, prompt := range []string{" /hello world", "\t/hello world", "\n/hello world"} {
		typed, ok := claude{}.split([]byte(t2First(prompt)))
		if !ok {
			t.Fatalf("%q: the request does not parse", prompt)
		}
		if req := (claude{}).parts(typed, prompt); !req.prompted || !req.main || !req.fresh {
			t.Errorf("%q sent as typed: prompted %v, main %v, fresh %v; want all true", prompt, req.prompted, req.main, req.fresh)
		}
		cmd := commandRequest(helloBlock, helloText, `{"role":"system","content":"`+sys2+`"}`)
		in, ok := claude{}.split([]byte(cmd))
		if !ok {
			t.Fatalf("%q: the command's request does not parse", prompt)
		}
		if req := (claude{}).parts(in, prompt); req.prompted || req.main || req.fresh {
			t.Errorf("%q, the block of /hello world: prompted %v, main %v, fresh %v; want none", prompt, req.prompted, req.main, req.fresh)
		}
		if person := mustElements(t, field([]byte(cmd), "messages"))[0]; (claude{}).isPrompt(person, prompt) {
			t.Errorf("%q: the block of /hello world is read as the prompt", prompt)
		}
	}
}

// Only a text block after the command's block is the command's text: a
// request whose person's message ends in another kind of block is not in the
// fresh layout, as before.
func TestCommandBlockBeforeAnImageIsNotFresh(t *testing.T) {
	req := `{"model":"claude-x","messages":[{"role":"user","content":[` + reminder + `,{"type":"text","text":` + jsonQuote(helloBlock) +
		`},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"AA=="}}]},{"role":"system","content":"` + sys2 + `"}],` + top + `,"stream":true}`
	in, ok := claude{}.split([]byte(req))
	if !ok {
		t.Fatal("the request does not parse")
	}
	if got := (claude{}).parts(in, "/hello world"); got.fresh {
		t.Error("a command's block followed by an image was read as the fresh layout")
	}
}

// A command whose arguments name a file ("/hello @a.go"): 2.1.352 puts the
// file's read in front, as for any prompt that names a file (mention_test.go),
// and the command's block and text last. It is fresh, and the history goes in
// front of the command's block and text.
func TestCommandThatNamesAFile(t *testing.T) {
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.addCall(t, "t1", "x-1", t1Last, t1Reply, "end_turn")
	src.addTurn("t2", "/hello @a.go", "t1")
	r := New(src)
	cmd := "<command-message>hello</command-message>\n<command-name>/hello</command-name>\n<command-args>@a.go</command-args>\n"
	req := `{"model":"claude-x","messages":[{"role":"user","content":[` + readCall + `]},` +
		`{"role":"user","content":[` + readResult + `,` + reminder + `,{"type":"text","text":` + jsonQuote(cmd) + `},{"type":"text","text":"Say hello to @a.go.\n"}]},` +
		`{"role":"system","content":[{"type":"text","text":"` + sys2 + `","cache_control":` + bp1h + `}]}],` + top + `,"stream":true}`
	rw := r.Rewrite("s", "t2", []byte(req), allBetas)
	if rw.Refuse != nil || rw.Body == nil {
		t.Fatalf("refused or unchanged: %+v", rw.Events)
	}
	person := `{"role":"user","content":[{"type":"text","text":` + jsonQuote(cmd) + `},{"type":"text","text":"Say hello to @a.go.\n"}]}`
	want := `[` + t1History + `,` + t1ReplyBP + `,` + person + `,` +
		`{"role":"system","content":[{"type":"text","text":"` + cut2 + `","cache_control":` + bp1h + `}]}]`
	if got := field2(t, rw.Body, "messages"); got != want {
		t.Errorf("messages\n got %s\nwant %s", got, want)
	}
}

// A replayed turn whose prompt runs a command: its requests are the main
// thread's, so the history goes in front, then the command's block and the
// command's text, which the model needs: only the context the history
// already holds is left out. Before, every one was refused as "a request
// came before the turn's main thread's first one", and the turn failed.
func TestSpliceWhenThePromptRunsACommand(t *testing.T) {
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.addCall(t, "t1", "x-1", t1Last, t1Reply, "end_turn")
	src.addTurn("t2", "/hello world", "t1")
	r := New(src)

	first := commandRequest(helloBlock, helloText, `{"role":"system","content":[{"type":"text","text":"`+sys2+`","cache_control":`+bp1h+`}]}`)
	rw := r.Rewrite("s", "t2", []byte(first), allBetas)
	if rw.Refuse != nil || rw.Body == nil {
		t.Fatalf("refused or unchanged: %+v", rw.Events)
	}
	person := `{"role":"user","content":[{"type":"text","text":` + jsonQuote(helloBlock) + `},{"type":"text","text":` + jsonQuote(helloText) + `}]}`
	want := `[` + t1History + `,` + t1ReplyBP + `,` + person + `,` +
		`{"role":"system","content":[{"type":"text","text":"` + cut2 + `","cache_control":` + bp1h + `}]}]`
	if got := field2(t, rw.Body, "messages"); got != want {
		t.Errorf("messages\n got %s\nwant %s", got, want)
	}

	// Its tool loop goes on the same way.
	call := `{"role":"assistant","content":[{"type":"tool_use","id":"toolu_2","name":"Bash","input":{},"caller":{"type":"direct"}}]}`
	result := `{"role":"user","content":[{"tool_use_id":"toolu_2","type":"tool_result","content":"x","is_error":false}]}`
	rw = r.Rewrite("s", "t2", []byte(commandRequest(helloBlock, helloText, `{"role":"system","content":"`+sys2+`"}`, call, result)), allBetas)
	if rw.Refuse != nil || rw.Body == nil {
		t.Fatalf("tool loop refused or unchanged: %+v", rw.Events)
	}
	want = `[` + t1History + `,` + t1Reply + `,` + person + `,` +
		`{"role":"system","content":"` + cut2 + `"},` + call + `,` + result + `]`
	if got := field2(t, rw.Body, "messages"); got != want {
		t.Errorf("tool loop messages\n got %s\nwant %s", got, want)
	}
}

// The same turn in Claude Code's reminder layout, which 2.1.352 sent for
// "/hello world" once the API refused a role-system message (2026-12-18,
// against a local listener that answered system_role_misplaced): the
// environment and the context as reminders, then the command's block and its
// text, and no system message. It is fresh too, and keeps the environment.
func TestCommandInTheReminderLayout(t *testing.T) {
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.addCall(t, "t1", "x-1", t1Last, t1Reply, "end_turn")
	src.addTurn("t2", "/hello world", "t1")
	r := New(src)
	env := `{"type":"text","text":"<system-reminder>\n` + sys2 + `\n</system-reminder>"}`
	req := `{"model":"claude-x","messages":[{"role":"user","content":[` + env + `,` + reminder +
		`,{"type":"text","text":` + jsonQuote(helloBlock) + `},{"type":"text","text":` + jsonQuote(helloText) + `}]}],` + top + `,"stream":true}`
	rw := r.Rewrite("s", "t2", []byte(req), allBetas)
	if rw.Refuse != nil || rw.Body == nil {
		t.Fatalf("refused or unchanged: %+v", rw.Events)
	}
	msgs := conversationOf(t, rw.Body, "messages")
	all := strings.Join(msgs, "\n")
	for _, want := range []string{"Noted: kiwi.", "command-args", "Say hello to world.", "env two"} {
		if !strings.Contains(all, want) {
			t.Errorf("the request lacks %q:\n%s", want, all)
		}
	}
	if err := (claude{}).sound(asRaw(msgs)); err != nil {
		t.Fatal(err)
	}
}

// A session's first turn that runs a command is a fresh request, not a
// compaction, and the next turn's history is its call as stored, the
// command's block and text where Claude Code put them. Before, that history
// could not be rebuilt ("in a layout the gateway does not know"), so the
// session went on by Claude Code's own resume instead.
func TestTurnAfterACommandHasItsHistory(t *testing.T) {
	src := newSource()
	src.addTurn("t1", "/hello world", "")
	r := New(src)
	t1 := commandRequest(helloBlock, helloText, `{"role":"system","content":"`+sys1+`"}`)
	for _, e := range r.Rewrite("s", "t1", []byte(t1), allBetas).Events {
		if e.Kind == event.HistoryCompacted {
			t.Fatal("a first turn that runs a command was recorded as compacted")
		}
	}
	src.addCall(t, "t1", "x-1", t1, t1Reply, "end_turn")
	src.addTurn("t2", "which word?", "t1")
	rw := r.Rewrite("s", "t2", []byte(t2First("which word?")), allBetas)
	if rw.Refuse != nil || rw.Body == nil {
		t.Fatalf("refused or unchanged: %+v", rw.Events)
	}
	msgs := mustElements(t, field(rw.Body, "messages"))
	if len(msgs) < 4 || !(claude{}).isPrompt(msgs[0], "/hello world") ||
		!strings.Contains(string(msgs[0]), "Say hello to world.") || role(msgs[1]) != "system" {
		t.Fatalf("turn 1's messages are not the history's first:\n%s", field(rw.Body, "messages"))
	}
	if strings.Contains(string(rw.Body), "compacted its context") {
		t.Error("turn 2's history was built as after a compaction")
	}
}
