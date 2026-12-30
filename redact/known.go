package redact

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode"
)

// Bounds of a Set.
const (
	// MinKnown is the shortest value remembered. Credentials are longer; a
	// shorter value would hide ordinary words.
	MinKnown = 16
	// MinCredential is the shortest value remembered on its own from where
	// credentials travel (RememberCredential): a credential header or
	// parameter. There a value is a credential by where it came from,
	// whatever its letters. Under MinKnown it is hidden only as a whole word
	// (match.go). Under MinCredential it is hidden only beside its name, in
	// the shape it was sent in (RememberPair), never as a bare word: alone it
	// would hide every word of its spelling ("en", "1", "yes").
	MinCredential = 8
	// MaxKnownLen is the longest value remembered. A longer one is no
	// credential AgentBus hands out or sees in a header.
	MaxKnownLen = 8 << 10
	// MaxKnownBytes bounds all the values a Set remembers, pinned ones
	// included. Past it the values remembered first, not pinned, are
	// forgotten first.
	MaxKnownBytes = 1 << 20
)

// Known is this process's set: every credential it handled. A gateway
// remembers each credential header and key parameter it gets or sends, as
// the call comes in and before anything of the call is written; the run
// engine each token and key it hands a turn or a command, before the child
// starts; the service its own tokens, pinned. What the process writes or
// sends (its record, kept bodies, run logs, what a runner sends control) has
// them hidden. It lives in memory only and is never written, logged or sent,
// so each process knows only the credentials it handled itself.
var Known = &Set{}

// A Set is credentials known by their exact value. Safe for concurrent use.
// It has no method that returns a value.
type Set struct {
	mu    sync.Mutex
	vals  map[string]bool // value -> pinned
	order []string        // not pinned and not held, oldest first
	// held counts the Holds of each value not yet released: a held value
	// is in no order, so it is never forgotten while held.
	held   map[string]int
	bytes  int
	gen    int // moves on every change
	built  int // the gen r was built at
	r      *matcher
	hasAny bool
	// hashes are SHA-256 sums of credentials whose value the process no
	// longer holds (PinHash): a value of 64 hex digits whose sum is here is
	// hidden too.
	hashes map[[32]byte]bool
}

// plainWords is a value of small letters, digits-free, and the punctuation of
// names and paths: an event kind, a MIME type, a word. Never a credential
// AgentBus hands out, so never remembered: it would hide ordinary text.
var plainWords = regexp.MustCompile(`^[a-z._:/-]+$`)

// rememberable says v may be remembered: MinKnown to MaxKnownLen bytes, with
// no white space, not plain words and not only digits.
func rememberable(v string) bool {
	if len(v) < MinKnown || strings.HasPrefix(v, pairMark) || len(v) > MaxKnownLen || strings.ContainsFunc(v, unicode.IsSpace) {
		return false
	}
	if plainWords.MatchString(v) || strings.Trim(v, "0123456789") == "" {
		return false
	}
	return true
}

// credentialRememberable says v, read where a credential travels, may be
// remembered: MinCredential to MaxKnownLen bytes, with no white space. Its
// letters do not count: a short cookie of digits or small letters is still
// the cookie.
func credentialRememberable(v string) bool {
	return len(v) >= MinCredential && len(v) <= MaxKnownLen && !strings.ContainsFunc(v, unicode.IsSpace) &&
		!strings.HasPrefix(v, pairMark)
}

// pairMark starts the key a value under MinCredential is filed under with
// its name (pairKey). No header, parameter or environment value holds a NUL
// byte, and neither rule above remembers a value that starts with one, so
// such a key is never a value.
const pairMark = "\x00"

// MaxPairName is the longest name a pair is remembered under.
const MaxPairName = 256

// pairKey is the key of v, sent under name with sep between ('=' for a
// cookie pair or a query parameter, ':' for a header), in a Set's values:
// pairMark, sep, name in small letters, pairMark, v.
func pairKey(name string, sep byte, v string) string {
	return pairMark + string(sep) + asciiLower(name) + pairMark + v
}

// splitPairKey is pairKey's parts, and false for a key that is no pair's.
func splitPairKey(k string) (name string, sep byte, v string, ok bool) {
	rest, isPair := strings.CutPrefix(k, pairMark)
	if !isPair || len(rest) < 1 {
		return "", 0, "", false
	}
	sep, rest = rest[0], rest[1:]
	name, v, ok = strings.Cut(rest, pairMark)
	return name, sep, v, ok
}

