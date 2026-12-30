package runner

import (
	"os"
	"path/filepath"
	"testing"
)

// A part outside the runner's folder (a temp root) is measured on its own
// filesystem, never on the workdir's: one on another filesystem would count
// as nothing. A part inside is measured on the workdir's.
func TestOutsidePartsMeasureOnTheirOwnFilesystem(t *testing.T) {
	work, outside := t.TempDir(), t.TempDir()
	const other = 1<<63 + 7 // a filesystem neither is on
	fi, err := os.Lstat(outside)
	if err != nil {
		t.Fatal(err)
	}
	if got := devFor(outside, work, other); got != devOf(fi) {
		t.Errorf("an outside part is measured on %d, want its own %d", got, devOf(fi))
	}
	if got := devFor(filepath.Join(work, "copies", "x"), work, other); got != other {
		t.Errorf("a part in the runner's folder is measured on %d, want the workdir's", got)
	}
}
