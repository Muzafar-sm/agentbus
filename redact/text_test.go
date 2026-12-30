package redact

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTextHidesToTheEndOfAValueOfJSON(t *testing.T) {
	const key = "sk-ant-abcdefghijklmnop"
	const list = `[{"n":1,"title":"credentials: skip two tests"},{"n":2,"title":"second"}]`
	const hidden = `[{"n":1,"title":"credentials: [hidden]"},{"n":2,"title":"second"}]`
	for _, c := range []struct{ name, in, want string }{
		{"a label in one entry leaves the next", list, hidden},
		{"after a line of text", "2 found\n" + list + "\nthat is all", "2 found\n" + hidden + "\nthat is all"},
		{"two documents", `{"token":"abc","n":1}` + "\n" + `{"n":2,"title":"kept"}`, `{"token":"[hidden]","n":1}` + "\n" + `{"n":2,"title":"kept"}`},
		{"on lines of its own", "{\n  \"password\" : \"x y\",\n  \"n\": 1\n}", "{\n  \"password\" : \"[hidden]\",\n  \"n\": 1\n}"},
		{"a header in a body", `{"body":"send\nAuthorization: Bearer abc\nand more","state":"open"}`,
			`{"body":"send\nAuthorization: [hidden]","state":"open"}`},
		{"a number, a word", `{"password":1234,"id":1234,"token":null}`, `{"password":"[hidden]","id":1234,"token":"[hidden]"}`},
		{"an object, its keys too", `{"api_keys":{"live_opaque":true,"b":[{}]},"id":7}`, `{"api_keys":"[hidden]","id":7}`},
		{"a list, once", `{"passwords":[1,1,1],"id":7}`, `{"passwords":"[hidden]","id":7}`},
		{"names that are no secret's", `{"key":"PROJ-12","max_tokens":5,"title":"key: rotate","body":"foreign_key: users\nmore"}`,
			`{"key":"PROJ-12","max_tokens":5,"title":"key: rotate","body":"foreign_key: users\nmore"}`},
		{"a known shape anywhere, a key's name too", `{"a":["x ` + key + ` y"],"` + key + `":1}`, `{"a":["x [hidden] y"],"[hidden]":1}`},
		{"JSON a string holds", `{"text":"{\"api_key\":\"abc\"}","id":1}`, `{"text":"{\"api_key\":[hidden]","id":1}`},
		{"an escape a secret starts in", `[{"body":"Bearer \nabcdefgh1234"},{"title":"x \\npm_012345678901234567890123456789"},{"n":2}]`,
			`[{"body":"Bearer [hidden]"},{"title":"x \\[hidden]"},{"n":2}]`},
		{"space and escapes stay", " [ \"a\\u0041\" , 1.50 ]\n", " [ \"a\\u0041\" , 1.50 ]\n"},
	} {
		got := Text(c.in)
		if got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.name, got, c.want)
		}
		if json.Valid([]byte(c.in)) && !json.Valid([]byte(got)) {
			t.Errorf("%s: no longer JSON: %s", c.name, got)
		}
		if again := Text(got); again != got { // a local answer is hidden by the runner and by control
			t.Errorf("%s: a second pass changes it to %s", c.name, again)
		}
	}
}

// What String hides across strings and parts, Text does.
func TestTextHidesWhatRunsOverStrings(t *testing.T) {
	const secret = "MIIEsecretbody"
	for _, s := range []string{
		"-----BEGIN PRIVATE KEY-----\n" + secret + "\n-----END PRIVATE KEY-----",
		`["-----BEGIN PRIVATE KEY-----","` + secret + `","-----END PRIVATE KEY-----"]`,
		`{"a":"-----BEGIN PRIVATE KEY-----","b":"` + secret + `"}`,
		"password:\n" + secret,
		"password:\n" + `{"v":"` + secret + `"}`,
		`["password:","` + secret + `"]`,
		`{"name":"password: ","value":"` + secret + `"}`,
		`{"name":"password:\n","value":"` + secret + `"}`,
		`{"password: x":"` + secret + `"}`,
		`{"title":"password: a \" ` + secret + `"}`,
	} {
		for _, got := range []string{Text(s), Text(Text(s))} {
			if strings.Contains(got, secret) {
				t.Errorf("%s\n gives %s", s, got)
			}
		}
	}
}

func TestTextThatIsNoJSONIsAString(t *testing.T) {
	for _, s := range []string{"", "plain", "password: a b\nc", `[{"title":"token: x"`, `"token: x"`, "{} token: x", "[a] token: x\n{}", "a {\"token\":1,\"b\":2}",
		`["password: see below"](https://ex.com) after it`, `{"msg":"password: x"} on its line`, "[\n\"password: x\"\n] on its line\nand after"} {
		if got := Text(s); got != String(s) {
			t.Errorf("Text(%q) = %q, String gives %q", s, got, String(s))
		}
	}
}

func TestTextHidesWhatWasRemembered(t *testing.T) {
	const held = "held-value-of-this-process-1"
	Known.Remember(held)
	Known.RememberPair("Signature", ':', "p9q8r7")
	got := Text(`{"a":"x ` + held + `","Signature":"p9q8r7","b":"y"}`)
	if strings.Contains(got, held) || strings.Contains(got, "p9q8r7") || !strings.Contains(got, `"b":"y"`) {
		t.Errorf("got %s", got)
	}
}
