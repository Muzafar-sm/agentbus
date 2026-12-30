package runner

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/staysup/agentbus/folders"
)

// A stopped job does nothing: no folder is registered, listed or made.
func TestStoppedFolderJobsStop(t *testing.T) {
	reg, err := folders.Open(filepath.Join(t.TempDir(), "folders.json"))
	if err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	r := &Runner{cfg: Config{Folders: reg, UserHome: t.TempDir()}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.checkFolder(ctx, folder); err == nil || len(reg.List(10)) != 0 {
		t.Errorf("a stopped check registered the folder: %v", err)
	}
	if _, err := r.listFolder(ctx, folder); err == nil {
		t.Error("a stopped list answered")
	}
	if _, err := r.makeFolder(ctx, folder, "new"); err == nil {
		t.Error("a stopped make answered")
	}
	if ref, err := r.checkFolder(context.Background(), folder); err != nil || ref != folders.Ref(folder) {
		t.Errorf("the folder's check: %q %v", ref, err)
	}
}
