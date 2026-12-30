//go:build integration

package main

// What work cost, across processes: a runner in its own process runs a turn,
// control prices its calls as they arrive, and GET /api/v0/costs sums them
// from control's record, the same by each thing it is summed by.

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestXProcCostsAreSummedFromTheRecord(t *testing.T) {
	t.Parallel()
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		model := "claude-opus-5-6"
		if strings.Contains(string(b), "not on sale") {
			model = "claude-unpriced-9"
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"type":"message","model":"`+model+`","role":"assistant","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn",`+
			`"usage":{"input_tokens":100000,"output_tokens":10000,"service_tier":"standard"}}`)
	}))
	t.Cleanup(vendor.Close)
	folder := t.TempDir()
	x := startServerEnv(t, []string{"AGENTBUS_TEST_UPSTREAM=" + vendor.URL}, "claude")
	x.setAgentEnv("AGENTBUS_TEST_UPSTREAM="+vendor.URL, "CLAUDE_CODE_OAUTH_TOKEN=sk-ant-oat01-FAKE-0123456789", "ABTEST_FAKE_AUTH_EXIT=0",
		`ABTEST_FAKE_BODIES={"*":["{\"model\":\"claude-opus-5-6\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}","{\"model\":\"claude-opus-5-6\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"},{\"role\":\"assistant\",\"content\":\"hi\"},{\"role\":\"user\",\"content\":\"not on sale\"}]}"]}`)
	x.addRunner("r", folder)
	agent := saveAgentOf(t, x, "Coster", "direct")
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": agent, "folder_ref": fs[0].Ref, "machine": fs[0].Machine, "prompt": "hi"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("start: %d %+v", code, st)
	}
	waitFor(t, "the turn ends", func() bool { s, _ := x.turnOf(st.Turn); return s == "completed" || s == "failed" })

	var saved struct {
		KeyID string `json:"key_id"`
	}
	if code, b := x.get("/api/v0/agents/" + agent); code != 200 || json.Unmarshal(b, &saved) != nil || saved.KeyID == "" {
		t.Fatalf("the agent: %d %s", code, b)
	}
	type sum struct {
		CostUSD         *float64 `json:"cost_usd"`
		CostComplete    bool     `json:"cost_complete"`
		Calls           int      `json:"calls"`
		NotCountedCalls int      `json:"not_counted_calls"`
		NotCounted      []struct {
			Model, Why string
			Calls      int
		} `json:"not_counted"`
	}
	type list struct {
		Total sum `json:"total"`
		Costs []struct {
			ID, Name string
			sum
		} `json:"costs"`
	}
	read := func(by string) (l list) {
		code, b := x.get("/api/v0/costs?by=" + by)
		if code != 200 || json.Unmarshal(b, &l) != nil {
			t.Fatalf("costs by %s: %d %s", by, code, b)
		}
		return l
	}
	waitFor(t, "both calls in control's record", func() bool { return read("turn").Total.Calls >= 2 })
	// 100,000 in at $4 and 10,000 out at $20 a million: $0.60. The other
	// model has no price.
	good := func(what string, s sum) {
		if s.CostUSD == nil || math.Abs(*s.CostUSD-0.6) > 1e-9 || s.CostComplete || s.Calls != 2 || s.NotCountedCalls != 1 ||
			len(s.NotCounted) != 1 || s.NotCounted[0].Model != "claude-unpriced-9" || s.NotCounted[0].Why != "no_price" {
			b, _ := json.Marshal(s)
			t.Errorf("%s: %s, want $0.60 of 2 calls, 1 not counted", what, b)
		}
	}
	for by, id := range map[string]string{"turn": st.Turn, "session": st.Session, "agent": agent, "acting_key": saved.KeyID, "starting_key": ""} {
		l := read(by)
		good(by+"'s total", l.Total)
		if len(l.Costs) != 1 || (id != "" && l.Costs[0].ID != id) {
			t.Errorf("by %s: %+v, want one row of %s", by, l.Costs, id)
			continue
		}
		good(by, l.Costs[0].sum)
		switch by {
		case "agent":
			if l.Costs[0].Name != "Coster" {
				t.Errorf("the agent's name is %q", l.Costs[0].Name)
			}
		case "starting_key":
			// The person's key, not the agent's.
			if !strings.HasPrefix(l.Costs[0].ID, "key_") || l.Costs[0].ID == saved.KeyID || l.Costs[0].Name == "" {
				t.Errorf("the starting key's row: %+v", l.Costs[0])
			}
		}
	}
}
