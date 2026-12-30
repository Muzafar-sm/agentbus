package api

// GET /api/v0/harnesses: the programs an agent can run on, which the runners
// find, their versions, whether each is signed in, and the access and models
// each offers. Each runner probes its own machine and reports it (package
// runner, queue.Capabilities); this service never runs an agent's program to
// answer. The "+ Agent" form reads it.

import (
	"context"
	"net/http"
	"time"

	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/queue"
)

// HarnessReportWait bounds how long GET /api/v0/harnesses waits for a runner
// that has enrolled but not yet reported its first probe, as just after
// agentbus up starts.
const HarnessReportWait = 15 * time.Second

// Harness is one harness in GET /api/v0/harnesses.
type Harness struct {
	Name     string `json:"name" doc:"The harness, as an agent names it, such as claude or codex. Planned harnesses are listed too, with disabled set."`
	Label    string `json:"label" doc:"Its name for a screen, such as Claude Code."`
	Disabled bool   `json:"disabled,omitempty" doc:"True when no agent can be saved on it yet, as for a planned harness. It is not probed."`
	Found    bool   `json:"found" doc:"The binary is on the PATH of a runner seen in the last minute."`
	Version  string `json:"version,omitempty" doc:"From <bin> --version, on the first runner that found it (the newest seen). Absent when not found or not shaped like a version."`
	SignedIn *bool  `json:"signed_in,omitempty" doc:"Login on the same runner as a yes or no: true for yes, false for no, absent for unknown. Kept beside login through 0.6.x; it goes in 0.7.0."`
	Login    string `json:"login,omitempty" doc:"yes, no, ineligible or unknown, on the same runner: runners[] says each runner's, with since and reason. Absent when not found."`
	// Runners: what each runner reported of it.
	Runners []RunnerHarness `json:"runners" doc:"What each runner seen in the last minute reported of this harness, newest seen first. Empty when none did."`
	// Access lists every kind of access, in the order a form shows them.
	Access []AccessOption `json:"access" doc:"Each way the harness can reach a model, in the order a form shows them."`
	// AlwaysOff is the registry's Info.AlwaysOff, as data for the Agents tab.
	AlwaysOff []AlwaysOff `json:"always_off" doc:"What of the harness's own AgentBus turns off on every turn. No setting changes it. Empty when it turns nothing off."`
	// Tools is the registry's Info.ToolServer.
	// UsesLogin is harness.UsesLogin of its registry entry.
	UsesLogin bool `json:"uses_login" doc:"True when an agent on it can use the tool's own login on the machine that runs the turn (an access whose uses_login is true). False: it has no login to sign in to, as OpenCode, which runs on a key, and the shell, which reaches no model: a client shows no sign-in for it, and runners[].login reads unknown with reason no_login."`
	// ForAgents is false for a harness with no model (Info.NoModel).
	ForAgents bool `json:"for_agents" doc:"True when an agent can be saved on it. False for the shell, which runs commands and reaches no model: a turn names it (run_command runs one), and no agent is saved on it."`
	Tools     bool `json:"tools" doc:"True when its turns get AgentBus's tools (ask_agent, run_command, call_api), the only way an agent reaches AgentBus. False: its turns still answer and their replies reach whoever asked, but they cannot ask, review or read the record, so it cannot be a reviewer."`
}

// AlwaysOff is one thing of a harness's own that every turn has off.
type AlwaysOff struct {
	What string `json:"what" doc:"What is off, in a few plain words, such as subagents."`
	Why  string `json:"why" doc:"One plain sentence for a screen that names the harness and says how it stands, such as that it cannot turn them off."`
	Can  bool   `json:"can" doc:"True when the harness turns it off on each turn. False when it has no way to: its turns run with it on, and each turn.started says so in unkept."`
}

// alwaysOff is info's AlwaysOff for the API, never nil.
func alwaysOff(info harness.Info) []AlwaysOff {
	out := make([]AlwaysOff, len(info.AlwaysOff))
	for i, o := range info.AlwaysOff {
		out[i] = AlwaysOff{What: o.Name, Why: o.Note, Can: o.Kept}
	}
	return out
}

