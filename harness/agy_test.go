package harness

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func agySettingsOf(t *testing.T, a []string) (allowNonWorkspace bool, allow, deny []string) {
	t.Helper()
	i := slices.Index(a, "--settings")
	if i < 0 || i+1 >= len(a) {
		t.Fatalf("no --settings in %q", a)
	}
	var s struct {
		AllowNonWorkspaceAccess *bool `json:"allowNonWorkspaceAccess"`
		Permissions             struct {
			Allow []string `json:"allow"`
			Deny  []string `json:"deny"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal([]byte(a[i+1]), &s); err != nil || s.AllowNonWorkspaceAccess == nil || s.Permissions.Allow == nil {
		t.Fatalf("settings %s: %v", a[i+1], err)
	}
	return *s.AllowNonWorkspaceAccess, s.Permissions.Allow, s.Permissions.Deny
}

func TestAgyArgs(t *testing.T) {
	h := agy{}
	edit := Writes{Edit: []string{"/w/f"}, Protect: []string{"/w/f/policy.toml"}}
	for _, c := range []struct {
		name        string
		t           Turn
		allow, deny []string
	}{
		{"edits", Turn{Writes: edit},
			[]string{"mcp(*)", "write_file(/w/f)", "edit_file(/w/f)", "command(*)"},
			[]string{"write_file(/w/f/policy.toml)", "edit_file(/w/f/policy.toml)"}},
		{"no edit folder", Turn{},
			[]string{"mcp(*)", "command(*)"}, []string{"write_file(*)", "edit_file(*)"}},
	} {
		c.t.Prompt = "--model x"
		a := h.Args(c.t)
		off, allow, deny := agySettingsOf(t, a)
		if off || !slices.Equal(allow, c.allow) || !slices.Equal(deny, c.deny) {
			t.Errorf("%s: allowNonWorkspace %t allow %q deny %q", c.name, off, allow, deny)
		}
		if a[len(a)-1] != "--print=--model x" || slices.Contains(a, "--model") {
			t.Errorf("%s: the prompt is not --print's own value: %q", c.name, a)
		}
	}
	a := h.Args(Turn{ResumeID: "4305987f-0c94-4f18-b670-820084213439", Model: "gemini-3.8-flash-medium", Prompt: "hi"})
	want := []string{"--conversation", "4305987f-0c94-4f18-b670-820084213439", "--model", "gemini-3.8-flash-medium", "--print=hi"}
	if !slices.Equal(a[len(a)-5:], want) || a[0] != "--output-format" || a[1] != "json" {
		t.Errorf("resume: %q", a)
	}
}

// The one object --output-format json prints (agy 1.5.5, 2026-11-11).
func TestAgyResumeID(t *testing.T) {
	h := agy{}
	line := `{"conversation_id":"4305987f-0c94-4f18-b670-820084213439","status":"SUCCESS","response":"pong\n","duration_seconds":3.07,"num_turns":1}`
	if got := h.ResumeID([]byte(line), ""); got != "4305987f-0c94-4f18-b670-820084213439" {
		t.Errorf("id %q", got)
	}
	failed := `{"conversation_id":"","status":"ERROR","response":"","error":"authentication failed or timed out"}`
	if got := h.ResumeID([]byte(failed), "keep"); got != "keep" {
		t.Errorf("a failed turn changed the id: %q", got)
	}
	for _, l := range []string{`{"conversation_id":"-x","status":"SUCCESS"}`, `{"conversation_id":"abc"}`, `pong`} {
		if got := h.ResumeID([]byte(l), ""); got != "" {
			t.Errorf("%s: id %q", l, got)
		}
	}
}

func TestAgyUnkept(t *testing.T) {
	h := agy{}
	// Subagents are off on every turn: agy cannot keep it, so it runs, and
	// each turn records that it was not kept.
	if got := Unkept(h); len(got) != 1 || got[0] != AgySubagentsUnkept {
		t.Errorf("unkept = %q", got)
	}
	for _, o := range All() {
		if o.Info().Name != "agy" && len(Unkept(o)) != 0 {
			t.Errorf("%s records %q as unkept", o.Info().Name, Unkept(o))
		}
	}
}

// agy reads its folder's AGENTS.md and GEMINI.md, and is never given them
// again; a turn's hint has no place in it.
func TestAgyContext(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	h := agy{}
	if !h.Native(root, "AGENTS.md") || !h.Native(root, "GEMINI.md") || h.Native(root, "CLAUDE.md") {
		t.Error("Native")
	}
	if h.OwnInstructions(nil, "/w") == "" {
		t.Error("a hint would be given")
	}
	if env, args := h.Wire("http://127.0.0.1:8787/s/a/t/b"); len(args) != 0 || !slices.Equal(env, []string{"CLOUD_CODE_URL=http://127.0.0.1:8787/s/a/t/b"}) {
		t.Errorf("wire %q %q", env, args)
	}
	if Offers(h.Info(), OpenRouter) || !Offers(h.Info(), API) || !Offers(h.Info(), "") {
		t.Error("access")
	}
}

// On a Gemini API key, agy gets the placeholder as GEMINI_API_KEY and the
// service as GOOGLE_GEMINI_BASE_URL, and its settings for the run name the
// gemini provider; on any other access they do not.
func TestAgyAPIKey(t *testing.T) {
	h := agy{}
	env, args := h.WireAPI(APIWire{Base: "http://127.0.0.1:9/s/x/t/t_1/key/agy", Placeholder: "abt_placeholder", Model: "m"})
	if len(args) != 0 || !slices.Equal(env, []string{"GOOGLE_GEMINI_BASE_URL=http://127.0.0.1:9/s/x/t/t_1/key/agy", "GEMINI_API_KEY=abt_placeholder"}) {
		t.Errorf("wire %q %q", env, args)
	}
	for access, want := range map[string]bool{API: true, Subscription: false, "": false} {
		a := h.Args(Turn{Access: access, Prompt: "hi"})
		if got := strings.Contains(a[3], `"modelProvider":"gemini"`); a[2] != "--settings" || got != want {
			t.Errorf("access %q: %q", access, a)
		}
	}
	if k := h.Info().APIKey; k == nil || k.Name != "gemini" || k.Header != "X-Goog-Api-Key" || k.Format != FormatGemini {
		t.Errorf("APIKey %+v", k)
	}
}

// On its own login agy is pointed at the service by CLOUD_CODE_URL alone,
// and reads its own login where agy keeps it: the entry names its macOS
// Keychain item, as data, and nothing of agy's login is ever written by
// AgentBus (0.6.11).
func TestAgyOwnLogin(t *testing.T) {
	h := agy{}
	env, args := h.Wire("http://127.0.0.1:9/s/x/t/t_1")
	if !slices.Equal(env, []string{"CLOUD_CODE_URL=http://127.0.0.1:9/s/x/t/t_1"}) || len(args) != 0 {
		t.Fatalf("%q %q", env, args)
	}
	if i := h.Info(); !slices.Equal(i.Keychain, []string{"gemini"}) || i.Leftover != "agy-home" || !Offers(i, Subscription) {
		t.Fatalf("%+v", i)
	}
}

// agy usage --json, each shape as agy 1.5.25 printed it on 2026-12-07
// (readAgyUsage): the descriptions are cut, nothing else changed. It names
// no account.
const agyUsageSignedIn = `{"conversation_id":"","status":"SUCCESS","response":"Gemini Models\tWeekly Limit Remaining\t95%\t2026-12-13T22:51:26Z\n","duration_seconds":0,"num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0},"command":{"name":"usage","data":{"description":"Within each group, models share a weekly limit.","groups":[{"name":"Gemini Models","description":"Models within this group: Gemini 4 Hydrogen","buckets":[{"id":"gemini-weekly","name":"Weekly Limit Remaining","description":"You have used some of your weekly limit, it will fully refresh in 6 days, 14 hours.","window":"weekly","remaining_fraction":0.9496623873710632,"reset_time":"2026-12-13T22:51:26Z"}]}]}}}
`

func TestAgyUsageShapes(t *testing.T) {
	reset := time.Date(2026, 12, 13, 22, 51, 26, 0, time.UTC)
	for name, c := range map[string]struct {
		out  StatusOutput
		want LoginState
	}{
		"signed in": {StatusOutput{Stdout: agyUsageSignedIn}, LoginYes},
		// A home with no sign-in; no network call.
		"signed out": {StatusOutput{Stderr: "Error: Please sign in to view account usage. Launch the CLI without arguments to sign in.\n", Code: 1}, LoginNo},
		// Google's loadCodeAssist with ineligibleTiers, as a local listener
		// served it: the reason, then the link to verify.
		"not eligible": {StatusOutput{Stderr: "Error: Eligibility check failed: Your current account is not eligible for Antigravity, because it is not currently available in your location.\n\nPlease verify your account in your browser to continue:\nhttps://example.invalid/verify\n", Code: 1}, LoginIneligible},
		// The 2026-12-06 wording, as he read it.
		"not eligible, verify": {StatusOutput{Stderr: "Error: Eligibility check failed: Your current account is not eligible for Antigravity. Verify your account ...\n", Code: 1}, LoginIneligible},
		// The eligibility call failed: nothing said of the login.
		"call failed": {StatusOutput{Stderr: "Error: Eligibility check failed: request failed with empty body (code 404)\n", Code: 1}, LoginUnknown},
		"other exit":  {StatusOutput{Code: 2}, LoginUnknown},
		"timeout":     {StatusOutput{Code: -1}, LoginUnknown},
	} {
		got := readAgyUsage(c.out)
		if got.Login != c.want {
			t.Errorf("%s: login %q, want %q", name, got.Login, c.want)
		}
		if c.want != LoginYes && got.Plan != nil {
			t.Errorf("%s: plan %+v on a login not yes", name, got.Plan)
		}
	}
	got := readAgyUsage(StatusOutput{Stdout: agyUsageSignedIn})
	if len(got.Plan) != 1 {
		t.Fatalf("plan: %+v", got.Plan)
	}
	p := got.Plan[0]
	if p.Window != "gemini-weekly" || p.WindowMinutes != 10080 || p.UsedPercent != 5 || p.ResetsAt == nil || !p.ResetsAt.Equal(reset) || !p.ReadAt.IsZero() {
		t.Fatalf("reading: %+v", p)
	}
	// Not JSON, or a bucket with no fraction: no reading, still logged in.
	if got := readAgyUsage(StatusOutput{Stdout: "Gemini Models\tWeekly Limit Remaining\t95%\n"}); got.Login != LoginYes || got.Plan != nil {
		t.Fatalf("text output: %+v", got)
	}
	if got := readAgyUsage(StatusOutput{Stdout: `{"command":{"data":{"groups":[{"buckets":[{"id":"x-5h"},{"id":"x-5h","remaining_fraction":1.5}]}]}}}`}); len(got.Plan) != 1 || got.Plan[0].UsedPercent != 0 || got.Plan[0].WindowMinutes != 300 {
		t.Fatalf("partial buckets: %+v", got)
	}
}

// agy's status command is agy usage, read by its entry; it fits the probe
// interval (TestProbeWorstFitsTheInterval) with its longer timeout.
func TestAgyStatusEntry(t *testing.T) {
	info := agy{}.Info()
	if !slices.Equal(info.StatusArgs, []string{"usage", "--json"}) || info.ReadStatus == nil || info.StatusTimeout <= ProbeTimeout {
		t.Fatalf("%v %v", info.StatusArgs, info.StatusTimeout)
	}
	if info.Plan == nil || info.Plan.Vendor != "gemini" || len(info.Plan.Account) != 0 {
		t.Fatalf("plan: %+v", info.Plan)
	}
}
