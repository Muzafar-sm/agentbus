package redact

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// The cost of hiding on the texts that pass: prose, code whose strings hold
// escapes, a request body as the vendor gets it, JSON inside JSON, and the most
// readings a text can ask for (maxNested).
func BenchmarkHide(b *testing.B) {
	var s Set
	for i := range 40 {
		s.Remember(fmt.Sprintf("FAKE%dvalue<&>0123456789abcdef", i))
	}
	s.RememberCredential("fake-cook1e")
	s.RememberPair("sid", '=', "ab12")
	quoted := func(v string) string {
		j, _ := json.Marshal(v)
		return string(j)
	}
	fill := func(part string) string { return strings.Repeat(part, 256<<10/len(part)+1) }
	prose := fill("The runner reads the folder about once a turn, then sends what changed.\n")
	code := fill("\tif err != nil {\n\t\tfmt.Printf(\"%s: \\\"%v\\\" about <%d>\\n\", name, err, n)\n\t}\n")
	b.Run("Hide/found-everywhere", func(b *testing.B) {
		text := strings.Repeat("FAKE7value<&>0123456789abcdef ", 256<<10/30)
		b.SetBytes(int64(len(text)))
		for b.Loop() {
			if strings.Contains(s.Hide(text), "FAKE7") {
				b.Fatal("left a value")
			}
		}
	})
	for _, c := range []struct{ name, text string }{
		{"prose", prose},
		{"code", code},
		{"json", `{"content":` + quoted(code) + `}`},
		{"json-in-json", `{"content":` + quoted(`{"text":`+quoted(code)+`}`) + `}`},
		{"most-readings", prose + `\` + strings.Repeat("u005c", 20)},
	} {
		b.Run("Hide/"+c.name, func(b *testing.B) {
			b.SetBytes(int64(len(c.text)))
			b.ReportAllocs()
			for b.Loop() {
				if s.Hide(c.text) != c.text {
					b.Fatal("changed a text that holds no value")
				}
			}
		})
		if !json.Valid([]byte(c.text)) {
			continue
		}
		b.Run("HideJSON/"+c.name, func(b *testing.B) {
			b.SetBytes(int64(len(c.text)))
			b.ReportAllocs()
			for b.Loop() {
				if _, changed := s.HideJSON([]byte(c.text), nil); changed {
					b.Fatal("changed a text that holds no value")
				}
			}
		})
	}
}
