package api

// The person's keys, and the plans of the tools' own logins: what the
// cockpit's Keys tab shows. Since 0.7.1 a model key is the secret
// model/<name> of control's secret store, set and removed through
// /api/v0/secrets (secrets.go); its old routes here answer 410 with where
// they went (keyRoutes), and api_keys reads whether each is set from the
// store. Since 0.6.11 a plan turn uses its tool's own
// login on the machine that runs it, and control holds no personal login:
// Connect and its routes are removed. A token file a Connect kept before is
// never read, never listed and never removed (keep data): it stays in
// control's data folder as it is. Each machine's login of each tool is
// in its runner's report (GET /api/v0/runners). Plan
// usage is read from the replies of turns on the tools' own logins, keyed by
// account, else by runner. They are at permissions, which a copy
// agent's key forbids by default. No reply ever holds a token or a key. The one exception is
// plan usage (GET /api/v0/plan-usage), which a turn token reads so an agent
// can plan around a limit: numbers, times and the vendor's word, nothing else.

import (
	"net/http"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/staysup/agentbus/credentials"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/policy"
)

// SubscriptionList is GET /api/v0/subscriptions.
type SubscriptionList struct {
	Subscriptions []SubscriptionState `json:"subscriptions" doc:"One per harness whose subscription can be connected here."`
	// APIKeys says, by name (openrouter included), whether each model key
	// is set: read from the secret store. Never a key.
	APIKeys map[string]KeyStatus `json:"api_keys" doc:"Whether each model key is set, by its name: anthropic (claude), openai (codex), gemini (agy), openrouter, and xai (the xai provider, for opencode). Each is the secret model/<name> of control's secret store, set with PUT /api/v0/secrets/model/<name> and listed, with its version, by GET /api/v0/secrets. Never a key."`
}

// KeyStatus is what may be shown of a model key: never the key.
type KeyStatus struct {
	Set   bool       `json:"set" doc:"The secret model/<name> is set on control. Its value is never sent."`
	SetAt *time.Time `json:"set_at,omitempty" doc:"When it was set."`
	// Unusable: a file is kept under the name that cannot be read.
	Unusable bool `json:"unusable,omitempty" doc:"A file is kept under the secret's name but cannot be read as a secret. Set it again."`
}

// SubscriptionState is one harness whose own login a plan turn uses, and
// its plan usage.
type SubscriptionState struct {
	Harness    string        `json:"harness" doc:"The harness, such as claude."`
	Usage      []PlanReading `json:"usage,omitempty" doc:"How much of the plan is used, per window, as the vendor said on the latest model reply of a turn on the tool's own login: one reading per account and window (an account on two machines is one reading), or per runner and window for a tool whose status names no account. Shortest window first. Absent until such a reply: claude and codex say it on each reply; agy says it on startup; other harnesses do not."`
	UsageKnown *bool         `json:"usage_known,omitempty" doc:"Whether plan usage is known: true when at least one window has been read on a turn on the tool's own login, false when none has (unknown, not unused)."`
}

// PlanReading is one window of a subscription's plan, from its latest
// plan.usage.
type PlanReading struct {
	Window        string     `json:"window" doc:"The vendor's name for the window: 5h or 7d for claude, primary or secondary for codex."`
	WindowMinutes int        `json:"window_minutes,omitempty" doc:"The window's length in minutes, such as 300 (5 hours) or 10080 (a week). Absent when the vendor did not say."`
	UsedPercent   float64    `json:"used_percent" doc:"How much of the window is used, 0 to 100. It can pass 100 when the plan is over its limit."`
	ResetsAt      *time.Time `json:"resets_at,omitempty" doc:"When the window resets, as the vendor says."`
	Status        string     `json:"status,omitempty" doc:"The vendor's own word for the window, such as allowed or rejected (claude)."`
	ReadAt        time.Time  `json:"read_at" doc:"When it was read. A reading is stored when it changes, and again every 10 minutes at most while calls keep it the same, so an older one means no call used the plan since. agy's is also read by each runner's probe (agy usage), so it stays recent while that runner runs."`
	Runner        string     `json:"runner,omitempty" doc:"The machine, by its id (con_ and 16 hex digits), whose turn's reply, or whose runner's probe of the tool's status command (agy usage), it was read from. A reading stored before 0.7.1 names the runner's sign-in id (run_...) as it was stored. Two machines on one account show one reading, the latest, under the runner that read it."`
}

// PlanUsageList is GET /api/v0/plan-usage: the plan usage of
// SubscriptionList and nothing else of it, so a turn token may read it.
type PlanUsageList struct {
	Subscriptions []SubscriptionUsage `json:"subscriptions" doc:"One per harness whose own login a plan turn uses, as in GET /api/v0/subscriptions."`
}

