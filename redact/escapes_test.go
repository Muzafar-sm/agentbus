package redact

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"
)

// spell is v inside a JSON string, each character in one of the ways JSON may
// write it, by next: as it is where JSON allows it, \uXXXX in either case, a
// pair of them past U+FFFF, or its short escape.
func spell(v string, next func(n int) int) string {
	var b strings.Builder
	for _, r := range v {
		short := strings.IndexRune("\"\\/\b\f\n\r\t", r)
		must := r < ' ' || r == '"' || r == '\\'
		switch how := next(4); {
		case short >= 0 && how < 2:
			b.WriteString([]string{`\"`, `\\`, `\/`, `\b`, `\f`, `\n`, `\r`, `\t`}[strings.IndexByte("\"\\/\b\f\n\r\t", byte(r))])
		case !must && how < 2:
			b.WriteRune(r)
		default:
			format := []string{`\u%04x`, `\u%04X`}[next(2)]
			if r > 0xffff {
				hi, lo := utf16.EncodeRune(r)
				fmt.Fprintf(&b, format+format, hi, lo)
				continue
			}
			fmt.Fprintf(&b, format, r)
		}
	}
	return b.String()
}

// Every way JSON may spell a known value is hidden, in JSON inside JSON too,
// and the rest stays as it was. Made up.
func TestHidesAValueHoweverJSONSpellsIt(t *testing.T) {
	const val = `FAKE<a>&"b\c/d0123😀é`
	var s Set
	s.Remember(val)
	s.RememberCredential(`fake<c>&1`)
	s.RememberPair("sid", '=', "a<b")
	for in, want := range map[string]string{
		// As encoding/json writes it, in capitals, and every character so.
		`{"a":"x FAKE\u003ca\u003e\u0026\"b\\c/d0123😀é y\u003c"}`:             `{"a":"x [hidden] y\u003c"}`,
		`{"a":"FAKE\u003Ca\u003E&\u0022b\u005Cc\/d0123\uD83D\ude00\u00E9"}`:   `{"a":"[hidden]"}`,
		`["\u0046\u0041\u004b\u0045<a>&\"b\\c/d0123😀é"]`:                      `["[hidden]"]`,
		`{"FAKE\u003ca>&\"b\\c/d0123😀é":1}`:                                   `{"[hidden]":1}`,
		`{"a":"{\"b\":\"FAKE\\u003ca\\u003e\\u0026\\\"b\\\\c/d0123😀é\"}"}`:    `{"a":"{\"b\":\"[hidden]\"}"}`,
		`log line: {"a":"\nFAKE\u003ca>&\"b\\c/d0123😀é\n"} and "` + val + `"`: `log line: {"a":"\n[hidden]\n"} and "[hidden]"`,
		// A short credential, whole words only, and one beside its name.
		`{"a":"\bfake\u003cc>&1"}`:       `{"a":"\b[hidden]"}`,
		`{"a":"xfake\u003cc>&1"}`:        `{"a":"xfake\u003cc>&1"}`,
		`{"a":"sid\u003da\u003cb; c"}`:   `{"a":"sid\u003d[hidden]; c"}`,
		`{"a":"other\u003da\u003cb; c"}`: `{"a":"other\u003da\u003cb; c"}`,
		// AgentBus's own shape.
		`{"a":"abp\u005fFAKE0123456789abcdef"}`: `{"a":"[hidden]"}`,
	} {
		if got := s.Hide(in); got != want {
			t.Errorf("Hide(%s)\n got %s\nwant %s", in, got, want)
		}
	}
}

