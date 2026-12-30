package run

import (
	"testing"
)

// A turn's address (harness.URLEnv) is never plain http to a host off this
// machine: the turn's key goes with every call to it (review P2 8,
// 2026-12-21). It carries no user, query or fragment, and an address that is
// not http or https gives none.
func TestTurnURLIsNeverPlainHTTPOffLoopback(t *testing.T) {
	for in, want := range map[string]string{
		"http://127.0.0.1:8787":                "http://127.0.0.1:8787",
		"http://127.0.0.1:8787/":               "http://127.0.0.1:8787",
		"http://localhost:8787":                "http://localhost:8787",
		"http://[::1]:8787":                    "http://[::1]:8787",
		"http://127.9.9.9":                     "http://127.9.9.9",
		"http://control.example:8787":          "https://control.example:8787",
		"http://10.0.0.5:8787":                 "https://10.0.0.5:8787",
		"http://localhost.example":             "https://localhost.example",
		"https://control.example":              "https://control.example",
		"https://control.example/ab/":          "https://control.example/ab",
		"https://u:p@control.example/?q=1#f":   "https://control.example",
		"http://user@127.0.0.1:8787/x?token=1": "http://127.0.0.1:8787/x",
		"":                                     "",
		"ftp://control.example":                "",
		"unix:///run/agentbus.sock":            "",
		"control.example:8787":                 "",
		"://bad":                               "",
	} {
		if got := TurnURL(in); got != want {
			t.Errorf("TurnURL(%q) = %q, want %q", in, got, want)
		}
	}
}
