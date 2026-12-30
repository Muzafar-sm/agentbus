package gateway

// The shell commands of a recorded tool call, for what a turn did (GET
// /api/v0/turns/{id}/diff): read from the record after the call, never to
// decide one.

import (
	"encoding/json"
	"strings"
)

// claudeShellTools are Claude Code's tools that run a shell command, by exact
// name, and the input field that holds it. Bash is the shell tool (2.1.319).
// Monitor runs a command in the background. Monitor's ws input opens a
// WebSocket and has no command, so it gives none. PowerShell is left out: on
// Linux, macOS and WSL, where AgentBus runs, it is opt-in and needs pwsh.
var claudeShellTools = map[string]string{"Bash": "command", "Monitor": "command"}

// commandsOf returns the shell commands of one tool call, by vendor and tool.
// A tool that runs no shell command gives none.
func commandsOf(vendor string, item map[string]any) []string {
	if vendor == "anthropic" {
		name, _ := item["name"].(string)
		field, ok := claudeShellTools[name]
		if !ok {
			return nil
		}
		in, _ := item["input"].(map[string]any)
		if c, ok := in[field].(string); ok {
			return []string{c}
		}
		return nil
	}
	switch item["type"] {
	case "custom_tool_call":
		// codex-cli 0.164.0 runs commands through its custom tool exec, a
		// JavaScript program calling tools.exec_command({cmd: …}).
		if s, ok := item["input"].(string); ok && item["name"] == "exec" {
			return execCommands(s)
		}
	case "function_call":
		// A function tool with a cmd or command argument, such as codex's
		// exec_command or shell, or CommandLine, agy's run_command (gemini).
		s, _ := item["arguments"].(string)
		var args map[string]any
		if decodeJSON([]byte(s), &args) == nil {
			for _, k := range []string{"cmd", "command", "CommandLine"} {
				if c := commandValue(args[k]); c != "" {
					return []string{c}
				}
			}
		}
	case "local_shell_call":
		if a, ok := item["action"].(map[string]any); ok {
			if c := commandValue(a["command"]); c != "" {
				return []string{c}
			}
		}
	}
	return nil
}

// ToolCommands are the shell commands of a stored tool.requested: vendor, tool
// name and input as the record holds them. A tool that runs no shell command gives none.
func ToolCommands(vendor, name string, input json.RawMessage) []string {
	item := map[string]any{"name": name}
	var in any
	if decodeJSON(input, &in) != nil {
		return nil
	}
	if vendor == "anthropic" {
		item["input"] = in
		return commandsOf(vendor, item)
	}
	switch v := in.(type) {
	case string:
		// A custom tool's free text, kept as a JSON string (codex's exec).
		item["type"], item["input"] = "custom_tool_call", v
	case map[string]any:
		item["type"], item["arguments"] = "function_call", string(input)
	default:
		return nil
	}
	return commandsOf(vendor, item)
}

// commandValue is a command given as a string or as a list of words, the
// list joined back into a quoted command line.
func commandValue(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		words := make([]string, 0, len(c))
		for _, w := range c {
			s, _ := w.(string)
			words = append(words, shellQuote(s))
		}
		return strings.Join(words, " ")
	}
	return ""
}