// pairRememberable says k, a pairKey, may be remembered: a name and a value
// with no white space, the value under MinCredential (a longer one is
// remembered on its own), the name at most MaxPairName bytes.
func pairRememberable(k string) bool {
	name, sep, v, ok := splitPairKey(k)
	return ok && (sep == '=' || sep == ':') && name != "" && len(name) <= MaxPairName &&
		v != "" && len(v) < MinCredential && !strings.ContainsFunc(name+v, unicode.IsSpace) &&
		!strings.Contains(name, pairMark) && !strings.Contains(v, pairMark)
}

// asciiLower is s with its ASCII capitals in small letters, every other byte
// as it was, so it is as long as s and a place in it is the same in s.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// Rememberable says v would be remembered: a store that keeps a credential
// refuses one that is not, so every value it keeps can be hidden.
func Rememberable(v string) bool { return rememberable(v) }

// Remember adds each of vals: an exact credential. One that is not
// rememberable is ignored.
func (s *Set) Remember(vals ...string) { s.add(false, rememberable, vals) }

// RememberCredential adds each of vals: a value read from a credential
// header or a credential query parameter. Where it came from makes it a
// credential, so it is remembered by credentialRememberable, not by its
// shape. The cost: such a value that is also an ordinary word of eight or
// more bytes (a consent cookie's "accepted") is hidden wherever it stands as
// a word in what this process records.
func (s *Set) RememberCredential(vals ...string) { s.add(false, credentialRememberable, vals) }

// RememberPair adds v, a credential under MinCredential bytes that was sent
// under name: sep '=' for a cookie pair or a query parameter, ':' for a
// header. It is hidden only where it stands right after its name in that
// shape: the name in any case, then optional quotes and blanks around sep,
// and for a header an optional scheme word (Bearer), then v as a whole word
// (match.go, findPairs). "sid=7031" and "X-Auth-Token: ab12" are hidden; a
// bare "7031" is not. The cost: an echo in another shape (a JSON object, a
// sentence) stays visible. For ':' v is a header's value, read after its
// scheme word as RememberHeader reads it. A value of MinCredential bytes or
// more, or one with white space, is ignored here: RememberCredential takes
// the first.
func (s *Set) RememberPair(name string, sep byte, v string) {
	name, v = strings.TrimSpace(name), strings.TrimSpace(v)
	if sep == ':' {
		v = afterScheme(v)
	}
	s.add(false, pairRememberable, []string{pairKey(name, sep, v)})
}

// Pin is Remember of values never forgotten: the service's own tokens.
func (s *Set) Pin(vals ...string) { s.add(true, rememberable, vals) }

func (s *Set) add(pin bool, ok func(string) bool, vals []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range vals {
		v = strings.TrimSpace(v)
		if !ok(v) {
			continue
		}
		if was, ok := s.vals[v]; ok {
			if pin && !was {
				s.vals[v] = true
				s.unorder(v)
				s.gen++
			}
			continue
		}
		s.put(v, pin || s.held[v] > 0)
		s.vals[v] = pin
		s.gen++
	}
	s.trim()
}

// put adds v, new to the set, in the order unless kept.
func (s *Set) put(v string, kept bool) {
	if s.vals == nil {
		s.vals = map[string]bool{}
	}
	s.vals[v] = false
	s.bytes += len(v)
	if !kept {
		s.order = append(s.order, v)
	}
}

// trim forgets the values remembered first, neither pinned nor held, while
// the set is past MaxKnownBytes.
func (s *Set) trim() {
	for s.bytes > MaxKnownBytes && len(s.order) > 0 {
		old := s.order[0]
		s.order = s.order[1:]
		delete(s.vals, old)
		s.bytes -= len(old)
		s.gen++
	}
	s.hasAny = len(s.vals) > 0 || len(s.hashes) > 0
}

// Hold is Remember of values never forgotten until release is called: the
// secrets a turn is handed, held while it runs, so no number of other
// values remembered meanwhile pushes them out. Holds of one value count:
// it stays until every Hold of it is released. Released, a value is
// remembered as the newest one, and forgotten in its turn as any other.
func (s *Set) Hold(vals ...string) (release func()) {
	var mine []string
	s.mu.Lock()
	for _, v := range vals {
		v = strings.TrimSpace(v)
		if !rememberable(v) {
			continue
		}
		mine = append(mine, v)
		if s.held == nil {
			s.held = map[string]int{}
		}
		s.held[v]++
		if _, ok := s.vals[v]; ok {
			s.unorder(v)
			continue
		}
		s.put(v, true)
		s.gen++
	}
	s.trim()
	s.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			for _, v := range mine {
				if s.held[v]--; s.held[v] > 0 {
					continue
				}
				delete(s.held, v)
				if pinned, ok := s.vals[v]; ok && !pinned && !slices.Contains(s.order, v) {
					s.order = append(s.order, v)
				}
			}
			s.trim()
		})
	}
}

