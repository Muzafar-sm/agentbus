// Package redact hides credentials in text. It is the one redactor of the
// module, and it imports nothing of the module, so every package may use it.
//
// It knows a credential in two ways.
//
// By its value (known.go): every credential this process handled -- a header a
// gateway sent or got, a token or key a turn was given -- is remembered, in
// memory only, and hidden in the vendor and tool text it records: events and
// kept request and reply bodies, and its run logs and what a runner sends
// control. A file a turn writes is the person's own and is not changed. JSON is
// matched on its decoded strings, and any text also with its JSON escapes
// decoded (escapes.go), as it may be JSON or hold some. An exact value never
// matches ordinary text, so this is safe in the conversation too. In String,
// exact values and the guesses by look are matched on the same text and
// replaced together.
//
// By its look (String): a table of the prefixes vendors and AgentBus give
// their keys and tokens (Shapes), and the places a secret sits -- after a name
// that says it is one (api_key: ..., X-Api-Key: ..., password=...), after a
// flag that does, after Bearer or Basic, in a URL's password. After a name or
// a flag, the rest of the text is hidden, whatever its shape. A guess can
// change ordinary text, so the store runs it on the fields that say why
// something ended, never on the conversation. A run of letters and digits with
// neither a known prefix nor a place is left alone, so ids, hashes, commit
// ids, blockchain addresses and transaction signatures pass unchanged, in
// error text too.
package redact

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// Marker replaces a credential. Fixed wording: the rest of the text stays as
// it was.
const Marker = "[hidden]"

// A Shape is one kind of credential, known by how it looks.
type Shape struct {
	Name string // what it is, such as an Anthropic key
	re   *regexp.Regexp
	// glued is set on a shape whose own match can glue onto another of
	// its own kind with no separator: FindAllStringIndex only starts
	// looking for its next match after the last one it kept, so a real
	// credential right after a lookalike can have its own prefix eaten by
	// the lookalike's match and never be found at all. Set true only on a
	// shape with no \b at either end (see the comment on those rows
	// below); it costs the shape's matching one scan per start position
	// instead of one scan total, so it stays off the common case.
	glued bool
}

// ownShape is AgentBus's own credentials by their prefix (the Shapes row
// below). Known hides it too (match.go), so every process hides every
// AgentBus credential in everything it records, one it never handled
// included: an API key a Direct agent made reaches a runner's record inside
// the agent's tool output, and only control knew its value (found in
// review, 2026-12-09).
var ownShape = regexp.MustCompile(`\bab[eoqrstmp]_[A-Za-z0-9._-]{16,}`)

// mayHoldOwn says s may hold an ownShape: the start of one's prefix is in it.
// Every text passes here and few hold one, and this look costs far less than
// the expression.
func mayHoldOwn(s string) bool {
	for {
		i := strings.Index(s, "ab")
		if i < 0 || i+4 > len(s) {
			return false
		}
		if s[i+3] == '_' {
			return true
		}
		s = s[i+1:]
	}
}

