package releasecheck

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// mktempCall is one mktemp call in a script, with its arguments.
var mktempCall = regexp.MustCompile(`mktemp\b[^)]*`)

// Every scratch file or folder a script makes is under $TMPDIR. macOS mktemp
// with no template, or with -t, makes it in the system temp folder
// (/var/folders/...) whatever TMPDIR says, and a boxed turn's wall does not
// allow writing there: TestChangelogJoin and TestReleaseFormula failed in
// every builder's gate that way (2026-12-08). A template under
// "${TMPDIR:-/tmp}" works on macOS and Linux, inside the wall and out.
func TestScriptsMakeScratchUnderTMPDIR(t *testing.T) {
	scripts, err := filepath.Glob(filepath.Join("..", "*.sh"))
	if err != nil || len(scripts) == 0 {
		t.Fatalf("no scripts in tools/: %v", err)
	}
	n := 0
	for _, s := range scripts {
		b, err := os.ReadFile(s)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			for _, call := range mktempCall.FindAllString(line, -1) {
				n++
				if !strings.Contains(call, `"${TMPDIR:-/tmp}/`) {
					t.Errorf("%s:%d: %s: give it a template under \"${TMPDIR:-/tmp}/\"", filepath.Base(s), i+1, call)
				}
			}
		}
	}
	if n == 0 {
		t.Fatal("found no mktemp call: the check reads nothing")
	}
}