func (s *Set) unorder(v string) {
	for i, o := range s.order {
		if o == v {
			s.order = append(s.order[:i], s.order[i+1:]...)
			return
		}
	}
}

// PinHash pins a credential known only by its SHA-256 sum, in hex: a value
// of 64 hex digits, a word on its own in the text, whose sum this is, is
// hidden. Control keeps API keys as their sums; a key made before 0.6.15
// has no prefix the shapes know it by (redact.go). Never forgotten. A sum
// that is not 64 hex digits is ignored.
func (s *Set) PinHash(sumHex string) {
	b, err := hex.DecodeString(strings.TrimSpace(sumHex))
	if err != nil || len(b) != sha256.Size {
		return
	}
	var h [32]byte
	copy(h[:], b)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hashes[h] {
		return
	}
	if s.hashes == nil {
		s.hashes = map[[32]byte]bool{}
	}
	s.hashes[h] = true
	s.gen++
	s.hasAny = true
}

// RememberHeader adds the credential a credential header's value carries:
// the value, or after a scheme word (Bearer, Basic) the value after it, by
// RememberCredential's rule.
func (s *Set) RememberHeader(v string) {
	s.RememberCredential(afterScheme(v))
}

// afterScheme is v, or after a scheme word (Bearer, Basic) the value after
// it (schemeSkip).
func afterScheme(v string) string {
	v = strings.TrimSpace(v)
	return strings.TrimSpace(v[schemeSkip(v):])
}

// schemeSkip is the one scheme rule: where the credential starts in v, a
// header's value from its first byte. A scheme is a word at v's start, of
// any bytes but white space, '=' and ':' (Bearer, Token2, X-1), followed by
// white space; the credential starts after that white space. With no
// scheme it is 0. Learning (afterScheme) and matching (pairValueAt) both
// call it, so a value learned after a scheme is the value matched after
// the same scheme (Codex review, 2026-12-21: two rules drifted).
func schemeSkip(v string) int {
	i := strings.IndexFunc(v, unicode.IsSpace)
	if i <= 0 || strings.ContainsAny(v[:i], "=:") {
		return 0
	}
	return len(v) - len(strings.TrimLeftFunc(v[i:], unicode.IsSpace))
}

// Knows says v itself is a value of the set, remembered or pinned: not
// whether Hide would hide it, which AgentBus's own shape does for any value
// of that look. Tests use it to see what a process learned.
func (s *Set) Knows(v string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.vals[strings.TrimSpace(v)]
	return ok
}

// Bytes is how many bytes of values the set holds.
func (s *Set) Bytes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bytes
}

// replacer is the set's matcher (match.go). It is built outside the lock: a
// slow build never holds up a Remember.
func (s *Set) replacer() *matcher {
	s.mu.Lock()
	if !s.hasAny {
		s.mu.Unlock()
		// No value yet: AgentBus's own shape is still hidden (ownShape).
		return shapeOnly
	}
	if s.r != nil && s.built == s.gen {
		r := s.r
		s.mu.Unlock()
		return r
	}
	gen := s.gen
	vals := make([]string, 0, len(s.vals))
	for v := range s.vals {
		vals = append(vals, v)
	}
	var hashes map[[32]byte]bool
	if len(s.hashes) > 0 {
		hashes = make(map[[32]byte]bool, len(s.hashes))
		for h := range s.hashes {
			hashes[h] = true
		}
	}
	s.mu.Unlock()
	r := newMatcher(vals)
	r.hashes = hashes
	s.mu.Lock()
	if s.gen == gen {
		s.r, s.built = r, gen
	}
	s.mu.Unlock()
	return r
}

// shapeOnly is the matcher of a set with no value: it finds ownShape.
var shapeOnly = &matcher{}

// Hide is str with every value of the set replaced by Marker, however JSON
// spells it (nested), so str may be JSON, or text that holds some.
func (s *Set) Hide(str string) string {
	r := s.replacer()
	if r == nil || str == "" {
		return str
	}
	return r.Replace(str)
}

// HideJSON is b, JSON, with every value of the set replaced by Marker in the
// strings rule matches, each decoded first, so an escaped value is found too
// (\u0046 for F), also in JSON a string holds (Hide). Only a string that held
// a value is encoded again; every other byte stays as it was, and the result
// is valid JSON when b is.
// changed says whether any value was hidden.
func (s *Set) HideJSON(b []byte, rule *JSONRule) (out []byte, changed bool) {
	r := s.replacer()
	if r == nil || len(b) == 0 {
		return b, false
	}
	out = walkStrings(b, rule, func(str string) string {
		h := r.Replace(str)
		if h != str {
			changed = true
		}
		return h
	})
	if !changed {
		return b, false
	}
	return out, true
}
