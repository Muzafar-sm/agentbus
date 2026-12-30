//go:build integration

package main

import (
	"encoding/json"
	"net/http"
	"os/exec"
	"strings"
	"testing"

	"github.com/staysup/agentbus/testchild"
)

// A real agentbus join, a process of its own, asks a real up to sign its
// machine in, and the request waits for the person. A request to join from a
// page on another origin is refused by the same up, with no
// Access-Control-Allow-Origin on its reply, and adds no waiting sign-in.
func TestJoinAcrossProcessesAndNoOtherOrigin(t *testing.T) {
	t.Parallel() // its own up, runner and data folders
	f := newUpFixture(t)
	up1, x := f.up(t, "up1")
	defer up1.stop(t)

	r, _ := http.NewRequest("POST", x.base+"/api/v0/runner/login",
		strings.NewReader(`{"name":"page","protocol":26,"capabilities":{"machine":"con_00000000000000aa"}}`))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", "https://example.com")
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("a request to join from another origin: %d, allow-origin %q", resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin"))
	}

	var out syncBuf
	cmd := exec.Command(f.bin, "join", x.base, "-name", "box")
	cmd.Env = append(ownEnv(t).Environ(), runnerHomeEnv+"="+t.TempDir())
	cmd.Stdout, cmd.Stderr = &out, &out
	testchild.Prepare(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(waited) }()
	testchild.Add("join", cmd.Process.Pid, waited, "")
	waitCode(t, &out)
	var list struct {
		Pending []struct{ ID, Name string } `json:"pending"`
	}
	code, raw := x.get("/api/v0/runners")
	if code != 200 || json.Unmarshal(raw, &list) != nil || len(list.Pending) != 1 || list.Pending[0].Name != "box" {
		t.Fatalf("waiting sign-ins: %d %s, want agentbus join's alone", code, raw)
	}
	if code, raw := x.post("/api/v0/runners/pending/"+list.Pending[0].ID+"/refuse", nil); code/100 != 2 {
		t.Fatalf("refuse: %d %s", code, raw)
	}
	<-waited
}