// SubscriptionUsage is one connected subscription's plan usage.
type SubscriptionUsage struct {
	Harness    string        `json:"harness" doc:"The harness, such as claude."`
	Usage      []PlanReading `json:"usage" doc:"How much of the plan is used, per window, as in GET /api/v0/subscriptions. Shortest window first. Empty until a reply of a turn on the tool's own login, or a runner's probe of its status command (agy), said it."`
	UsageKnown bool          `json:"usage_known" doc:"At least one window has been read. False means unknown, not unused."`
}

const noSubscriptions = "this service keeps no keys: it is not control"

// keysGone is the answer of the retired key route of the key named name:
// where the key went. Fixed words.
func keysGone(name string) string {
	n, _ := credentials.ModelKey(name)
	p := path.Join("/api/v0/secrets", n.String())
	return "this route was removed in 0.7.1: this key is now the secret " + n.String() + ". " +
		"Set it with PUT " + p + ` and the body {"value": "..."}, with If-None-Match: * for a new one or If-Match with its version; ` +
		"remove it with DELETE " + p + "; GET /api/v0/secrets lists what is set. A key set here before 0.7.1 is not read: set it again"
}

const keysGoneDoc = "Removed in 0.7.1. It answers 410, whatever is sent, with one line saying what to use instead, and reads no body. " +
	"A model key is now the secret model/<name> of control's secret store: PUT /api/v0/secrets/model/<name> sets it and DELETE removes it. " +
	"A key kept here before 0.7.1 is not read: set it again there."

// The keys are the owner's, so every route of them is run.ActAdmin, the
// reads too. Plan usage is a route of its own rather than a filtered copy of
// the list, so each route has one action and one reply shape, whoever calls
// it.
var subscriptionRoutes = []route{
	{method: "GET", path: "/api/v0/plan-usage", op: "listPlanUsage", level: policy.Read, in: inNone,
		tag:     "Settings",
		summary: "List plan usage",
		doc: "How much of each tool's plan is used, per window, with when each window resets and the vendor's word for it, as read from the replies of turns on the tool's own login: the usage of GET /api/v0/subscriptions and nothing else of it. " +
			"A turn token reads it too, so an agent can see whether a plan is near its 5-hour or weekly limit before it asks that agent for work. " +
			"No login, token, key or account is in it.",
		replies: []reply{ok(200, PlanUsageList{}, "The usage."), fail(404, noSubscriptions)},
		serve:   plain((*API).listPlanUsage)},
	{method: "GET", path: "/api/v0/subscriptions", op: "listSubscriptions", level: policy.Permissions, in: inNone,
		tag:     "Settings",
		summary: "List keys and plans",
		doc: "What the Keys tab shows from control: whether each model key is set (api_keys, read from the secret store: the secret model/<name>, set with PUT /api/v0/secrets/model/<name>), and for each harness whose own login a plan turn uses, how much of its plan is used (usage, with usage_known false when no reading has come yet). " +
			"Since 0.6.11 a plan turn uses its tool's own login on the machine that runs it. Whether each tool is logged in on each machine is in GET /api/v0/runners (login, per CLI, per runner): yes, no, ineligible or unknown. A plan turn on a machine where its tool is not logged in, or logged in with an account its vendor says is not eligible, ends failed with a sentence that says what to do there. Plan usage comes from the tool's model calls, and for agy also from its status command (agy usage), which each runner runs on its own probe schedule. Control holds no personal login, and never reads, lists or removes a token file a Connect kept before 0.6.11.",
		replies: []reply{ok(200, SubscriptionList{}, "The keys and plans."), fail(404, noSubscriptions)},
		serve:   plain((*API).listSubscriptions)},
}

// keyRoutes are PUT and DELETE /api/v0/subscriptions/<name>/key for each
// model key, retired in 0.7.1: each answers 410 with where the key went
// (keysGone), so an older cockpit or a note that names them learns the new
// route. No body is read: a key sent to one goes nowhere.
func keyRoutes() []route {
	var out []route
	gone := []reply{fail(http.StatusGone, "Removed: a model key is the secret model/<name> (PUT /api/v0/secrets/model/<name>). error says what to call instead.")}
	for _, name := range credentials.KeyNames {
		op, p := keyOp(name), path.Join("/api/v0/subscriptions", name, "key")
		out = append(out, route{method: "PUT", path: p, op: "set" + op + "Key", level: policy.Permissions, in: inNone,
			tag:     "Settings",
			summary: "Set a model key (removed)",
			doc:     keysGoneDoc,
			replies: gone,
			serve:   keysRetired(name)},
			route{method: "DELETE", path: p, op: "remove" + op + "Key", level: policy.Permissions, in: inNone,
				tag:     "Settings",
				summary: "Remove a model key (removed)",
				doc:     keysGoneDoc,
				replies: gone,
				serve:   keysRetired(name)})
	}
	return out
}

