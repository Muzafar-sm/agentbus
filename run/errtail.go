package run

// An agent's last error lines, for its turn's run.ended when it exits
// with an error: what it wrote to stderr, bounded, with anything shaped
// like a secret hidden by package redact. Without it the record says only
// "failed", and the reason sits in the runner's own log
// (logs/runs/<session>.log).

import (
	"bytes"
	"strings"
	"unicode"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/redact"
)

// Bounds of an error tail.
const (
	// ErrorTailKept is how much of a child's stderr is held while it runs:
	// its last bytes.
	ErrorTailKept = 8 << 10
	// ErrorTailLines and ErrorTailMax bound what goes on run.ended.
	ErrorTailLines = 20
	ErrorTailMax   = 2 << 10
)

// errorTail is the last lines of b, a child's stderr, as run.ended
// holds them: at most ErrorTailLines lines and ErrorTailMax bytes, the end
// kept, as errorLines cleans them. Empty when b holds no text.
func errorTail(b []byte, cut bool, hide ...string) string {
	lines := errorLines(b, cut, hide...)
	if len(lines) > ErrorTailLines {
		lines = lines[len(lines)-ErrorTailLines:]
	}
	out := strings.Join(lines, "\n")
	if len(out) > ErrorTailMax {
		out = out[len(out)-ErrorTailMax:]
		// Start at a whole line, or at least a whole character.
		if i := strings.IndexByte(out, '\n'); i >= 0 && i < len(out)-1 {
			out = out[i+1:]
		}
		out = strings.ToValidUTF8(out, "")
	}
	return out
}

// tailWith is tail with line, the agent's own error line, as its last one when it
// does not hold it, within ErrorTailMax bytes and ErrorTailLines lines: the start
// goes first. Both are cleaned already.
func tailWith(tail, line string) string {
	if strings.Contains(tail, line) {
		return tail
	}
	return errorTail([]byte(tail+"\n"+line), false)
}

// errorReason is why a child that exited with code failed, for its
// run.ended's error: the line of all of b, its stderr as kept, that
// says so (event.ErrorLine), cleaned as errorLines cleans it, else its exit
// code. Read from all that is kept, not from the tail: a harness can print
// its error and then a list longer than the tail (agy 1.5.9 prints
// "error: invalid model selection ..." and then 22 lines of its models).
// said is whether the agent wrote it.
func errorReason(b []byte, cut bool, code int, hide ...string) (why string, said bool) {
	if l := event.ErrorLine(strings.Join(errorLines(b, cut, hide...), "\n")); l != "" {
		return l, true
	}
	return event.ExitError(code), false
}

// resultReason is the error a harness wrote on its stdout's error end
// (harness.Info.ErrorEnd), for run.ended's error: cleaned as errorLines
// cleans a stderr line, and cut to one line of at most event.ErrorLineMax
// bytes, as event.ErrorLine picks it. "" when it wrote none.
func resultReason(text string, hide ...string) string {
	if text == "" {
		return ""
	}
	return event.ErrorLine(strings.Join(errorLines([]byte(text), false, hide...), "\n"))
}

// errorLines are the non-empty lines of b, a child's stderr, as UTF-8 with
// no control characters but tabs, with each of hide and anything shaped
// like a secret replaced. cut says b lost its start (the buffer kept only
// its last bytes): then its first line is dropped, as it may start inside a
// secret that neither hide nor the shapes would know.
func errorLines(b []byte, cut bool, hide ...string) []string {
	if cut {
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			return nil // one cut line: all of it may be part of a secret
		}
		b = b[i+1:]
	}
	s := strings.ToValidUTF8(string(b), "�")
	s = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return r
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	// Before any cut, on the whole text, so a label and its value on the
	// next line are seen together: every credential this process handled,
	// then what looks like one. Hashes, ids, addresses and signatures stay
	// whole.
	s = redact.String(s, hide...)
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimRight(l, " \t"); l != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

// secretValues are the values of env's variables whose names say they hold
// a secret, such as an API key handed to the agent.
func secretValues(env []string) []string {
	var out []string
	for _, kv := range env {
		name, val, ok := strings.Cut(kv, "=")
		if ok && len(val) >= 6 && redact.SecretName(name) {
			out = append(out, val)
		}
	}
	return out
}
