package main

import (
	"errors"
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

// scanMissed says whether the scan of TestXProcNoCredentialWhereAnotherWallReads
// left something unread, which the check cannot pass: any error but a file gone
// while the walk ran (no credential).
func scanMissed(err error) bool { return err != nil && !errors.Is(err, fs.ErrNotExist) }

// tokenShape is any AgentBus token prefix followed by at least 16 token characters.
var tokenShape = regexp.MustCompile(`ab[a-z]_[A-Za-z0-9._-]{16,}`)

// findCredTokens returns every AgentBus token in b, ignoring retired abt_
// matches shorter than 64 characters after the prefix (e.g. a 16-hex session ID
// ending in "ab" glued to a turn ID "t_..." in SQLite WAL) while still catching
// live credentials even when directly adjacent to preceding SQLite column text.
func findCredTokens(b []byte) []string {
	var out []string
	for _, tok := range tokenShape.FindAllString(string(b), -1) {
		if strings.HasPrefix(tok, "abt_") && len(tok) < len("abt_")+64 {
			continue
		}
		out = append(out, tok)
	}
	return out
}

func TestFindCredTokensIgnoresGluedIDs(t *testing.T) {
	// Glued session ID ending in "ab" + turn ID "t_..." from #589 (WAL index).
	wal := []byte("0123456789abcdabt_e6a9ac8a6997c009 s_0123456789abcdabt_e6a9ac8a6997c009")
	if got := findCredTokens(wal); len(got) != 0 {
		t.Fatalf("glued ids matched as tokens: %q", got)
	}
	// Unglued short retired abt_ prefix is also ignored (<64 chars after prefix).
	if got := findCredTokens([]byte(`"abt_e6a9ac8a6997c009"`)); len(got) != 0 {
		t.Fatalf("short retired abt_ matched as token: %q", got)
	}
	// Live credentials directly adjacent to preceding SQLite column text, plus
	// active tokens (abr_, abp_) and full-length 64-char abt_ tokens, are all found.
	real := `col0123abr_0123456789abcdef {"key":"abp_0123456789abcdef","old":"abt_` + strings.Repeat("0a", 32) + `"}`
	got := findCredTokens([]byte(real))
	if len(got) != 3 {
		t.Fatalf("got %d tokens %q, want 3", len(got), got)
	}
}