// keysRetired answers the retired key route of the key named name.
func keysRetired(name string) func(*API, http.ResponseWriter, *http.Request, string) {
	return func(_ *API, w http.ResponseWriter, _ *http.Request, _ string) {
		writeError(w, http.StatusGone, keysGone(name))
	}
}

// keyOp is name as it goes in an operationId: OpenRouter, Anthropic.
func keyOp(name string) string {
	if name == credentials.AccessOpenRouter {
		return "OpenRouter"
	}
	if name == credentials.KeyOpenAI {
		return "OpenAI"
	}
	return strings.ToUpper(name[:1]) + name[1:]
}

// planHarnesses are the harnesses whose own login a plan turn uses
// (harness.Offers subscription), in registry order.
func (a *API) planHarnesses() []string {
	var out []string
	for _, h := range harness.All() {
		if harness.Offers(h.Info(), harness.Subscription) {
			out = append(out, h.Info().Name)
		}
	}
	return out
}

func (a *API) listSubscriptions(w http.ResponseWriter, r *http.Request) {
	m := a.cfg.Subscriptions
	if m == nil {
		writeError(w, http.StatusNotFound, noSubscriptions)
		return
	}
	out := SubscriptionList{Subscriptions: []SubscriptionState{}}
	plans := a.planUsage()
	for _, h := range a.planHarnesses() {
		s := SubscriptionState{Harness: h}
		s.Usage = usageOf(plans, h)
		known := len(s.Usage) > 0
		s.UsageKnown = &known
		out.Subscriptions = append(out.Subscriptions, s)
	}
	// Each model key's status, from the secret store. A secret that cannot
	// be read shows as not set: a turn then says why. openrouter is one of
	// the names, so it is in api_keys like the rest.
	out.APIKeys = map[string]KeyStatus{}
	for _, name := range credentials.KeyNames {
		out.APIKeys[name] = a.keyStatus(name)
	}
	writeJSON(w, http.StatusOK, out)
}

// keyStatus is whether the model key named name is set, read from the
// secret store: never the key.
func (a *API) keyStatus(name string) KeyStatus {
	n, err := credentials.ModelKey(name)
	if err != nil || a.cfg.Secrets == nil {
		return KeyStatus{}
	}
	st, err := a.cfg.Secrets.Status(n)
	switch {
	case err != nil:
		return KeyStatus{}
	case st.Unusable:
		return KeyStatus{Unusable: true}
	case !st.Set:
		return KeyStatus{}
	}
	at := st.SetAt
	return KeyStatus{Set: true, SetAt: &at}
}

// listPlanUsage is the usage of listSubscriptions and nothing else of it.
func (a *API) listPlanUsage(w http.ResponseWriter, r *http.Request) {
	if a.cfg.Subscriptions == nil {
		writeError(w, http.StatusNotFound, noSubscriptions)
		return
	}
	out := PlanUsageList{Subscriptions: []SubscriptionUsage{}}
	plans := a.planUsage()
	for _, h := range a.planHarnesses() {
		u := usageOf(plans, h)
		if u == nil {
			u = []PlanReading{}
		}
		out.Subscriptions = append(out.Subscriptions, SubscriptionUsage{Harness: h, Usage: u, UsageKnown: len(u) > 0})
	}
	writeJSON(w, http.StatusOK, out)
}

// planUsage is the latest plan.usage per vendor, subscription and window.
// A record that cannot be read shows no usage: the listing still answers.
func (a *API) planUsage() []event.Event {
	if a.cfg.Store == nil {
		return nil
	}
	evs, err := a.cfg.Store.PlanUsage()
	if err != nil {
		return nil
	}
	return evs
}

// usageOf is harness's readings among plans of turns on the tool's own login,
// shortest window first. A reading of a token control kept before 0.6.11
// (one with a connection) is left out: that token is no longer used.
func usageOf(plans []event.Event, harness string) []PlanReading {
	var out []PlanReading
	for _, e := range plans {
		p := e.Plan
		if p.Subscription != harness || p.Connection != "" {
			continue
		}
		out = append(out, PlanReading{Window: p.Window, WindowMinutes: p.WindowMinutes, UsedPercent: p.UsedPercent,
			ResetsAt: p.ResetsAt, Status: p.Status, ReadAt: e.Time, Runner: p.Runner})
	}
	sort.SliceStable(out, func(i, j int) bool {
		mi, mj := out[i].WindowMinutes, out[j].WindowMinutes
		if (mi == 0) != (mj == 0) {
			return mj == 0
		}
		return mi < mj
	})
	return out
}