// AccessOption is one way a harness reaches a model.
type AccessOption struct {
	Kind      string   `json:"kind" doc:"subscription: the tool's own login on the machine that runs the turn (runners[].login says where it is logged in). openrouter, api or a provider's name such as xai: a key set on the Keys tab."`
	Label     string   `json:"label" doc:"Its name for a screen."`
	Disabled  bool     `json:"disabled,omitempty" doc:"True when an agent cannot use it yet, as openrouter for agy."`
	Models    []string `json:"models" doc:"Models to offer. A new subscription agent names none, so the harness picks its own; an OpenRouter one starts with the first. An agent may name another one when any_model is true."`
	AnyModel  bool     `json:"any_model,omitempty" doc:"True when any model name is accepted: an OpenRouter model id, or for a subscription any name its account may offer. A model the vendor refuses fails the turn with the vendor's own words."`
	UsesLogin bool     `json:"uses_login" doc:"True when this access is the tool's own login on the machine that runs the turn (kind subscription, not disabled): runners[].login says where it is signed in. False: a key or no model, with no login to sign in to."`
	KeyEnv    string   `json:"key_env,omitempty" doc:"For openrouter: the variable a new agent's CLI reads its key from unless it names another. It holds only a placeholder: control's relay adds the key, the secret model/openrouter, and api_keys.openrouter in GET /api/v0/subscriptions says whether it is set."`
	KeyName   string   `json:"key_name,omitempty" doc:"For api and a provider: the key it uses: the secret model/{key_name} (PUT /api/v0/secrets/model/{key_name}): anthropic, openai, gemini or xai. GET /api/v0/secrets, or api_keys in GET /api/v0/subscriptions, says whether it is set."`
}

// RunnerHarness is one runner's report of one harness.
type RunnerHarness struct {
	Runner   string `json:"runner" doc:"The machine's id (con_ and 16 hex digits), as GET /api/v0/runners names it."`
	Name     string `json:"name" doc:"The runner's name."`
	Found    bool   `json:"found" doc:"The binary is on that runner's PATH."`
	Version  string `json:"version,omitempty" doc:"From <bin> --version there."`
	SignedIn *bool  `json:"signed_in,omitempty" doc:"Login as a yes or no: true for yes, false for no, absent for unknown. Kept beside login through 0.6.x; it goes in 0.7.0."`
	LoginReading
}

// HarnessList is the answer to GET /api/v0/harnesses.
type HarnessList struct {
	Harnesses []Harness `json:"harnesses"`
}

func (a *API) listHarnesses(w http.ResponseWriter, r *http.Request) {
	if !noBody(w, r) {
		return
	}
	// Wait for a runner just started, then read the rows from the runners'
	// reports (runnerReports): this list is a view of their harnesses
	// sections, of the runners online that have reported.
	if _, err := a.reportedRunners(r.Context()); err != nil {
		a.internal(w)
		return
	}
	reports, _, err := a.runnerReports(r)
	if err != nil {
		a.internal(w)
		return
	}
	var runners []RunnerInfo
	for _, rn := range reports {
		if rn.Online && rn.ReportedAt != nil {
			runners = append(runners, rn)
		}
	}
	list := make([]Harness, 0, len(harness.All())+len(harness.Planned()))
	for _, h := range harness.All() {
		info := h.Info()
		ag := Harness{Name: info.Name, Label: info.Label, Access: accessOptions(info), Runners: []RunnerHarness{}, AlwaysOff: alwaysOff(info), Tools: info.ToolServer,
			UsesLogin: harness.UsesLogin(info), ForAgents: !info.NoModel}
		for _, rn := range runners {
			for _, row := range rn.Harnesses {
				if row.Name != info.Name {
					continue
				}
				ag.Runners = append(ag.Runners, RunnerHarness{Runner: rn.ID, Name: rn.Name, Found: row.Found,
					Version: row.Version, SignedIn: row.SignedIn, LoginReading: row.LoginReading})
				if row.Found && !ag.Found {
					ag.Found, ag.Version, ag.SignedIn, ag.Login = true, row.Version, row.SignedIn, row.Login
				}
			}
		}
		// Whether a key is set is answered only by GET /api/v0/subscriptions
		// (api_keys for a stored key, env_keys for an agent's key_env); this
		// view names the key (key_name) and the variable (key_env), not its
		// state.
		list = append(list, ag)
	}
	for _, p := range harness.Planned() {
		list = append(list, Harness{Name: p.Name, Label: p.Label, Disabled: true, Access: []AccessOption{}, Runners: []RunnerHarness{}, AlwaysOff: alwaysOff(p), Tools: p.ToolServer,
			UsesLogin: harness.UsesLogin(p), ForAgents: !p.NoModel})
	}
	writeJSON(w, http.StatusOK, HarnessList{list})
}

