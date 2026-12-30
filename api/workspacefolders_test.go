package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/store"
)

// A workspace has one folder: POST /api/v0/workspaces with folders, a field it
// does not have, makes none and records nothing. One of several folders made
// before 0.7.7 reads back with the list, and without folder or folder_ref, so no reader takes one
// folder for the whole workspace.
func TestCreateWorkspaceFolders(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	dir := t.TempDir()
	var refs []string
	for _, n := range []string{"framework", "cockpit", "notes"} {
		p := filepath.Join(dir, n)
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
		ref, _ := e.folderRef(t, p)
		refs = append(refs, ref)
	}
	machine := e.fr.Machine()
	before, _ := e.store.Workspaces()
	body := fmt.Sprintf(`{"folders":[{"folder_ref":%q},{"folder_ref":%q},{"folder_ref":%q}],"machine":%q}`, refs[0], refs[1], refs[2], machine)
	for _, b := range []string{body, strings.Replace(body, `"machine"`, `"mode":"direct","machine"`, 1)} {
		if resp, raw := do(t, e.req(t, "POST", "/api/v0/workspaces", strings.NewReader(b))); resp.StatusCode != http.StatusBadRequest || !strings.Contains(raw, badWorkspace) {
			t.Fatalf("create: %d %s, want 400", resp.StatusCode, raw)
		}
	}
	if after, _ := e.store.Workspaces(); len(after) != len(before) {
		t.Fatalf("a refused workspace was recorded: %d, was %d", len(after), len(before))
	}
	id := e.copyWorkspaceOf(t, machine, event.WorkspaceFolderEntry{Name: "framework", FolderRef: refs[0]},
		event.WorkspaceFolderEntry{Name: "cockpit", FolderRef: refs[1]}, event.WorkspaceFolderEntry{Name: "notes", FolderRef: refs[2]})
	resp, raw := do(t, e.req(t, "GET", "/api/v0/workspaces/"+id, nil))
	var ws store.Workspace
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(raw), &ws) != nil {
		t.Fatalf("read: %d %s", resp.StatusCode, raw)
	}
	if ws.Folder != "" || ws.FolderRef != "" || ws.Mode != store.ModeCopy || ws.Machine != machine || len(ws.Folders) != 3 {
		t.Fatalf("workspace: %s", raw)
	}
	if resp, raw := do(t, e.req(t, "POST", "/api/v0/workspaces", strings.NewReader(`{"folders_of":{"workspace":"`+id+`"},"mode":"direct"}`))); resp.StatusCode != http.StatusBadRequest || !strings.Contains(raw, foldersOfSeveral) {
		t.Errorf("folders_of it: %d %s, want 400", resp.StatusCode, raw)
	}
	for i, n := range []ids.FolderName{"framework", "cockpit", "notes"} {
		if f := ws.Folders[i]; f.Name != n || f.FolderRef != refs[i] {
			t.Errorf("folder %d: %+v, want %s %s", i, f, n, refs[i])
		}
	}
}