// Shapes are the kinds of credential known by their look. Per-vendor facts
// live here as data, one row each; nothing else in the module branches on a
// vendor to hide a key. A row's minimum length is short enough to catch a key
// an error message cut, long enough to leave a word alone (and a cut keeps no
// part-word: Cut). A new row goes with a case in redact_test.go.
var Shapes = []Shape{
	{"an Anthropic key", regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{8,}`), false},
	{"an OpenRouter key", regexp.MustCompile(`\bsk-or-[A-Za-z0-9_-]{8,}`), false},
	// sk-proj-, sk-svcacct-, sk-admin- and the older sk- with no kind.
	{"an OpenAI key", regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`), false},
	{"a Google API key", regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{20,}`), false},
	{"an xAI key", regexp.MustCompile(`\bxai-[A-Za-z0-9_-]{20,}`), false},
	// Personal (ghp_), OAuth (gho_), app (ghs_, ghu_) and refresh (ghr_)
	// tokens, and fine-grained personal tokens.
	{"a GitHub token", regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})`), false},
	// A long-term (AKIA) or temporary (ASIA) access key id.
	{"an AWS access key id", regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`), false},
	// Header and claims are base64url JSON objects. "{" then a quote or a
	// space encodes as ey, "{" then a line break or a tab as ew (RFC 7519
	// allows the white space). The signature may be empty (alg none).
	{"a JWT", regexp.MustCompile(`\be[wy][A-Za-z0-9_-]{8,}\.e[wy][A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]*`), false},
	// AgentBus's own: turns (abq_), enrollment (abe_), a runner's turn
	// (abr_), a turn's own (abt_), a turn's stand-in credential (abs_), a
	// listing of models (abm_), and the person's API keys (abp_, every key
	// made since 0.6.15). A key that was an older install's main token has
	// no prefix: 64 hex digits look like a SHA-256, so only its value finds
	// it (known.go), on a start that reads it from the token file.
	{"an AgentBus token", ownShape, false},
	// Personal (glpat-), deploy (gldt-), runner (glrt-) and pipeline
	// trigger (glptt-) tokens.
	{"a GitLab token", regexp.MustCompile(`\bgl(?:pat|dt|rt|ptt)-[A-Za-z0-9_-]{20,}`), false},
	// hf_hub_download and npm_config_cache have an _ inside the run.
	{"a Hugging Face token", regexp.MustCompile(`\bhf_[A-Za-z0-9]{30,}`), false},
	{"an npm token", regexp.MustCompile(`\bnpm_[A-Za-z0-9]{30,}`), false},
	// Bot, user and other xox?- tokens, and app-level tokens in the form
	// Slack issues them, with a version digit (xapp-1-...): xapp- alone is
	// also Linux Mint's XApp (xapp-sn-watcher, xapp-gtk3-module).
	{"a Slack token", regexp.MustCompile(`\b(?:xox[abeoprs]-|xapp-[0-9]-)[A-Za-z0-9-]{10,}`), false},
	// Secret (sk_) and restricted (rk_) keys, live and test.
	{"a Stripe key", regexp.MustCompile(`\b(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}`), false},
	// These four rows have no \b at either end (found in review, 2026-12-14):
	// each one's own literal prefix (pypi-, dckr_pat_, do[opr]_v1_, SG.) is
	// distinctive enough on its own, and \b failed between two word
	// characters, leaking the credential whole when an error glued a word
	// straight onto either end with no space (a prefix with no separator
	// before it, or a suffix such as ..._rejected after).
	//
	// From twine upload / uv publish stderr. Its macaroon body is base64,
	// which an ordinary hyphenated name such as pypi-release-candidate is
	// not: a required upper-case run tells the two apart, without
	// narrowing the length a vendor's own cut leaves.
	// Not glued: its quantifier is open-ended, so one greedy match already
	// swallows a lookalike glued right before a real token into itself,
	// rather than stopping short of it; the overlap scan buys nothing
	// here and costs quadratic work on long input (found in review,
	// 2026-12-14, round 4).
	{"a PyPI API token", regexp.MustCompile(`pypi-[A-Za-z0-9_-]*[A-Z][A-Za-z0-9_-]{19,}`), false},
	// From docker login / docker push stderr. Not glued, same reasoning.
	{"a Docker Hub personal access token", regexp.MustCompile(`dckr_pat_[A-Za-z0-9_-]{16,}`), false},
	// A personal (dop_v1_), OAuth access (doo_v1_) or OAuth refresh
	// (dor_v1_) token, each a 64-digit hex value. The fixed count already
	// bounds the match at both ends, so dropping \b does not swallow more.
	{"a DigitalOcean token", regexp.MustCompile(`do[opr]_v1_[0-9a-f]{64}`), true},
	// SG.<22 chars>.<43 chars>, the same reasoning as DigitalOcean above.
	{"a SendGrid API key", regexp.MustCompile(`SG\.[A-Za-z0-9_-]{22}\.[A-Za-z0-9_-]{43}`), true},
	// A PEM private key, from its BEGIN line through its END line, whatever
	// lies between. One cut before its END is hidden to the end of the text;
	// one whose BEGIN was cut, by pemEnds. A CERTIFICATE or PUBLIC KEY block
	// is left whole.
	{"a PEM private key", regexp.MustCompile(`(?s)-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----.*?(?:-----END (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----|\z)`), false},
}

// The rules that know a secret by its place.
var (
	// A name that says its value is a secret, and its separator: key=...,
	// "token": ..., X-Api-Key: ..., api_key:..., or a header's name of two
	// or more words joined by - whose last is a secret word
	// (Ocp-Apim-Subscription-Key:). Names joined by _ are not widened so:
	// they are code's, as foreign_key is. Each word of the list matches at
	// the end of a longer name too, so access_token: and GITHUB_TOKEN= are
	// hidden, and so is unexpected_token:, a cost taken knowingly. The
	// separator, and the value, may start on the next line, as JSON allows. "token" takes no plural:
	// max_tokens=4096 is a count.
	named = regexp.MustCompile(`(?i)((?:api[_-]?keys?|access[_-]?keys?|secret(?:[_-]?key)?s?|private[_-]?keys?|token|passwords?|passwd|passphrases?|authorization|(?:set-)?cookies?|credentials?|\b[a-z0-9]+(?:-[a-z0-9]+)*-(?:key|apikey|token|secret|password|passwd|passphrase|authorization|credential|cookie|signature))\\?["']?\s*[:=]\s*)`)
	// A header line whose name says its value is a secret
	// (SecretName): the value is hidden to the end of the line.
	headerLine = regexp.MustCompile(`(?m)^[ \t]*([A-Za-z0-9][A-Za-z0-9_-]*)[ \t]*:[ \t]*([^\r\n]*)`)
	// A flag that names a secret (bare or prefixed, such as --github-token),
	// and the space or line break after it: --password x, -token "x y".
	// Boolean flags ending in a secret word (such as --skip-password) also
	// hide what follows, a cost taken knowingly as with unexpected_token:
	// above. A flag starts a word: the -api-key of x-api-key is no flag.
	// namedSpans hides what follows it, as it does after a name.
	flag = regexp.MustCompile(`(?i)(?:^|\s)(--?(?:[a-z0-9]+(?:[_-][a-z0-9]+)*[_-])?(?:api[_-]?key|access[_-]?key|secret(?:[_-]?key)?|private[_-]?key|token|password|passwd|passphrase|credential)\s+)\S`)
	// The password in a URL: scheme://user:password@host, as Go's url.Parse
	// splits it: the user runs to the first : and may hold an @ (an e-mail,
	// user@tenant) or be empty (redis://:password@host); the password runs
	// to the last @ before the host. A / ? or # ends the part before the
	// host, so an @ in a path, query or fragment is not taken for it.
	inURL = regexp.MustCompile(`(://[^\s/:?#]*:)[^\s/?#]+@`)
	// The word after Bearer or Basic (with optional surrounding quotes):
	// hidden unless it is an ordinary word (isWord) shorter than 16
	// letters, as in "Basic authentication".
	scheme = regexp.MustCompile(`(?i)\b(bearer|basic)[ \t]+\\?["']?([A-Za-z0-9._~+/=-]{8,})`)
)

// escapeAt is the escape s starts with, one that may write a space, a tab or
// a line break, or "": \n, \r, \t, \f and \v in JSON and in Go's %q,
// \uXXXX in JSON, and %XX in a URL. spaceEscape says which of them really
// write one.
func escapeAt(s string) string {
	switch {
	case len(s) >= 2 && s[0] == '\\' && strings.IndexByte("nrtfv", s[1]) >= 0:
		return s[:2]
	case len(s) >= 6 && s[0] == '\\' && s[1] == 'u' && isHex(s[2]) && isHex(s[3]) && isHex(s[4]) && isHex(s[5]):
		return s[:6]
	case len(s) >= 3 && s[0] == '%' && isHex(s[1]) && isHex(s[2]):
		return s[:3]
	}
	return ""
}

// spaceEscape is the white space the escape e writes, and 0 when it writes
// none. A line break stays one (\n and \r, written as \u000a or %0D too),
// so a rule that reads lines (headerLine) or stops at one (scheme) reads
// what the unquoted text gives it; any other white space is a space. \n,
// \r, \t, \f and \v always write one; for \uXXXX and %XX unicode.IsSpace
// decides, so \u000a, \u00a0 and %0A count and \u201c and %2F do not.
func spaceEscape(e string) byte {
	var c rune
	switch {
	case e == `\n`:
		c = '\n'
	case e == `\r`:
		c = '\r'
	case len(e) == 2:
		c = ' '
	default:
		hex := e[1:] // %XX
		if e[0] == '\\' {
			hex = e[2:] // \uXXXX
		}
		n, _ := strconv.ParseUint(hex, 16, 32)
		c = rune(n)
	}
	switch {
	case c == '\n' || c == '\r':
		return byte(c)
	case unicode.IsSpace(c):
		return ' '
	}
	return 0
}

// readings is the ways a rule reads s, n of them: as it is, and, where s
// holds one, with every escape that writes white space as that white space
// (spaceEscape), made as long as the escape with spaces, so a part found
// there is the same part of s. A key that began a line follows a letter or a
// digit where the line break is written as an escape, and a secret's place
// (after Bearer, a flag, a name) is no place where the space is; the second
// reading finds both, as the same text unquoted does. As it is alone finds a
// key the escape's own letter starts: a backslash, then npm_ or rk_live_.
// Every string of a kept body comes through here, so it is one pass over the
// bytes, and a text with no such escape has one reading and nothing on the
// heap.
func readings(s string) (texts [2]string, n int) {
	texts[0], n = s, 1
	var spaced []byte // s with those escapes written, made at the first one
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' && s[i] != '%' {
			continue
		}
		e := escapeAt(s[i:])
		if e == "" {
			continue
		}
		if c := spaceEscape(e); c != 0 {
			if spaced == nil {
				spaced = []byte(s)
			}
			spaced[i] = c
			for k := i + 1; k < i+len(e); k++ {
				spaced[k] = ' '
			}
		}
		i += len(e) - 1
	}
	if spaced != nil {
		texts[1], n = string(spaced), 2
	}
	return texts, n
}

// String is s with every credential this process handled (Known), each of
// known, and anything that looks like a secret replaced by Marker. Every rule
// is matched on s as it is and the parts are replaced in one pass, so no rule
// hides less because another went first. known are values the caller knows
// are secret; one shorter than 6 bytes is not looked for, as it would hide
// ordinary words. String of its own result is that result.
func String(s string, known ...string) string { return hide(s, rest, nil, known...) }

// hide is String, where rest is the place of what follows a name that says a secret
// comes. values are the parts that are a whole value of JSON.
func hide(s string, rest func(text string, i int) (int, int), values map[[2]int]bool, known ...string) string {
	if s == "" {
		return s
	}
	var sp spans
	Known.replacer().find(s, sp.add)
	if len(known) > 0 {
		nested(s, true, func(text string, add func(i, j int)) {
			for _, k := range known {
				if len(k) < 6 {
					continue
				}
				// Every place, those that overlap too: one JSON's own quote
				// cuts is left out later (placed).
				for off := 0; ; off++ {
					i := strings.Index(text[off:], k)
					if i < 0 {
						break
					}
					off += i
					add(off, off+len(k))
				}
			}
		}, sp.add)
	}
	for _, m := range inURL.FindAllStringSubmatchIndex(s, -1) {
		sp.add(m[3], m[1]-1) // after "://user:", before the "@"
	}
	pemEnds(s, sp.add)
	// The shapes and the rules that know a secret by its place read s every
	// way it reads (readings). inURL does not: white space only ends a URL,
	// so no escape hides one from it.
	texts, n := readings(s)
	for _, text := range texts[:n] {
		for _, loc := range allStarts(scheme, text) {
			m := scheme.FindStringSubmatchIndex(text[loc[0]:loc[1]])
			if m == nil {
				continue
			}
			if w := text[loc[0]+m[4] : loc[0]+m[5]]; isWord(w) && len(w) < 16 {
				continue // "Basic authentication", "Bearer tokens"
			}
			sp.add(loc[0]+m[4], loc[0]+m[5])
		}
		for _, sh := range Shapes {
			if sh.glued {
				for _, m := range allStarts(sh.re, text) {
					sp.add(m[0], m[1])
				}
				continue
			}
			for _, m := range sh.re.FindAllStringIndex(text, -1) {
				sp.add(m[0], m[1])
			}
		}
		// What follows a label, a flag or a header name is hidden as far as
		// rest says: a value may run on over any number of lines.
		namedSpans(named, text, rest, sp.add)
		for _, m := range headerLine.FindAllStringSubmatchIndex(text, -1) {
			if SecretName(text[m[2]:m[3]]) {
				sp.add(rest(text, m[4]))
			}
		}
		namedSpans(flag, text, rest, sp.add)
	}
	return sp.apply(s, values)
}

// allStarts is every place re matches in s, one match per start position,
// even one that starts inside another: FindAllStringIndex only resumes
// looking after the end of the match it kept, so when a shape's own body can
// glue onto another occurrence of its own prefix (found in review,
// 2026-12-14: a lookalike's fixed-width body can run on into a real token's
// own prefix and eat it), the real token right after is never looked for at
// its own start and is missed whole. Overlapping results are safe: spans.add
// merges them into the one Marker that covers both.
func allStarts(re *regexp.Regexp, s string) [][2]int {
	var out [][2]int
	for i := 0; i < len(s); {
		m := re.FindStringIndex(s[i:])
		if m == nil {
			break
		}
		if m[0] == 0 {
			out = append(out, [2]int{i, i + m[1]})
			i++
			continue
		}
		// No match starts anywhere in [i, i+m[0]): the leftmost search
		// from i already ruled those positions out.
		i += m[0]
	}
	return out
}

// rest is the place of the text from i to its end, or nothing when that is
// exactly Marker: hidden already, or when a JSON name's value starts at i and is
// empty (emptyValue).
func rest(s string, i int) (int, int) {
	if i >= len(s) || s[i:] == Marker || emptyValue(s, i) {
		return 0, 0
	}
	return i, len(s)
}

// emptyValue says the text from i is an empty string of compact JSON, the value of
// the quoted name before it, and that the value ends there: {"NAME":"" or ,"NAME":""
// and then a comma or a brace, with no white space. Any other text hides the rest. Such a name gives no secret, so what follows it is told by the other
// names and shapes. A text with a \u escape after it hides the rest all the same: a
// name may be spelled with one, and no name is read through it. AgentBus's own line that signs an agent's home in to claude
// holds such names, and is copied and run (harness.HomeLoginLine).
func emptyValue(s string, i int) bool {
	v, ok := strings.CutPrefix(s[i:], `""`)
	return ok && jsonNameEnd(s[:i]) && (strings.HasPrefix(v, ",") || strings.HasPrefix(v, "}")) && !strings.Contains(v, `\u`)
}

// jsonNameEnd says s ends with a whole name of compact JSON and its colon: a brace
// or a comma, then the name in quotes, of letters, digits, _ and - alone.
func jsonNameEnd(s string) bool {
	s, ok := strings.CutSuffix(s, `":`)
	if !ok {
		return false
	}
	q := strings.LastIndexByte(s, '"')
	if q < 1 || s[q-1] != '{' && s[q-1] != ',' {
		return false
	}
	name := s[q+1:]
	return name != "" && strings.Trim(name, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-") == ""
}

var pemLine = regexp.MustCompile(`-----(BEGIN|END) ([A-Z0-9 ]+)-----`)

// pemEnds calls add with each private key whose BEGIN was cut: from the end
// of the PEM line before its END line, or the start of the text, through its
// END line. After another private key's END line it starts on that line, so
// the two are one hidden part. One whose BEGIN is there is the Shapes rule's.
func pemEnds(s string, add func(i, j int)) {
	from, private := 0, false // where a cut key would start; was the last PEM line a private BEGIN
	for _, m := range pemLine.FindAllStringSubmatchIndex(s, -1) {
		label := s[m[4]:m[5]]
		isPrivate := strings.HasSuffix(label, "PRIVATE KEY") || strings.HasSuffix(label, "PRIVATE KEY BLOCK")
		begin := s[m[2]:m[3]] == "BEGIN"
		if !begin && isPrivate && !private {
			add(from, m[1])
		}
		from, private = m[1], begin && isPrivate
		if !begin && isPrivate {
			from = m[0]
		}
	}
}

// isWord says w is an ordinary word: letters only, the first maybe a capital
// and the rest small. A credential mixes cases, or holds a digit or a symbol.
func isWord(w string) bool {
	for i, r := range w {
		if !unicode.IsLetter(r) || (i > 0 && unicode.IsUpper(r)) {
			return false
		}
	}
	return true
}

// namedSpans calls add with the place of what follows each match of re, a
// secret's name and separator or its flag (group 1): the rest of the text (rest),
// whatever its shape. No reading of the value decides where a
// secret ends: it only hides more, and only in error text.
func namedSpans(re *regexp.Regexp, s string, rest func(string, int) (int, int), add func(i, j int)) {
	for _, m := range re.FindAllStringSubmatchIndex(s, -1) {
		add(rest(s, m[3]))
	}
}

// Cut is s cut to at most n bytes, then " (cut)", when it is longer; else s.
// The cut ends at white space, never inside a word, so no part of a key is
// kept: a part would be too short for its shape and would not equal its known
// value.
func Cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	if i := strings.LastIndexFunc(s, unicode.IsSpace); i >= 0 {
		s = s[:i]
	} else {
		s = ""
	}
	return strings.TrimRightFunc(strings.ToValidUTF8(s, ""), unicode.IsSpace) + " (cut)"
}

// CutStart is s, the end of a longer text, with its first word dropped when
// cut says the start was cut inside it: that word may be the end of a key.
func CutStart(s string, cut bool) string {
	if !cut {
		return s
	}
	i := strings.IndexFunc(s, unicode.IsSpace)
	if i < 0 {
		return ""
	}
	return s[i:]
}
