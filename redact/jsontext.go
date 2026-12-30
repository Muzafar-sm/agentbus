package redact

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
)

// Text is s, what an outside service answered, with what String hides hidden. It is
// matched as String matches it, whole, and differs in one thing: how far the rest goes
// that a name such as password: hides. In JSON that would take every entry after it, so
// there it ends with the value the name stands in, or is the key of. Where that is not
// plain, the rest is all of the text, as in String.
func Text(s string) string {
	r := reach{s: s, ends: map[int]int{}, values: map[[2]int]bool{}}
	return hide(s, r.rest, r.values)
}

// reach says how far the rest of a text goes from a place in it.
type reach struct {
	s      string
	read   bool
	strs   []jsonString
	ends   map[int]int     // where the value of a key ends, by where it starts
	values map[[2]int]bool // the lists, objects, numbers and words rest gave whole
}

// jsonString is a string of JSON in a text, its quotes too.
type jsonString struct {
	from, to int
	key      bool
}

func (r *reach) rest(text string, i int) (int, int) {
	if !r.read {
		r.read = true
		r.documents()
	}
	// A string i is inside of. One that ends right at i says a secret comes and holds
	// none, and one that is a key has its value after it: both may be anywhere after.
	k, _ := slices.BinarySearchFunc(r.strs, i, func(t jsonString, i int) int { return t.from - i })
	if k--; k >= 0 && i < r.strs[k].to {
		if t := r.strs[k]; !t.key && i < t.to-1 {
			return unhidden(text, i, t.to-1)
		}
		return rest(text, i)
	}
	end, ok := r.ends[i]
	if !ok {
		return rest(text, i)
	}
	if r.s[i] == '"' {
		return unhidden(text, i+1, end-1)
	}
	r.values[[2]int{i, end}] = true
	return i, end
}

// unhidden is the place from i to j, or nothing when that is exactly Marker.
func unhidden(s string, i, j int) (int, int) {
	if s[i:j] == Marker {
		return 0, 0
	}
	return i, j
}

// documents reads each JSON object and list of s that starts a line and ends one: an
// answer of several parts holds one a part. What stands beside one on its line is no
// JSON's, so there the line is plain text. The reading that lines of plain text cost is
// bounded; past that, what follows is plain text too.
func (r *reach) documents() {
	for i, spent := 0, 0; i < len(r.s) && spent <= len(r.s)+1<<20; {
		if c := r.s[i]; c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			i++
			continue
		}
		line := len(r.s)
		if n := strings.IndexByte(r.s[i:], '\n'); n >= 0 {
			line = i + n
		}
		if c := r.s[i]; c == '{' || c == '[' {
			if json.Valid([]byte(r.s[i:line])) {
				r.document(i, line)
				i = line
				continue
			}
			var raw json.RawMessage
			d := json.NewDecoder(strings.NewReader(r.s[i:]))
			err := d.Decode(&raw)
			if err == nil {
				end := i + int(d.InputOffset())
				spent += 512 + end - i
				if after := strings.TrimLeft(r.s[end:], " \t\r"); after == "" || after[0] == '\n' {
					r.document(i, end)
					i, spent = end, spent-(end-i)
					continue
				}
			} else if bad := (*json.SyntaxError)(nil); errors.As(err, &bad) {
				spent += 512 + int(bad.Offset)
			} else {
				return // it never ends
			}
		}
		i = line
	}
}

// document notes the strings, and the ends of the keys' values, of the JSON s holds
// from i to end.
func (r *reach) document(i, end int) {
	s := r.s
	var open []int // where each list or object that is open starts; -1 for one no key has
	keyed := false // the value that comes is a key's
	for i < end {
		from, value := i, false
		switch c := s[i]; {
		case c == '"':
			for i++; s[i] != '"'; i++ {
				if s[i] == '\\' {
					i++
				}
			}
			i++
			next := i
			for next < end && strings.IndexByte(" \t\r\n", s[next]) >= 0 {
				next++
			}
			r.strs = append(r.strs, jsonString{from: from, to: i, key: next < end && s[next] == ':'})
			value = true
		case c == '{' || c == '[':
			if !keyed {
				from = -1
			}
			open, keyed = append(open, from), false
			i++
		case c == '}' || c == ']':
			i++
			if from = open[len(open)-1]; from >= 0 {
				r.ends[from] = i
			}
			open = open[:len(open)-1]
		case c == ':':
			keyed = true
			i++
		case strings.IndexByte(", \t\r\n", c) >= 0:
			i++
		default: // a number or a word
			for i < end && strings.IndexByte("{}[]:, \t\r\n", s[i]) < 0 {
				i++
			}
			value = true
		}
		if value {
			if keyed {
				r.ends[from] = i
			}
			keyed = false
		}
	}
}