// reportedRunners are the runners seen within queue.RunnerFresh that have
// reported their CLIs, newest seen first. While a runner so seen has not
// reported yet, it waits for that report, up to HarnessReportWait; a runner
// of an older protocol, which never will, is not waited for.
func (a *API) reportedRunners(ctx context.Context) ([]queue.Runner, error) {
	if a.cfg.Queue == nil {
		return nil, nil
	}
	deadline := a.cfg.Now().Add(HarnessReportWait)
	for {
		all, err := a.cfg.Queue.Runners(queue.DefaultTeam)
		if err != nil {
			return nil, err
		}
		var out []queue.Runner
		waiting := false
		now := a.cfg.Now()
		for _, rn := range all {
			if now.Sub(rn.Seen) > queue.RunnerFresh {
				continue
			}
			if rn.Reported.IsZero() || rn.Caps == nil {
				waiting = waiting || rn.Protocol == 0
				continue
			}
			out = append(out, rn)
		}
		if !waiting || len(out) > 0 || !a.cfg.Now().Before(deadline) {
			return out, nil
		}
		select {
		case <-ctx.Done():
			return out, nil
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// accessOptions is what a harness offers (harness.Info.Access). An
// OpenRouter key is read from agents.DefaultKeyEnv unless an agent names
// another variable.
func accessOptions(info harness.Info) []AccessOption {
	out := make([]AccessOption, len(info.Access))
	for i, ac := range info.Access {
		out[i] = AccessOption{Kind: ac.Kind, Label: ac.Label, Disabled: ac.Disabled, Models: ac.Models, AnyModel: ac.AnyModel, UsesLogin: ac.UsesLogin()}
		if ac.Kind == harness.OpenRouter {
			out[i].KeyEnv = agents.DefaultKeyEnv
		}
		if ac.Kind == harness.API && info.APIKey != nil {
			out[i].KeyName = info.APIKey.Name
		}
		if p, ok := harness.ProviderOf(ac.Kind); ok {
			out[i].KeyName = p.Key
		}
	}
	return out
}

// envSet says whether the environment variable name is set (non-empty) where
// control runs. Names only; the value is never read out. GET /api/v0/subscriptions
// uses it to answer "is a key available from the environment" (env_keys).
func (a *API) envSet(name string) bool {
	return a.cfg.Getenv != nil && name != "" && a.cfg.Getenv(name) != ""
}

// FolderList is the answer to GET /api/v0/folders.
type FolderList struct {
	Folders []queue.RunnerFolder `json:"folders" doc:"Each folder a runner reported, newest report first."`
}

// listFolders serves GET /api/v0/folders: the folders section of every
// runner's report (runnerReports), each machine's folder once, from the
// runner seen last.
func (a *API) listFolders(w http.ResponseWriter, r *http.Request) {
	if !noBody(w, r) {
		return
	}
	reports, _, err := a.runnerReports(r)
	if err != nil {
		a.internal(w)
		return
	}
	sections := make([][]queue.RunnerFolder, len(reports))
	for i, rn := range reports {
		sections[i] = rn.Folders
	}
	writeJSON(w, http.StatusOK, FolderList{queue.UniqueFolders(sections)})
}
