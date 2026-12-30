package queue

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/staysup/agentbus/harness"
)

// A command's last reply is its output, the same text its asker's notice quotes:
// whole and as it is when all of it is kept, else after a line that says how much
// was cut and where to read the rest of what is known.
func TestACommandsReplyIsItsOutput(t *testing.T) {
	t.Parallel()
	q := &Queue{reply: func(string, string) (string, error) {
		t.Error("the record holds no reply of a command")
		return "", nil
	}}
	for name, c := range map[string]struct {
		r          Result
		out, first string
	}{
		"whole":   {Result{Output: "one\ntwo\n", OutputBytes: 8}, "one\ntwo\n", ""},
		"cut":     {Result{Output: "end\n", OutputBytes: 90000}, "end\n", "[cut here: the last 4 of 90000 bytes, and no more is kept. GET /api/v0/turns/t_1 has these, and how it ended.]\n"},
		"no text": {Result{Output: "a\x00b\xffc", OutputBytes: 5}, "abc", ""},
		"nothing": {Result{}, "", ""},
	} {
		raw, _ := json.Marshal(c.r)
		if name == "no text" {
			raw = []byte(`{"output":"a\u0000bc","output_bytes":4}`)
		}
		j := Job{Kind: KindTurn, Turn: "t_1", Session: "s_1", State: Finished, Spec: Spec{Harness: harness.Shell, Prompt: "x"}, Result: raw}
		got, err := q.LastReply(j)
		if err != nil || got != c.first+c.out {
			t.Errorf("%s: %q %v", name, got, err)
		}
		if notice := ResultPrompt(j, got, 0, nil); c.out != "" && !strings.Contains(notice, quoteBlock(c.out)) || strings.Contains(notice, "[cut here") {
			t.Errorf("%s, the notice: %s", name, notice)
		}
	}
}