func shellQuote(s string) string {
	if s != "" && !strings.ContainsAny(s, " \t\n'\"\\;&|()<>$`*?[]{}!#~") {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// execCommands reads each cmd of a codex exec script, the JavaScript its exec
// tool runs, such as
//
//	const r = await tools.exec_command({cmd:"git push origin main",workdir:"…"});
//
// (codex-cli 0.164.0, 2026-11-08). It finds every cmd key followed by a
// string literal. A cmd key anywhere counts, not only inside an
// exec_command call, since an object built first and passed later,
// exec_command(o), runs it.
//
// A cmd whose value is not one string literal is known only at run time: a
// variable, an expression such as "git " + "push", or the shorthand {cmd}.
// codex-cli 0.171.0 wrote
//
//	for (const cmd of ["uname -a","date","whoami"]) {
//	  const result = await tools.exec_command({cmd});
//
// (2026-11-23, a live turn). Each such cmd is returned as runTimeCommand.
func execCommands(script string) []string {
	var out []string
	key := false // the last token was a cmd key
	// prev is the last character that was not space or a comment, and
	// prevWord the last word, to tell a regular expression from a division.
	var prev byte
	prevWord := ""
	// open holds the brackets open at i, innermost last: a shorthand cmd is
	// one only inside braces, never in a call's arguments or an array.
	var open []byte
	for i := 0; i < len(script); {
		c := script[i]
		if key && !isJSSpace(c) && !strings.HasPrefix(script[i:], "//") && !strings.HasPrefix(script[i:], "/*") &&
			c != '"' && c != '\'' && c != '`' {
			// The value of a cmd key is not a string literal.
			out = append(out, runTimeCommand)
			key = false
		}
		switch {
		case strings.HasPrefix(script[i:], "//"):
			i = lineEnd(script, i)
		case strings.HasPrefix(script[i:], "/*"):
			if e := strings.Index(script[i+2:], "*/"); e >= 0 {
				i += e + 4
			} else {
				i = len(script)
			}
		case isJSSpace(c):
			i++
		case c == '/' && regexAllowed(prev, prevWord):
			// A regular expression literal, such as /https?:\/\//: its
			// slashes are not a comment, and its text is not code.
			i = regexEnd(script, i)
			prev, prevWord, key = 'r', "", false
		case c == '"' || c == '\'' || c == '`':
			v, end, _ := jsString(script, i)
			i = end
			prev, prevWord = c, ""
			if key {
				out = append(out, v)
				key = false
				// More after the literal, such as + "push": the rest is
				// built at run time.
				if !nextIs(script, i, ',') && !nextIs(script, i, '}') {
					out = append(out, runTimeCommand)
				}
				continue
			}
			// A quoted key: "cmd":
			key = v == "cmd" && nextIs(script, i, ':')
			if key {
				i = skipJS(script, i) + 1
				prev = ':'
			}
		case isIdent(c):
			k := i
			for k < len(script) && isIdent(script[k]) {
				k++
			}
			// The shorthand {cmd} or {…, cmd}: the value of a variable.
			if script[i:k] == "cmd" && len(open) > 0 && open[len(open)-1] == '{' &&
				(prev == '{' || prev == ',') && (nextIs(script, k, ',') || nextIs(script, k, '}')) {
				out = append(out, runTimeCommand)
			}
			prev, prevWord = c, script[i:k]
			key = script[i:k] == "cmd" && nextIs(script, k, ':')
			i = k
			if key {
				i = skipJS(script, i) + 1
				prev = ':'
			}
		default:
			switch c {
			case '{', '[', '(':
				open = append(open, c)
			case '}', ']', ')':
				if len(open) > 0 {
					open = open[:len(open)-1]
				}
			}
			prev, prevWord, key = c, "", false
			i++
		}
	}
	return out
}

// runTimeCommand stands for an exec script's cmd known only at run time.
const runTimeCommand = `$cmd`

func isJSSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

// regexAllowed says whether a / after prev (and the word prevWord) starts a
// regular expression rather than a division.
func regexAllowed(prev byte, prevWord string) bool {
	switch prevWord {
	case "return", "typeof", "case", "do", "else", "in", "of", "new", "delete", "void", "throw", "instanceof", "yield", "await":
		return true
	case "":
	default:
		return false
	}
	return prev == 0 || strings.IndexByte("(,=:[!&|?{};+-*%<>~^", prev) >= 0
}

// regexEnd is the index after the regular expression literal at s[i],
// its flags included.
func regexEnd(s string, i int) int {
	class := false
	for i++; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\\':
			i++
		case c == '[':
			class = true
		case c == ']':
			class = false
		case c == '\n':
			return i
		case c == '/' && !class:
			i++
			for i < len(s) && isIdent(s[i]) {
				i++
			}
			return i
		}
	}
	return i
}

func lineEnd(s string, i int) int {
	if e := strings.IndexByte(s[i:], '\n'); e >= 0 {
		return i + e
	}
	return len(s)
}

// skipJS skips white space and comments from i.
func skipJS(s string, i int) int {
	for i < len(s) {
		switch {
		case s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r':
			i++
		case strings.HasPrefix(s[i:], "//"):
			i = lineEnd(s, i)
		case strings.HasPrefix(s[i:], "/*"):
			if e := strings.Index(s[i+2:], "*/"); e >= 0 {
				i += e + 4
			} else {
				i = len(s)
			}
		default:
			return i
		}
	}
	return i
}

func nextIs(s string, i int, c byte) bool {
	i = skipJS(s, i)
	return i < len(s) && s[i] == c
}

func isIdent(c byte) bool {
	return c == '_' || c == '$' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// jsString reads the JavaScript string literal at s[i], quoted with ', " or
// a backquote, and returns its value and the index after it. A template's
// ${…} parts are kept as written.
func jsString(s string, i int) (string, int, bool) {
	if i >= len(s) || strings.IndexByte("'\"`", s[i]) < 0 {
		return "", i, false
	}
	q := s[i]
	var b strings.Builder
	for k := i + 1; k < len(s); k++ {
		c := s[k]
		switch {
		case c == q:
			return b.String(), k + 1, true
		case c == '\\' && k+1 < len(s):
			k++
			switch s[k] {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case 'x':
				if k+2 < len(s) {
					if r, ok := hexN(s[k+1 : k+3]); ok {
						b.WriteRune(r)
						k += 2
						continue
					}
				}
				b.WriteByte('x')
			case 'u':
				if k+4 < len(s) {
					if r, ok := hexN(s[k+1 : k+5]); ok {
						b.WriteRune(r)
						k += 4
						continue
					}
				}
				b.WriteByte('u')
			case '\n':
			default:
				b.WriteByte(s[k])
			}
		default:
			b.WriteByte(c)
		}
	}
	return "", len(s), false
}

func hexN(s string) (rune, bool) {
	var r rune
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			r = r*16 + rune(c-'0')
		case c >= 'a' && c <= 'f':
			r = r*16 + rune(c-'a'+10)
		case c >= 'A' && c <= 'F':
			r = r*16 + rune(c-'A'+10)
		default:
			return 0, false
		}
	}
	return r, true
}
