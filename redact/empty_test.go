package redact

import (
	"strings"
	"testing"
)

// A JSON name whose value is empty gives no secret, so the text after it stays:
// the line that signs an agent's home in is shown whole. Each other name and shape
// in it still hides what it did, and an empty value that is not plainly over hides
// the rest as before.
func TestAnEmptyJSONValueHidesNothing(t *testing.T) {
	for in, want := range map[string]string{
		`claude --settings '{"env":{"ANTHROPIC_API_KEY":"","A":"b"}}' auth login`: `claude --settings '{"env":{"ANTHROPIC_API_KEY":"","A":"b"}}' auth login`,
		`x {"token":""} y`: `x {"token":""} y`,
		`x {"token":"","password":"hunter2","a":1} y`:                  `x {"token":"","password":[hidden]`,
		`x {"password":"hunter2","token":""} y`:                        `x {"password":[hidden]`,
		`x {"token":"","a":"ghp_` + strings.Repeat("a1B2", 9) + `"} y`: `x {"token":"","a":"[hidden]"} y`,
		`password: "", hunter2`:                                        `password: [hidden]`,
		`token="", hunter2`:                                            `token=[hidden]`,
		`x {"token":"" hunter2`:                                        `x {"token":[hidden]`,
		`x {"token":"""hunter2"} y`:                                    `x {"token":[hidden]`,
		`token":"", hunter2`:                                           `token":[hidden]`,
		`x token":"","a":"b"} y`:                                       `x token":[hidden]`,
		`x "token":"", hunter2`:                                        `x "token":[hidden]`,
		`x {"a b token":"","a":1} y`:                                   `x {"a b token":[hidden]`,
		`x {"token": "", "a": "b"} y`:                                  `x {"token": [hidden]`,
		`x {"token":"","pass\u0077ord":"hunter2"} y`:                   `x {"token":[hidden]`,
	} {
		got := String(in)
		if got != want {
			t.Errorf("%s\n got %s\nwant %s", in, got, want)
		}
		if again := String(got); again != got {
			t.Errorf("not the same the second time: %s, then %s", got, again)
		}
	}
}
