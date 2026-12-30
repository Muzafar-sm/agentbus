package redact

import (
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

// JSON writes one character in many ways: "<" is also \u003c, a quote is \"
// or \u0022, "/" may be \/, a character past U+FFFF is two \u escapes. Text
// that may hold JSON is therefore looked through as it is and as it reads
// with those escapes decoded, and again for JSON written inside a JSON
// string, whose escapes are escaped too. What is found is hidden in the text
// as it was.

// maxNested is how many times a text's escapes are decoded: JSON inside JSON
// strings that deep is looked through. Each depth is one more reading of the
// text, so a text made of nothing but escapes costs a bounded number of them.
const maxNested = 8

// nested calls add with each place look finds in s, or in s with its JSON
// escapes decoded once, twice, up to maxNested times. A place that takes in
// part of an escape takes in all of it, so JSON a place is cut from is still
// JSON. all says what look finds may hold white space or be known by what
// stands around it: then the whole text is read again. Without it, only the
// words that hold an escape are (decode).
func nested(s string, all bool, look func(text string, add func(i, j int)), add func(i, j int)) {
	var texts [maxNested + 1]string
	var found [maxNested + 1]spans
	n := 0
	for texts[0] = s; ; n++ {
		look(texts[n], found[n].add)
		if n == maxNested {
			break
		}
		if texts[n+1] = unescape(texts[n], all); texts[n+1] == "" {
			break
		}
	}
	var sp spans // what is found so far, as places in texts[k]
	for k := n; k >= 0; k-- {
		if k < n {
			sp = sp.placed(texts[k], func(emit emit) { decode(texts[k], all, emit) })
		}
		sp = append(sp, found[k].placed(texts[k], func(emit emit) { pieces(texts[k], 0, len(texts[k]), emit) })...)
	}
	for _, p := range sp {
		add(p[0], p[1])
	}
}

// jsonEscape is the JSON escape s starts with: its length and the character it
// writes, or 0 when s starts with none. Two \u escapes that make one character
// are one escape. Half of such a pair alone writes U+FFFD, as encoding/json
// reads it.
func jsonEscape(s string) (n int, r rune) {
	if len(s) < 2 || s[0] != '\\' {
		return 0, 0
	}
	switch s[1] {
	case '"', '\\', '/':
		return 2, rune(s[1])
	case 'b':
		return 2, '\b'
	case 'f':
		return 2, '\f'
	case 'n':
		return 2, '\n'
	case 'r':
		return 2, '\r'
	case 't':
		return 2, '\t'
	case 'u':
		r, ok := hexEscape(s)
		if !ok {
			return 0, 0
		}
		if !utf16.IsSurrogate(r) {
			return 6, r
		}
		if low, ok := hexEscape(s[6:]); ok {
			if both := utf16.DecodeRune(r, low); both != unicode.ReplacementChar {
				return 12, both
			}
		}
		return 6, unicode.ReplacementChar
	}
	return 0, 0
}

// hexEscape is the number the \uXXXX that s starts with writes.
func hexEscape(s string) (rune, bool) {
	if len(s) < 6 || s[0] != '\\' || s[1] != 'u' || !isHex(s[2]) || !isHex(s[3]) || !isHex(s[4]) || !isHex(s[5]) {
		return 0, false
	}
	v, _ := strconv.ParseUint(s[2:6], 16, 32)
	return rune(v), true
}

// nextEscape is the place of the first JSON escape of s at from or after it,
// its length and what it writes; its length is 0 when there is none.
func nextEscape(s string, from int) (at, n int, r rune) {
	for from < len(s) {
		k := strings.IndexByte(s[from:], '\\')
		if k < 0 {
			break
		}
		from += k
		if n, r = jsonEscape(s[from:]); n > 0 {
			return from, n, r
		}
		from++
	}
	return len(s), 0, 0
}

// emit is called with each piece of a text s in order: s[p:p+n], which reads
// as m bytes: itself when r is plain, else the character r an escape writes.
// n is 0 for a byte put between two pieces that do not belong together: r is
// that byte, which no value looked for holds.
type emit func(p, n, m int, r rune)

const plain rune = -1

// pieces calls emit with s[from:to] as it is, piece by piece, its escapes
// whole.
func pieces(s string, from, to int, emit emit) {
	for from < to {
		k, n, _ := nextEscape(s[:to], from)
		if k > from {
			emit(from, k-from, k-from, plain)
		}
		if n > 0 {
			emit(k, n, n, 0)
		}
		from = k + n
	}
}

// decode calls emit with s as it reads with its JSON escapes decoded. With all
// unset it leaves out what no value without white space can newly be found in:
// every word (between plain white space) but those that hold an escape that
// writes something other than white space. So a text is read again for the
// escapes it holds, not for its length.
func decode(s string, all bool, emit emit) {
	for done := 0; done < len(s); {
		k, n, r := nextEscape(s, done)
		for n > 0 && !all && unicode.IsSpace(r) {
			k, n, r = nextEscape(s, k+n)
		}
		if n == 0 {
			return
		}
		from, to := done, len(s)
		if !all {
			for from = k; from > done && !blank(s[from-1]); from-- {
			}
			for to = k; to < len(s) && !blank(s[to]); to++ {
			}
			if done > 0 {
				emit(from, 0, 1, '\n')
			}
		}
		for from < to {
			k, n, r := nextEscape(s[:to], from)
			if k > from {
				emit(from, k-from, k-from, plain)
			}
			from = k + n
			if n == 0 {
				continue
			}
			emit(k, n, utf8.RuneLen(r), r)
			if r == '\\' && from < to && s[from] == '"' {
				// The string ends here. Read again, the two would look
				// like an escaped quote.
				emit(from, 0, 1, 0)
			}
		}
		done = to
	}
}

// blank says c is ASCII white space.
func blank(c byte) bool { return c == ' ' || '\t' <= c && c <= '\r' }

// unescape is what decode reads of s, or "".
func unescape(s string, all bool) string {
	var out strings.Builder
	decode(s, all, func(p, n, _ int, r rune) {
		if r == plain {
			out.WriteString(s[p : p+n])
			return
		}
		out.WriteRune(r)
	})
	return out.String()
}

// placed is sp, places in the text read emits, as places in s, each taking in
// the whole of every escape it takes in a part of. In a decoded text, a place
// that takes in a quote s does not escape is left out: that quote starts or
// ends a string, so the place is no one value. s is passed over once, whatever
// the number of places.
func (sp spans) placed(s string, read func(emit emit)) spans {
	if len(sp) == 0 {
		return nil
	}
	// The first and the last byte of each place, in order.
	type end struct {
		at, of int
		last   bool
	}
	ends := make([]end, 0, 2*len(sp))
	for i, p := range sp {
		ends = append(ends, end{p[0], i, false}, end{p[1] - 1, i, true})
	}
	sort.Slice(ends, func(a, b int) bool { return ends[a].at < ends[b].at })
	out, quotes := make(spans, len(sp)), make([]int, len(sp))
	q, seen, decoded := 0, 0, false // seen: the bare quotes before this piece
	read(func(p, n, m int, r rune) {
		decoded = decoded || r != plain && n != m
		// quoted: the bare quotes of this piece before upto. The ends come
		// in order, so it only ever goes forward.
		quoted, upto := 0, p
		for len(ends) > 0 && ends[0].at < q+m {
			e := ends[0]
			ends = ends[1:]
			i, j, bare := p, p+n, seen
			if r == plain {
				i = p + e.at - q
				j = i + 1
				quoted += strings.Count(s[upto:i], `"`)
				upto = i
				bare += quoted
				if e.last {
					bare += strings.Count(s[i:j], `"`)
				}
			}
			if e.last {
				out[e.of][1] = j
				quotes[e.of] += bare
			} else {
				out[e.of][0] = i
				quotes[e.of] -= bare
			}
		}
		if q += m; r == plain {
			seen += quoted + strings.Count(s[upto:p+n], `"`)
		}
	})
	if !decoded {
		return out
	}
	kept := out[:0]
	for i, p := range out {
		if quotes[i] == 0 {
			kept = append(kept, p)
		}
	}
	return kept
}
