package redact

import (
	"encoding/json"
	"sort"
	"strings"
)

// spans are the parts of one text to hide, found on the text as it is, so no
// rule sees another's Marker: a known value that is the start of a longer key
// leaves that key's prefix for its shape to find.
type spans [][2]int

func (sp *spans) add(i, j int) {
	if i < j {
		*sp = append(*sp, [2]int{i, j})
	}
}

// merged is the parts in order, those that overlap as one. Parts that only
// touch stay two.
func (sp spans) merged() spans {
	sort.Slice(sp, func(a, b int) bool { return sp[a][0] < sp[b][0] })
	out := sp[:0]
	for _, p := range sp {
		if n := len(out); n > 0 && p[0] < out[n-1][1] {
			out[n-1][1] = max(out[n-1][1], p[1])
			continue
		}
		out = append(out, p)
	}
	return out
}

// apply is s with each part, overlapping parts merged, replaced by one
// Marker. Where s is JSON, a part of a number becomes Marker as a string in
// the whole number's place, as HideJSON writes it, so s stays JSON. So does a part that
// is one of values, whole values of JSON.
func (sp spans) apply(s string, values map[[2]int]bool) string {
	if len(sp) == 0 {
		return s
	}
	out := make([]byte, 0, len(s))
	last := 0
	sp = sp.merged()
	bare := sp.bareIn(s)
	for k, p := range sp {
		if p[0] < last {
			continue // in the number hidden before it
		}
		mark := Marker
		if bare != nil && bare[k][1] > 0 {
			p, mark = bare[k], `"`+Marker+`"`
		} else if values[p] {
			mark = `"` + Marker + `"`
		}
		if values != nil {
			p[0] = escapeStart(s, last, p[0])
		}
		out = append(out, s[last:p[0]]...)
		out = append(out, mark...)
		last = p[1]
	}
	return string(append(out, s[last:]...))
}

// bareIn is, for each part of sp (merged), the place of the number or word
// (true, null) of s it lies in, outside any string, and nothing for the rest,
// nor where another part runs into or out of that number.
// It is nil when s is no JSON object or list.
func (sp spans) bareIn(s string) spans {
	if t := strings.TrimLeft(s, " \t\r\n"); t == "" || t[0] != '{' && t[0] != '[' || !json.Valid([]byte(s)) {
		return nil
	}
	out := make(spans, len(sp))
	for i, k := 0, 0; i < len(s) && k < len(sp); {
		j := i + 1
		bare := false
		switch c := s[i]; {
		case c == '"':
			for ; s[j] != '"'; j++ {
				if s[j] == '\\' {
					j++
				}
			}
			j++
		case strings.IndexByte("{}[]:, \t\r\n", c) < 0:
			bare = true
			for strings.IndexByte("}], \t\r\n", s[j]) < 0 {
				j++
			}
		}
		if k > 0 && sp[k-1][1] > i {
			bare = false
		}
		first := k
		for ; k < len(sp) && sp[k][0] < j; k++ {
			bare = bare && sp[k][1] <= j
		}
		for ; bare && first < k; first++ {
			out[first] = [2]int{i, j}
		}
		i = j
	}
	return out
}

// escapeStart is i, or the backslash before it, not before from, that makes the byte at i
// part of an escape: what is left of one would be no JSON.
func escapeStart(s string, from, i int) int {
	n := 0
	for i-n > from && s[i-n-1] == '\\' {
		n++
	}
	return i - n%2
}