// A place that takes in part of an escape takes in all of it: a value that
// starts with the escape's own letter, or ends with its backslash, leaves no
// half of one behind. Made up.
func TestHiddenPartsLeaveNoHalfEscape(t *testing.T) {
	var s Set
	s.Remember("nFAKE0123456789abcdef", `FAKE0123456789xyz01\`)
	for in, want := range map[string]string{
		`["a\nFAKE0123456789abcdef"]`:        `["a[hidden]"]`,
		`["FAKE0123456789xyz01\\"]`:          `["[hidden]"]`,
		`["[\"FAKE0123456789xyz01\\\\\"]"]`:  `["[\"[hidden]\"]"]`,
		`["FAKE0123456789xyz01\"b"]`:         `["[hidden]b"]`,
		`["[\"a\\nFAKE0123456789abcdef\"]"]`: `["[\"a[hidden]\"]"]`,
	} {
		if got := s.Hide(in); got != want || !json.Valid([]byte(got)) {
			t.Errorf("Hide(%s) = %s, want %s", in, got, want)
		}
	}
}

// Decoded, a string's own end and an escaped quote look the same: a value is
// not found across the end of a string, and one that ends there still is. Text
// that only then would hold a value is unchanged. Made up.
func TestNoValueAcrossTheEndOfAString(t *testing.T) {
	var s Set
	s.Remember(`FAKE0123456789xyz01""`, `FAKE0123456789","b`, `FAKE<01234567890`, `FAKE<01234567890"`)
	s.RememberCredential(`fake<c>1`, `fake<c>1"`)
	for in, want := range map[string]string{
		`{"a":"FAKE0123456789xyz01\""}`:              "",
		`{"a":"FAKE\u0030123456789","b":"x"}`:        "",
		`{"a":"FAKE0123456789xyz01\"\""}`:            `{"a":"[hidden]"}`,
		`{"a":"FAKE\u003c01234567890"}`:              `{"a":"[hidden]"}`,
		`{"a":"FAKE\u003c01234567890\" b"}`:          `{"a":"[hidden] b"}`,
		`{"a":"{\"b\":\"FAKE\\u003c01234567890\"}"}`: `{"a":"{\"b\":\"[hidden]\"}"}`,
		`{"a":"fake\u003cc>1"}`:                      `{"a":"[hidden]"}`,
	} {
		if want == "" {
			want = in
		}
		if got := s.Hide(in); got != want {
			t.Errorf("Hide(%s) = %s, want %s", in, got, want)
		}
	}
	for in, known := range map[string]string{`["aa\\"]`: "aa\\\n\"]", `{"k":"a\\","b":"x"}`: "\n\",\"b\""} {
		if got := String(in, known); got != in {
			t.Errorf("String(%s, %q) = %s", in, known, got)
		}
	}
}

// A number in JSON text that is a known value becomes a string, so the text is
// still JSON, in JSON a string holds too. In other text it is only replaced.
// Made up.
func TestAKnownNumberInJSONTextStaysJSON(t *testing.T) {
	var s Set
	s.RememberCredential("48213977")
	s.RememberPair("x-pin", ':', "7031")
	for in, want := range map[string]string{
		`{"sid":48213977,"n":[1, 48213977 ]}`: `{"sid":"[hidden]","n":[1, "[hidden]" ]}`,
		`{"sid":-48213977.5e1,"x-pin": 7031}`: `{"sid":"[hidden]","x-pin": "[hidden]"}`,
		`{"sid":"a 48213977"}`:                `{"sid":"a [hidden]"}`,
		`sid 48213977, {"sid":48213977`:       `sid [hidden], {"sid":[hidden]`,
		`48213977`:                            `[hidden]`,
	} {
		if got := s.Hide(in); got != want {
			t.Errorf("Hide(%s) = %s, want %s", in, got, want)
		}
	}
	in := `{"raw":"{\"sid\":48213977}"}`
	if got, _ := s.HideJSON([]byte(in), nil); string(got) != `{"raw":"{\"sid\":\"[hidden]\"}"}` {
		t.Errorf("HideJSON(%s) = %s", in, got)
	}
}

// Only the words that hold an escape are read again. Made up.
func TestReadsAgainOnlyWhatHoldsAnEscape(t *testing.T) {
	long := strings.Repeat("some words ", 1000)
	if got := unescape(long+`a\u003cb after `+long+`\u003e`+"\n"+long, false); got != "a<b\n>" {
		t.Errorf("read again: %.80q", got)
	}
	if got := unescape(long+`\n`+long, false); got != "" {
		t.Errorf("read again for white space: %d bytes", len(got))
	}
}

// A short credential is found by its name wherever the escapes are, in the
// name, around the separator or in the value, however far apart, and only right
// after its name. Made up.
func TestAShortCredentialByItsNameHoweverSpelled(t *testing.T) {
	var s Set
	s.RememberPair("sid", '=', "7031")
	s.RememberPair("X-Auth", ':', "ab12")
	s.RememberPair("Authorization", ':', "Bearer Zk9")
	for in, want := range map[string]string{
		`{"a":"sid\u003d 7031"}`:                                   `{"a":"sid\u003d [hidden]"}`,
		`{"a":"\"X-Auth\": ab12"}`:                                 `{"a":"\"X-Auth\": [hidden]"}`,
		`{"\u0058-Auth": "ab12"}`:                                  `{"\u0058-Auth": "[hidden]"}`,
		`{"a":"X-Auth\u003a ab12"}`:                                `{"a":"X-Auth\u003a [hidden]"}`,
		`{"k":"\\u0058-Auth: \u0061b12"}`:                          `{"k":"\\u0058-Auth: [hidden]"}`,
		`{"a":"foo Authorization: Bearer \u0020 \u0020 \u005ak9"}`: `{"a":"foo Authorization: Bearer \u0020 \u0020 [hidden]"}`,
		`{"a":"Authorization\u003aBearer x y z Zk9 w2 w3 \u003c"}`: `{"a":"Authorization\u003aBearer x y z Zk9 w2 w3 \u003c"}`,
	} {
		if got := s.Hide(in); got != want {
			t.Errorf("Hide(%s) = %s, want %s", in, got, want)
		}
	}
}

// Parts that run into a number, or meet in it, are hidden as they are. Made up.
func TestPartsThatMeetInANumber(t *testing.T) {
	var s Set
	s.Remember(`FAKE0123456789":1`, "234567890123456e7")
	if got := s.Hide(`{"FAKE0123456789":1234567890123456e7}`); got != `{"[hidden][hidden]}` {
		t.Errorf("got %s", got)
	}
	if got := String(`["FAKE012345\"FAKE012345\""]`, `"FAKE012345"`); got != `["FAKE012345[hidden]"]` {
		t.Errorf("a value that overlaps one a quote cuts: %s", got)
	}
}

// Text spelled at random inside JSON strings, up to four deep, shows
// nothing that is hidden in the text itself: values that overlap, hold quotes or are
// known by their name, wherever they stand. Made up.
func TestJSONShowsNothingTheTextHides(t *testing.T) {
	seed := rand.Uint64()
	rnd := rand.New(rand.NewPCG(seed, 0))
	vals := []string{`FAKE<over>0123456`, `FAKE<over>0123456"`, `"FAKE<over>0123456`, `>0123456"FAKE<over`, `FAKE😀/0123456789`}
	var s Set
	s.Remember(vals...)
	s.RememberCredential("fake<c>1", `fake<c>1"`, "48213977")
	s.RememberPair("sid", '=', "a<b")
	s.RememberPair("X-Auth", ':', "Bearer Zk9")
	bits := append([]string{"fake<c>1", "48213977", "sid", "=", "a<b", "x-auth", ":", "Bearer", "Zk9", " ", "  ", "\n", "\t", `"`, "'", "é", "x", "<", "/", "sid=", "X-Auth: "}, vals...)
	for range 2000 {
		plain := ""
		for range 1 + rnd.IntN(9) {
			plain += bits[rnd.IntN(len(bits))]
		}
		// Apart from the string's own quotes: with one of them the text as it
		// is may spell a value that holds a quote, and that is hidden.
		plain = " " + plain + " "
		in, depth := plain, 1+rnd.IntN(4)
		for range depth {
			in = `["` + spell(in, rnd.IntN) + `",1]`
		}
		got := s.Hide(in)
		read := got
		for range depth {
			var doc []any
			if err := json.Unmarshal([]byte(read), &doc); err != nil || len(doc) != 2 {
				t.Fatalf("seed %d, %q is no JSON any more: %q", seed, in, got)
			}
			read = doc[0].(string)
		}
		// More may be hidden: an escape beside a short value reads as the
		// end of its word. Never less: what still shows shows there too.
		want := strings.ReplaceAll(s.Hide(plain), Marker, "")
		for _, r := range strings.ReplaceAll(read, Marker, "") {
			i := strings.IndexRune(want, r)
			if i < 0 {
				t.Fatalf("seed %d, %q reads %q, want %q", seed, in, read, s.Hide(plain))
			}
			want = want[i+utf8.RuneLen(r):]
		}
	}
}

// Random JSON, its strings spelled at random, up to three deep: a
// value in it is hidden, the document reads as it did but for that, and one
// with no value comes out byte for byte. Hide, HideJSON and String agree.
func TestHidesAValueInRandomJSON(t *testing.T) {
	seed := rand.Uint64()
	rnd := rand.New(rand.NewPCG(seed, 0))
	const val = `FAKErand<&>"0\1/23456789é😀`
	Known.Remember(val)
	var s Set
	s.Remember(val)
	fillers := []string{"", "a < b", `C:\new\u00`, "line\n", `\`, "é😀", `"q"`, "%0A", `\u003c`, "\x00\b"}
	for range 1000 {
		text, held := "", rnd.IntN(3) > 0
		for range rnd.IntN(4) {
			text += fillers[rnd.IntN(len(fillers))]
		}
		// White space around the value: a filler's last backslash would
		// otherwise make a longer word of it.
		plain := text + " " + Marker + " " + fillers[rnd.IntN(len(fillers))]
		in := plain
		if held {
			in = strings.Replace(plain, Marker, val, 1)
		}
		depth := rnd.IntN(4)
		for range depth {
			in = `{"k":["` + spell(in, rnd.IntN) + `",1]}`
		}
		for name, hide := range map[string]func(string) string{
			"Hide": s.Hide, "String": func(v string) string { return String(v) },
			"HideJSON": func(v string) string { out, _ := s.HideJSON([]byte(v), nil); return string(out) },
		} {
			got := hide(in)
			if !held && got != in {
				t.Fatalf("seed %d, %s changed a text with no value: %q to %q", seed, name, in, got)
			}
			read := got
			for range depth {
				var doc struct{ K []any }
				if err := json.Unmarshal([]byte(read), &doc); err != nil || len(doc.K) != 2 {
					t.Fatalf("seed %d, %s of %q is no JSON any more: %q", seed, name, in, got)
				}
				read = doc.K[0].(string)
			}
			if read != plain {
				t.Fatalf("seed %d, %s of %q reads %q, want %q", seed, name, in, read, plain)
			}
		}
	}
}

// JSON inside JSON strings is read to maxNested, and a text of escapes alone
// costs no more readings than that.
func TestNestedToTheLimit(t *testing.T) {
	const val = "FAKEdeep<0123456789"
	var s Set
	s.Remember(val)
	in := val
	for range maxNested {
		b, _ := json.Marshal(in)
		in = string(b)
	}
	got := s.Hide(in)
	for range maxNested {
		if err := json.Unmarshal([]byte(got), &got); err != nil {
			t.Fatal(err)
		}
	}
	if got != Marker {
		t.Fatalf("got %q", got)
	}
	reads := 0
	nested(`\`+strings.Repeat("u005c", 100), false, func(string, func(i, j int)) { reads++ }, func(i, j int) {})
	if reads != maxNested+1 {
		t.Fatalf("%d readings", reads)
	}
}

// A value a caller names is found in JSON too, one with white space as well.
func TestStringHidesACallersValueInJSON(t *testing.T) {
	const val = "FAKE pass\tword<1>"
	b, _ := json.Marshal([]string{"x " + val + " y"})
	if got := String(string(b), val); got != `["x [hidden] y"]` {
		t.Fatalf("got %s", got)
	}
}

// The look before the expression misses nothing the expression finds.
func TestMayHoldOwn(t *testing.T) {
	const tail = "FAKE0123456789abcdef"
	for _, text := range []string{"abp_" + tail, "ab abp_" + tail, "abab_ abq_" + tail, "x\nabe_" + tail, "aabb ab_ abr_" + tail} {
		if !ownShape.MatchString(text) || !mayHoldOwn(text) {
			t.Errorf("%q: the expression %v, the look %v", text, ownShape.MatchString(text), mayHoldOwn(text))
		}
	}
	for _, text := range []string{"", "ab", "abp", "about a table", "a_b_"} {
		if mayHoldOwn(text) {
			t.Errorf("%q: looks like one", text)
		}
	}
}
