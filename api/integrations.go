package api

// /api/v0/integrations: the integrations block (package integration). An
// integration is another service a turn reaches through the tools edge on
// control, with a secret control adds and the turn never holds. It is added from
// a package, which fixes where its calls go: an ordinary line of the caller's
// key, createIntegration on Integration::<name>. Its secret is its setting, set
// with PUT /api/v0/secrets/integration/<name> (secrets.go), which adds nothing.
//
// Its MCP tools are served as <integration>_<tool> beside AgentBus's own
// (run kind integration). Its HTTP form, a request/response API, is passed
// through at /api/v0/integrations/{id}/http/{path}. Its git form is passed
// through at /api/v0/integrations/{id}/git/{path}, streamed and unread
// (integrationgit.go). No integration gets an adapter of its own.
//
// Who may call them: policy.Decide only, over the caller's key and every key
// above it. The action is use on Integration::<name>, at the level of the call's
// kind, which is the package's word (integration.Level): useOf. The tool list asks
// the same about each tool. A call is let through or refused at once: nothing is
// held for a person, and no rule of Settings is read.
//
// An integration whose server is on a runner's machine (integration.Record.Local)
// is called by the runner of the turn that asks (LocalCall, jobs/localcall.go),
// after the same decision and the same record; a caller with no turn has no
// runner, and is refused. Its tools are read as a turn that may use it first
// lists its own (readLocalTools), so an add asks no machine.
//
// Each call that leaves is recorded integration.requested before it leaves
// and integration.completed once answered: who called, names, kind, the
// repository where there is one, secret name and version, status, time and
// size, never a header, an input or an answer.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/staysup/agentbus/credentials"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/integration"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/packages"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/toolreg"
)

// IntegrationList is GET /api/v0/integrations.
type IntegrationList struct {
	Integrations []IntegrationView    `json:"integrations" doc:"Every integration control keeps, by name, each with whether it is ready."`
	Packages     []IntegrationPackage `json:"packages" doc:"The integration packages not added yet: one for each integration a person can add. A package leaves this list once its integration is in integrations."`
}

// IntegrationState is whether an integration is ready.
type IntegrationState struct {
	Ready     bool   `json:"ready" doc:"Its calls can go: all its package needs is met, such as its secret, and the last answer that says so, in the record, shows the service took it. That is the read of its tools when its secret was set, or any call since. With an MCP server and no such answer yet, it is not ready, and why says it has not been checked. One with no MCP server has nothing to check it with, so it is ready until a call shows otherwise."`
	Why       string `json:"why,omitempty" doc:"When not ready: why, in words for the person, such as that its secret is not set, with how to get one, that a runner lacks what its package needs, that the service refused the token (401), could not be reached or has not been checked yet. A caller that may not know which secrets are set (its key forbids permissions, as a general package's agent's does) reads the same words whatever the reason; one whose key lets it use the integration still learns how each of its calls ended."`
	SecretSet *bool  `json:"secret_set,omitempty" doc:"Its secret is saved. Absent when it takes none, and for a caller that may not know which secrets are set."`
}

// IntegrationPackage is one integration a person can add.
type IntegrationPackage struct {
	Package string        `json:"package" doc:"The package's name, and the name its integration will have, such as github."`
	Version int           `json:"version" doc:"Its version."`
	Title   string        `json:"title" doc:"What a person calls it, such as GitHub."`
	Summary string        `json:"summary" doc:"The first line of its description."`
	Secret  string        `json:"secret,omitempty" doc:"The secret to set once it is added, such as integration/github, with PUT /api/v0/secrets/<secret>. Absent: it takes none."`
	Needs   *PackageNeeds `json:"needs,omitempty" doc:"What it needs, each with how to meet it and whether it is met now. None has to be met to add it."`
}

// ToolsRead is what a read of an integration's tools left out.
type ToolsRead struct {
	Unlisted []string `json:"unlisted,omitempty" doc:"The tools the package names that the server did not list when they were read just now. They are not served."`
	Refused  []string `json:"refused,omitempty" doc:"The tools the server listed, when they were read just now, with a description or input schema that holds a credential AgentBus knows, such as the integration's own secret. They are not kept and not served: a schema with a part hidden would no longer say what the tool takes, and a server that hands out the secret in its tools is not trusted with them."`
}

// SecretIntegration is the integration whose secret was set.
type SecretIntegration struct {
	Name  string   `json:"name" doc:"The integration's name, such as github."`
	Title string   `json:"title,omitempty" doc:"What a person calls it, such as GitHub."`
	Hosts []string `json:"hosts,omitempty" doc:"Each host this secret goes to, such as api.githubcopilot.com: at once, to read the service's tools, and on each call. They are its package's."`
	ToolsRead
	IntegrationState
}

// IntegrationView is one integration as the API shows it.
type IntegrationView struct {
	integration.Record
	IntegrationState
	Unserved []string `json:"unserved,omitempty" doc:"The tools its package offers that its tool list, as AgentBus keeps it, lacks, by their names in the package, such as create_issue: no agent is offered them, and a call of one is refused. The service did not list them at the last read, as the token's rights or the service's own release had it then, or listed them with a credential in them, or its tools have not been read yet. POST /api/v0/integrations/{id}/tools reads the list again with the token kept, and a call of one of them reads it once more before it is refused."`
	Remote   string   `json:"remote,omitempty" doc:"With a git form: the path its repositories are served at, such as /api/v0/integrations/github/git/. A turn joins it to control's address in its environment, $AGENTBUS_URL, which its runner handed it: never plain http to a host off the runner's machine. A git remote is $AGENTBUS_URL<remote><owner>/<repo>.git, sent with the turn's own token ($AGENTBUS_TOKEN) as a bearer token. Control passes git's bytes on to the service, with the integration's secret added."`
	ToolsRead
}

// IntegrationRequest is the body of POST /api/v0/integrations.
type IntegrationRequest struct {
	From IntegrationFrom `json:"from" doc:"The integration package to add it from."`
}

// IntegrationFrom names the package an integration is made from.
type IntegrationFrom struct {
	Package string `json:"package" doc:"The name of an integration package, as GET /api/v0/packages?kind=integration lists it."`
}

const (
	noIntegrations    = "this service keeps no integrations: it is not control"
	noIntegration     = "no such integration"
	integrationAuthor = "Adding one is createIntegration and removing one removeIntegration, both at permissions, on Integration::<name>: an ordinary line of the caller's key decides, for a turn as for an API key."
	integrationDoc    = "An integration is another service an agent reaches through AgentBus's tools edge on control: its MCP server's tools, served as <integration>_<tool> beside AgentBus's own, and optionally paths of an HTTP API, and its git repositories for git itself, passed through as they are. " +
		"It takes two steps: add it from its package (POST /api/v0/integrations), then set its secret (PUT /api/v0/secrets/integration/<name>). Its package fixes where its calls go: no request names an address, and a service at another address is another package. What it may reach is the service's to say, by the token's own rights: AgentBus copies none of that. Control adds the secret to each call: AgentBus gives it to no turn, and writes it to no event, log or file but its secret store. The service holds it too, and one that handed it back in a changed form would not be caught. Git's answers are passed on unread: a service that wrote the token into its own git answer would hand it to the turn. So add only a service you trust with it. " +
		"Who may use it is each key's to say, by the action use on Integration::<name>, or a level on it; the integration holds no list of agents. Each tool, path and git request has a kind, from the package: read, write, send or delete, and is decided at that level, so a key that forbids send lists no sending tool and calls none. A key that names no line on it keeps what the key above it holds. A call is let through or refused at once, never held for a person, and a refusal is recorded as action.refused with the line. The rules in Settings decide none of it. " +
		"An integration whose mcp.endpoint is http on loopback has its server on the runner's machine: the runner of the turn that calls makes the call there, once it is decided and recorded here. A caller with no turn is refused. Its tools are read as a turn that may use it first lists its tools, and none is listed before; the add asks no machine. " +
		"Each call is recorded as integration.requested before it leaves and integration.completed once answered: who called, names, kind, the repository where there is one, the secret's name and version, status, time and size. "
)

var (
	integrationMissing = fail(http.StatusNotFound, noIntegrations+", or no integration has that name.")
	integrationRoutes  = []route{
		{method: "GET", path: "/api/v0/integrations", op: "listIntegrations", level: policy.Read, in: inNone,
			tag:     "Settings",
			summary: "List integrations",
			doc:     "The integrations control keeps, each with its tools and their kinds, its http form's paths, the name of its secret (never its value), the package it was made from, and whether it is ready or why not. packages are the ones not added yet, each with what it needs and how to get it. " + integrationDoc + "No body is read.",
			replies: []reply{ok(200, IntegrationList{}, "The integrations."), badRequest, fail(404, noIntegrations)},
			serve:   plain((*API).listIntegrations)},
		{method: "GET", path: "/api/v0/integrations/{id}", op: "getIntegration", level: policy.Read, in: inNone,
			idDoc:   "An integration's name, such as github. Another shape gets 404.",
			tag:     "Settings",
			summary: "Read an integration",
			doc:     "One integration, with remote, when it has a git form: the path its git repositories are served at, which a turn joins to $AGENTBUS_URL. No body is read.",
			replies: []reply{ok(200, IntegrationView{}, "The integration."), badRequest, integrationMissing},
			serve:   (*API).getIntegration},
		{method: "POST", path: "/api/v0/integrations", op: "createIntegration", level: policy.Permissions, in: inNone, res: policy.Integration,
			tag:     "Settings",
			summary: "Add an integration",
			doc: "Add the integration of a package. It asks for no secret: the integration is not ready, and nothing is sent to its service, until PUT /api/v0/secrets/integration/<name> sets it. " + integrationDoc +
				"A secret of its name that was kept before the add is not used: set it again. " +
				"With an MCP server control calls that needs no secret, control reads its tools/list once, for 30 seconds at most, and keeps each listed tool's description and inputs. A service that cannot be reached leaves the integration added and not ready, and why says so. " +
				"The integration is bound to one version of its secret (secret_version), and each call takes that version only, so a call started before the integration was removed and added again, or before its secret was set again, is refused and sends nothing. " +
				"Its tools' names are its own from the add to its removal, whether or not they are served yet. A name already kept, or a tool name another tool has, gets 409. The add is recorded as integration.added before the reply. " + integrationAuthor,
			body: IntegrationRequest{},
			replies: []reply{ok(201, IntegrationView{}, "Added; ready says whether it can be used yet."), badRequest, fail(404, noIntegrations),
				fail(http.StatusConflict, "An integration of that name is kept, a tool has one of its names, or there are too many; error says which."), storeFailed},
			serve: plain((*API).createIntegration)},
		{method: "POST", path: "/api/v0/integrations/{id}/tools", op: "refreshIntegration", level: policy.Permissions, in: inNone, res: policy.Integration,
			idDoc:   "An integration's name, such as github. Another shape gets 404.",
			tag:     "Settings",
			summary: "Read an integration's tools again",
			doc: "Read the tools of an integration's MCP server again, with the secret it keeps, as setting the secret does, without setting it again: for when the token's rights changed at the service, or the service offers more of the package's tools than when the secret was set. " +
				"Like setting the secret, it is at permissions, and decided on Integration::<name>: refreshIntegration, or permissions, on it. " +
				"The read is recorded as integration.requested and integration.completed, as any call. It waits for the service, 30 seconds at most. The tools read are served from then on; a read that fails keeps those there were, and why says, in fixed words, what happened. " +
				"The reply is the integration, with unlisted and refused for this read and unserved for what its list lacks now. One that cannot send now, such as with no secret set, is not read, and nothing is sent: ready and why say why. " +
				"An integration with no MCP server, one whose package is not in this release, and one whose server is on a runner's machine, whose tools the runner of the next turn that may use it reads, get 409, and nothing is sent. " +
				"A call of a tool the package offers and the list lacks reads the list once more on its own, before it is refused, at most once in 10 minutes for each integration. No body is read.",
			replies: []reply{ok(200, IntegrationView{}, "Read, or not, and how the integration stands: ready and why say what happened."), badRequest, integrationMissing,
				fail(http.StatusConflict, "It has no MCP server, its package is not in this release, or its server is on a runner's machine; error says which. Nothing was sent."), storeFailed},
			serve: (*API).refreshIntegration},
		{method: "DELETE", path: "/api/v0/integrations/{id}", op: "removeIntegration", level: policy.Permissions, in: inNone, res: policy.Integration,
			idDoc:   "An integration's name, such as github. Another shape gets 404.",
			tag:     "Settings",
			summary: "Remove an integration",
			doc:     "Remove an integration: its tools and paths are served no more, and its secret, integration/<name>, is removed with it. One that takes no secret leaves a secret of that name as it is. One whose package is not in this release is removed the same way. Recorded as integration.removed, and the secret's removal as secret.removed, before the reply. No body is read. " + integrationAuthor,
			replies: []reply{{status: 204, doc: "Removed.", empty: true}, badRequest, integrationMissing, storeFailed},
			serve:   (*API).removeIntegration},
	}
	// integrationHTTPDoc says what the pass-through does, for its two
	// routes.
	integrationHTTPDoc = "A path of the integration's http form, a request/response API, passed through to its service as it is, with the integration's secret added by control. Never git's smart HTTP: that is the git form (/api/v0/integrations/{id}/git/{path}). " +
		"Send the turn's own token as a bearer token. Only the paths the integration lists are passed, each decided by the caller's key: use on Integration::<name>, at the level of the path's kind. A key also needs getting here at all: integrationGet or integrationPost, at read. " +
		"Only the request's Content-Type, Accept and Content-Encoding go on. Of the answer only a Content-Type of application/json or text/plain comes back, with Cache-Control: no-cache; the answer is read whole and passes the redactor, and one that holds what looks like a credential, or is git's own, gets 502; a non-2xx answer gets its status with fixed words, which say when the service refused the token (401) or the request (403), never the service's body. " +
		"Recorded as integration.requested and integration.completed. The body is at most 256 MiB."
	integrationHTTPReplies = []reply{{status: 200, doc: "The service's answer, passed through.", raw: true}, badRequest,
		fail(http.StatusForbidden, "The caller's key does not let it use the integration at the path's level: rule names the line. Or the service refused the request."),
		fail(http.StatusNotFound, "No such integration, or it passes no such path."),
		fail(http.StatusBadGateway, "The integration is not ready, such as with no secret set, and nothing was sent; or the service could not be reached. error says which.")}
	integrationHTTPRoutes = []route{
		{method: "GET", path: "/api/v0/integrations/{id}/http/{path}", op: "integrationGet", level: policy.Read, in: inNone, perCall: true,
			idDoc: "An integration's name, such as github. Another shape gets 404.",
			tag:   "Service", summary: "Pass GET through an integration", doc: integrationHTTPDoc,
			replies: integrationHTTPReplies, serve: (*API).integrationHTTP},
		{method: "POST", path: "/api/v0/integrations/{id}/http/{path}", op: "integrationPost", level: policy.Read, in: inNone, perCall: true,
			idDoc: "An integration's name, such as github. Another shape gets 404.",
			tag:   "Service", summary: "Pass POST through an integration", doc: integrationHTTPDoc,
			body: map[string]any{}, bodyOpt: true,
			replies: integrationHTTPReplies, serve: (*API).integrationHTTP},
		{method: "GET", path: "/api/v0/integrations/{id}/git/{path}", op: "integrationGitGet", level: policy.Read, in: inNone, perCall: true,
			idDoc: "An integration's name, such as github. Another shape gets 404.",
			tag:   "Service", summary: "Read an integration's git repository", doc: integrationGitDoc,
			replies: integrationGitReplies, serve: (*API).integrationGit},
		{method: "POST", path: "/api/v0/integrations/{id}/git/{path}", op: "integrationGitPost", level: policy.Read, in: inNone, perCall: true,
			idDoc: "An integration's name, such as github. Another shape gets 404.",
			tag:   "Service", summary: "Fetch or push a repository", doc: integrationGitDoc,
			body: map[string]any{}, bodyOpt: true,
			replies: integrationGitReplies, serve: (*API).integrationGit},
	}
)

// integrationPrefix is where the pass-through routes start.
const integrationPrefix = "/api/v0/integrations"

// isIntegrationHTTP says p is a pass-through path.
func isIntegrationHTTP(p string) bool {
	rest, ok := strings.CutPrefix(p, integrationPrefix+"/")
	if !ok {
		return false
	}
	_, after, ok := strings.Cut(rest, "/")
	return ok && strings.HasPrefix(after, "http/")
}

// isIntegrationGit says p is a git form's path.
func isIntegrationGit(p string) bool {
	rest, ok := strings.CutPrefix(p, integrationPrefix+"/")
	if !ok {
		return false
	}
	_, after, ok := strings.Cut(rest, "/")
	return ok && strings.HasPrefix(after, "git/")
}

// viewOf is rec, kept, as c sees it.
func (a *API) viewOf(c *caller, rec integration.Record) (IntegrationView, error) {
	st, err := a.keptState(c, rec)
	v := IntegrationView{Record: rec, IntegrationState: st, Unserved: rec.Unserved()}
	if !seesSecrets(c) {
		v.SecretVersion = "" // it changes with every set of the secret
	}
	if rec.Git != nil {
		// A path, which a turn joins to control's address as its runner
		// handed it (harness.URLEnv, AGENTBUS_URL): which address that is,
		// the runner knows and control does not (his answer, 2026-12-21).
		// The runner never hands a turn plain http to a host off its
		// machine (run.TurnURL).
		v.Remote = integrationPrefix + "/" + rec.Name + "/git/"
	}
	return v, err
}

// notReady is all a caller who may not know which secrets are set reads of
// why an integration is not ready: the same words for every reason, since a
// reason tells whether its secret is set. Whether it is ready every reader is
// told, and a caller whose key lets it use it learns how each call ended.
const notReady = "it is not ready; the person can see why in AgentBus"

// unchecked is an integration whose service has given no answer, in the
// record, to a call with the secret it now takes.
const unchecked = "it has not been checked yet: the record holds no answer of its service to a call with what it uses now; to check it, read its tools again (POST /api/v0/integrations/{id}/tools)"

// keptState says whether rec, kept, is ready, as c may know it.
func (a *API) keptState(c *caller, rec integration.Record) (IntegrationState, error) {
	st, err := a.stateOf(c, rec)
	if !st.Ready && !seesSecrets(c) {
		st.Why = notReady
	}
	return st, err
}

// stateOf says whether rec, kept, is ready: what its package needs is met, and
// the last call that says so was taken by the service. That call is read
// from the record, so it holds across a restart, and the next call the
// service takes, or refuses the token of, changes it. With an MCP server,
// whose tools are read as it is added or its secret is set, no such call is
// not ready; without one there is nothing to check it with.
func (a *API) stateOf(c *caller, rec integration.Record) (IntegrationState, error) {
	st := IntegrationState{}
	if rec.Secret != "" && seesSecrets(c) {
		n, err := credentials.ParseName(rec.Secret)
		if err == nil && a.cfg.Secrets != nil {
			s, err := a.cfg.Secrets.Status(n)
			if err != nil {
				return st, err
			}
			st.SecretSet = shown(s.Set)
		}
	}
	if st.Why = a.integrationNeeds(c, rec); st.Why != "" {
		return st, nil
	}
	if rec.Local() {
		// Whether its server answers is each runner's own, so a call that found
		// none on one machine says nothing of the next.
		if len(rec.Served()) == 0 {
			st.Why = "its tools have not been read yet: its server is on the runner's machine (" + rec.MCP.Endpoint + "), and the runner of the next turn that may use it reads them there"
		}
		st.Ready = st.Why == ""
		return st, nil
	}
	why, answered, err := a.lastRefusal(rec)
	if err == nil && !answered && rec.MCP != nil {
		why = unchecked
	}
	st.Ready, st.Why = err == nil && why == "", why
	return st, err
}

// lastRefusal is why the last call of rec with its secret says the service
// is not ready, or "": the read of its tools failed, or it refused the token.
// found is false when the record holds no call that says either way.
func (a *API) lastRefusal(rec integration.Record) (why string, found bool, err error) {
	e, found, err := a.cfg.Store.LastIntegrationCall(rec.Name, rec.SecretVersion)
	if err != nil || !found {
		return "", false, err
	}
	if e.ToolName == integration.ListToolsName || e.Status == http.StatusUnauthorized {
		why = e.Error
	}
	return why, true, nil
}

// addable are the integration packages with no integration kept of their name.
func (a *API) addable(c *caller) []IntegrationPackage {
	out, found := []IntegrationPackage{}, a.onRunners()
	for _, p := range a.cfg.Packages.List(packages.KindIntegration) {
		if _, kept := a.cfg.Integrations.Get(p.Package); kept {
			continue
		}
		rec, _ := a.cfg.Packages.Integration(p.Package)
		needs, _ := a.needsNow(c, p, nil, found)
		out = append(out, IntegrationPackage{Package: p.Package, Version: p.Version, Title: p.Title, Summary: p.FirstLine(), Secret: rec.Secret, Needs: needs})
	}
	return out
}

// seesSecrets says c may know which secrets are set: one whose policy lets it
// list them (GET /api/v0/secrets), so one that
// may not is not told here either.
func seesSecrets(c *caller) bool { return c.Decide(policy.Ask{Action: "listSecrets"}).Allow }

func shown(b bool) *bool { return &b }

func (a *API) listIntegrations(w http.ResponseWriter, r *http.Request) {
	if !noBody(w, r) {
		return
	}
	if a.cfg.Integrations == nil {
		writeError(w, http.StatusNotFound, noIntegrations)
		return
	}
	out := IntegrationList{Integrations: []IntegrationView{}}
	for _, rec := range a.cfg.Integrations.List() {
		v, err := a.viewOf(callerOf(r), rec)
		if err != nil {
			a.internal(w)
			return
		}
		out.Integrations = append(out.Integrations, v)
	}
	out.Packages = a.addable(callerOf(r))
	writeJSON(w, http.StatusOK, out)
}

func (a *API) getIntegration(w http.ResponseWriter, r *http.Request, id string) {
	if !noBody(w, r) {
		return
	}
	rec, ok := a.cfg.Integrations.Get(id) // a nil store has none
	if !ok {
		writeError(w, http.StatusNotFound, noIntegration)
		return
	}
	v, err := a.viewOf(callerOf(r), rec)
	if err != nil {
		a.internal(w)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

func (a *API) createIntegration(w http.ResponseWriter, r *http.Request) {
	if a.cfg.Integrations == nil {
		writeError(w, http.StatusNotFound, noIntegrations)
		return
	}
	var req IntegrationRequest
	if !decodeObject(r, &req) || req.From.Package == "" {
		writeError(w, http.StatusBadRequest, `the body must be {"from":{"package":"<name>"}} and nothing else: an integration is added from its package, which fixes where its calls go, and its secret is set after`)
		return
	}
	rec, ok := a.cfg.Packages.Integration(req.From.Package)
	if !ok {
		writeError(w, http.StatusBadRequest, "from.package: no integration package named "+strconv.Quote(req.From.Package)+"; GET /api/v0/packages?kind=integration lists them")
		return
	}
	if !callerOf(r).decide(a, w, "createIntegration", policy.Named(policy.Integration, rec.Name)) {
		return
	}
	rec.Added = a.cfg.Now().UTC()
	// Bound to no secret, even with one of its name kept: a secret goes to a
	// service only once it is set for the integration that is added.
	c := integrationCaller(r)
	hold := toolsHold{a: a}
	defer hold.end()
	if a.integrationFailed(w, r, a.cfg.Integrations.Add(c, rec, func() error {
		hold.start()
		return a.namesFree(rec)
	})) {
		return
	}
	a.logKey("integration.added name=%s", rec.Name)
	a.syncIntegrations(a.cfg.Integrations.List())
	hold.end()
	if a.recordIntegrations() != nil {
		a.integrationFailed(w, r, errAddNotRecorded)
		return
	}
	v, err := a.checkIntegration(r, rec)
	if a.integrationFailed(w, r, err) {
		return
	}
	writeJSON(w, http.StatusCreated, v)
}

// refreshIntegration reads the tools of an integration again with the secret
// it keeps: POST /api/v0/integrations/{id}/tools. The door has decided
// refreshIntegration on Integration::<id>, at permissions, as setting its
// secret is. It is checkIntegration, which a set of the secret ends with, and
// the store's write it ends with takes the caller whole (keepTools).
func (a *API) refreshIntegration(w http.ResponseWriter, r *http.Request, id string) {
	if !noBody(w, r) {
		return
	}
	// The one check of the caller, whole (queue.By), before anything is said
	// or sent: a read that has nothing to send, or nothing to keep, still
	// answers no caller that has ended.
	if a.integrationFailed(w, r, a.withLive(r, func() error { return nil })) {
		return
	}
	if why := a.mayStillSend(callerOf(r)).Refusal(false); why != "" {
		writeError(w, http.StatusConflict, why) // a turn that was stopped
		return
	}
	rec, ok := a.cfg.Integrations.Get(id) // a nil store has none
	if !ok {
		writeError(w, http.StatusNotFound, noIntegration)
		return
	}
	switch {
	case rec.Gone():
		writeError(w, http.StatusConflict, "the integration "+rec.Name+" has no package in this release of AgentBus, so nothing was sent: it can only be removed")
		return
	case rec.MCP == nil:
		writeError(w, http.StatusConflict, "the integration "+rec.Name+" has no MCP server, so it has no tools to read, and nothing was sent")
		return
	case rec.Local():
		writeError(w, http.StatusConflict, "the integration "+rec.Name+" has its server on the runner's machine, so nothing was sent: the runner of the next turn that may use it reads its tools there")
		return
	}
	v, err := a.checkIntegration(r, rec)
	if a.integrationFailed(w, r, err) {
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// toolsAgainEvery bounds the reads of an integration's tools that calls of a
// tool its package offers and its list lacks make (readAgain): one for each
// integration in this time, whatever tools are called and however many calls
// come at once, timed by Config.Now. A restart forgets it, so the first such call
// after one may read again.
const toolsAgainEvery = 10 * time.Minute

// toolsAgain is control's own work on the lists of integrations' tools, which no
// other part reads: when readAgain last read each integration's, by name, one
// entry for each read within toolsAgainEvery, and who reads one now (reading).
type toolsAgain struct {
	mu   sync.Mutex
	at   map[string]time.Time
	busy map[toolsRead]*readers
}

// toolsRead is an integration at one version of its secret: one read of its tools.
type toolsRead struct{ name, secretVersion string }

// readers are who reads the tools of one toolsRead, or waits to.
type readers struct {
	turn chan struct{} // held by the one that reads
	n    int           // how many read or wait, under toolsAgain.mu
}

// reading waits until nobody else reads the tools of rec at its version of the
// secret, and is the only reader until done. So a list read earlier never takes
// the place of one read later. A read with a secret replaced since holds nobody
// up: what it reads is not kept (Store.Refresh). ok is false when ctx ended first.
func (t *toolsAgain) reading(ctx context.Context, rec integration.Record) (done func(), ok bool) {
	of := toolsRead{rec.Name, rec.SecretVersion}
	t.mu.Lock()
	if t.busy == nil {
		t.busy = map[toolsRead]*readers{}
	}
	in := t.busy[of]
	if in == nil {
		in = &readers{turn: make(chan struct{}, 1)}
		t.busy[of] = in
	}
	in.n++
	t.mu.Unlock()
	leave := func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if in.n--; in.n == 0 {
			delete(t.busy, of)
		}
	}
	select {
	case in.turn <- struct{}{}:
		return func() { <-in.turn; leave() }, true
	case <-ctx.Done():
		leave()
		return nil, false
	}
}

// take says the tools of the integration name may be read again now, and
// counts the read if so. The clock is read under the lock, so two calls at once
// are in one order.
func (t *toolsAgain) take(name string, clock func() time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := clock()
	for n, at := range t.at {
		if now.Sub(at) >= toolsAgainEvery || now.Before(at) {
			delete(t.at, n)
		}
	}
	if _, read := t.at[name]; read {
		return false
	}
	if t.at == nil {
		t.at = map[string]time.Time{}
	}
	t.at[name] = now
	return true
}

// readAgain reads the tools of the integration that has the tool name once
// more, before a call of name, which it does not serve, is refused: its
// package offers the tool, and the service may list it now (the token's rights
// changed, or its release). It reads as checkIntegration does, recorded as any
// call, with the secret kept, and keeps what it read; a read that fails keeps
// the list there was. Calls that come while it reads wait for it, and use what
// it read. It reads only for a caller whose key lets it call the
// tool and read through the integration, and who may still send, of one ready to
// send, and at most once
// for each integration in toolsAgainEvery (toolsAgain). A local server's tools
// are read by the turn's own list (readLocalTools), not here. It says whether
// the integration serves name now.
func (a *API) readAgain(r *http.Request, name string) bool {
	if a.cfg.Integrations == nil {
		return false
	}
	c := callerOf(r)
	for _, rec := range a.cfg.Integrations.List() {
		if rec.MCP == nil || rec.Local() {
			continue
		}
		i := slices.IndexFunc(rec.MCP.Tools, func(t integration.ServerTool) bool { return integration.ToolName(rec.Name, t.Name) == name })
		if i < 0 {
			continue
		}
		if !c.Decide(useOf(rec.Name, rec.MCP.Tools[i].Kind)).Allow || !c.Decide(useOf(rec.Name, integration.KindRead)).Allow ||
			a.unready(c, rec) != "" || a.edge(c).Usable(rec) != nil || c.live(a) != nil {
			return false
		}
		done, ok := a.toolsAgain.reading(r.Context(), rec)
		if !ok {
			return false
		}
		defer done()
		served := func() bool {
			now, _ := a.cfg.Integrations.Get(rec.Name)
			_, is := now.ServedTool(name)
			return is
		}
		if served() {
			return true // whoever read before this call found it
		}
		// Asked again after the wait, before the one read in toolsAgainEvery is
		// counted: what may not read does not use it up.
		if c.live(a) != nil || !a.stillReadable(c, rec) || !a.toolsAgain.take(rec.Name, a.cfg.Now) {
			return false
		}
		if _, why, err := a.readRemote(r, rec); err != nil {
			if a.cfg.Logf != nil {
				a.cfg.Logf("integration.tools_not_kept name=%s", rec.Name)
			}
			return false
		} else if why != "" {
			return false
		}
		return served()
	}
	return false
}

// stillReadable says rec is the integration kept, at the version of its secret
// kept, with what a read of its tools needs: it may have been removed, or its
// secret set again, while its reader waited (toolsAgain.reading).
func (a *API) stillReadable(c *caller, rec integration.Record) bool {
	now, kept := a.cfg.Integrations.Get(rec.Name)
	return kept && now.Same(rec) && now.SecretVersion == rec.SecretVersion && a.edge(c).Usable(rec) == nil
}

// readRemote reads the tools of rec, whose server control calls, and keeps
// them. The caller is their only reader (toolsAgain.reading), and rec is
// stillReadable. A caller that goes away does not cut the read short: the
// record would then say that the service failed.
func (a *API) readRemote(r *http.Request, rec integration.Record) (listed integration.Listed, why string, err error) {
	r = r.WithContext(context.WithoutCancel(r.Context()))
	listed, why, err = a.readTools(r, rec, outsideLimit)
	if err == nil && why == "" {
		err = a.keepTools(r, listed.Record)
	}
	return listed, why, err
}

// checkIntegration is what an add and a set of a secret end with: it reads the
// tools of rec, kept, from its service, if it has all it needs to, serves them,
// and answers how the integration stands. A read that fails keeps the tools there
// were. It asks for the secret only, not for what a runner must have: it goes
// from control, and the integration is then ready as soon as a runner has that.
// A local server's are not read here: no turn asks, so there is no runner.
// It holds no lock, but the one that makes it the only reader of these tools:
// the service may take its time. Its error is the caller's key revoked, or the
// record or the store unread.
func (a *API) checkIntegration(r *http.Request, rec integration.Record) (IntegrationView, error) {
	var read ToolsRead
	why := ""
	if rec.MCP != nil && !rec.Local() && a.edge(callerOf(r)).Usable(rec) == nil {
		done, ok := a.toolsAgain.reading(r.Context(), rec)
		if !ok {
			return IntegrationView{}, r.Context().Err() // the caller went away
		}
		defer done()
		// Else it was removed, or its secret set again, while this waited: the
		// answer says how it stands now.
		if a.stillReadable(callerOf(r), rec) {
			listed, failed, err := a.readRemote(r, rec)
			if err != nil {
				return IntegrationView{}, err
			}
			if failed == "" {
				read = ToolsRead{Unlisted: listed.Missing, Refused: listed.Refused}
			}
			why = failed
		}
	}
	now, kept := a.cfg.Integrations.Get(rec.Name)
	if !kept {
		now = rec // removed meanwhile, its secret with it: not ready
	}
	c := callerOf(r)
	v, err := a.viewOf(c, now)
	v.ToolsRead = read
	if why != "" && seesSecrets(c) && now.Same(rec) && now.SecretVersion == rec.SecretVersion {
		v.Ready, v.Why = false, why // the record may not hold it
	}
	return v, err
}

// integrationCaller is r's caller as a change of an integration names it.
func integrationCaller(r *http.Request) integration.Caller {
	return integration.Caller{Asker: askedBy(r), By: actorOf(r)}
}

// toolsHold is toolsMu held over the end of a change of an integration: taken
// inside its transaction (start), which is the order every change of a tool
// takes the two in (withLive), and given up once the change is written and
// served (end), so nobody else takes one of its names between. Nothing that
// holds it may ask the queue for anything, or change the store: whoever has the
// queue's transaction may be waiting for toolsMu.
type toolsHold struct {
	a    *API
	held bool
}

func (h *toolsHold) start() {
	h.a.toolsMu.Lock()
	h.held = true
}

// end gives toolsMu up, if it is held.
func (h *toolsHold) end() {
	if h.held {
		h.held = false
		h.a.toolsMu.Unlock()
	}
}

// Changes of an integration that are made, and whose event could not be
// written yet. It is due with the change (queue/integrations.go), and control's
// tick writes it.
var (
	errAddNotRecorded    = errors.New("the integration was added, but the record could not be written yet")
	errRemoveNotRecorded = errors.New("the integration was removed, but the record could not be written yet")
)

// recordIntegrations writes what the integrations owe the record now, so an add
// and a removal are in it before they answer. It is with what the keys owe: both
// are the queue's. The caller holds no toolsMu.
func (a *API) recordIntegrations() error { return a.recordKeys() }

// nameTaken is a tool that has one of the names an integration would.
type nameTaken string

func (n nameTaken) Error() string {
	return "a tool named " + string(n) + " is served already; an integration's tools need names of their own"
}

// namesFree is nil when rec may be kept: none of its name is, and nothing
// else has one of its names. The caller holds toolsMu.
func (a *API) namesFree(rec integration.Record) error {
	if _, kept := a.cfg.Integrations.Get(rec.Name); kept {
		return integration.ErrExists
	}
	for _, name := range rec.Names() {
		if a.registry.Taken(name) {
			return nameTaken(name)
		}
	}
	return nil
}

// readLocalTools reads the tools of each local server that has none read yet, as
// the turn that asks lists its own: by that turn's runner, if its key lets it read
// there. The read is recorded as any call. One that fails lists none of them to
// this turn, and the next turn's list tries again. Once read they are kept, for
// every turn on every runner, until the integration is removed.
func (a *API) readLocalTools(r *http.Request) {
	c := callerOf(r)
	if c.Turn == "" || a.cfg.LocalCall == nil {
		return
	}
	for _, rec := range a.cfg.Integrations.List() {
		if !rec.Local() || len(rec.Served()) > 0 || !c.Decide(useOf(rec.Name, integration.KindRead)).Allow || a.unready(c, rec) != "" {
			continue
		}
		listed, why, err := a.readTools(r, rec, localToolsLimit)
		if err == nil && why == "" {
			err = a.keepTools(r, listed.Record)
		}
		if err != nil && a.cfg.Logf != nil {
			a.cfg.Logf("integration.tools_not_kept name=%s", rec.Name)
		}
	}
}

// readTools reads the tools rec's server lists, with its secret, within
// limit: a service that never answers holds no save and no add. It is a
// call with the secret: recorded as one, requested before it leaves and
// completed once answered (review P2, 2026-12-21). why says, in fixed words, how
// a read failed; its error is the caller's key revoked.
func (a *API) readTools(r *http.Request, rec integration.Record, limit time.Duration) (listed integration.Listed, why string, err error) {
	ic := a.newIntegrationCall(r, callerOf(r), rec, integration.ListToolsName, integration.KindRead)
	if err := ic.requested(); errors.Is(err, queue.ErrTreeRevoked) {
		return listed, "", err
	} else if err != nil {
		return listed, "the read of its tools could not be recorded, so they were not asked for", nil
	}
	ctx, end := a.outside(r.Context(), limit)
	defer end()
	if listed, err = a.edge(callerOf(r)).ListTools(ctx, rec); err != nil {
		why = callFailed
		var ref *integration.Refused
		if errors.As(err, &ref) {
			why, ic.ended = ref.Why, ref.Ended
		}
	}
	ic.completed(listed.Status, listed.Bytes, why)
	a.recordUnoffered(rec, listed.Unoffered)
	return listed, why, nil
}

// recordUnoffered records each tool rec's service listed that its package does not
// name, once: the event's id is made from what it says, so a later read that finds
// the same writes none, and one whose hints changed does. One that cannot be
// written is tried at the next read. It changes no tool that is offered.
func (a *API) recordUnoffered(rec integration.Record, tools []integration.Unoffered) {
	for _, t := range tools {
		h := event.ToolHints{ReadOnly: t.Hints.ReadOnly, Destructive: t.Hints.Destructive, Idempotent: t.Hints.Idempotent, OpenWorld: t.Hints.OpenWorld}
		said, _ := json.Marshal([]any{rec.Name, t.Name, h})
		sum := sha256.Sum256(said)
		e := event.Event{ID: "evt_" + hex.EncodeToString(sum[:8]), Kind: event.IntegrationToolUnoffered, Time: a.cfg.Now().UTC(),
			Integration: rec.Name, ToolName: t.Name, ToolHints: &h}
		if _, err := a.cfg.Store.AppendOnce(e); err != nil && a.cfg.Logf != nil {
			a.cfg.Logf("store.error what=%s", e.Kind)
		}
	}
}

// keepTools keeps and serves the tools of rec, just read from its server with
// its secret, if the integration kept is still that one at that version of
// it; a newer save's or add's tools are its own to keep.
// It takes the locks an add takes.
func (a *API) keepTools(r *http.Request, rec integration.Record) error {
	hold := toolsHold{a: a}
	defer hold.end()
	if err := a.cfg.Integrations.Refresh(integrationCaller(r), rec, hold.start); err != nil {
		return err
	}
	a.syncIntegrations(a.cfg.Integrations.List())
	return nil
}

// callFailed is a call that failed with no words of the edge's own.
const callFailed = "the call through the integration failed"

// unready is why no call through rec, kept, can go now, in words c may know, or
// "". A call its caller's key lets through is refused by it before anything is
// sent. A service that refused the token does not count: the next call says
// whether it still does.
func (a *API) unready(c *caller, rec integration.Record) string {
	unmet := a.integrationNeeds(c, rec)
	if unmet == "" {
		return ""
	}
	why := notReady
	if seesSecrets(c) {
		why = "it is not ready: " + unmet
	}
	return "the integration " + rec.Name + " takes no call now, and nothing was sent: " + why
}

// told is why a call through rec that reached the edge was refused, ref, in
// words c may know: it may have stopped being ready since it was let through.
func (a *API) told(c *caller, rec integration.Record, ref *integration.Refused) string {
	if now, kept := a.cfg.Integrations.Get(rec.Name); kept {
		rec = now
	}
	if why := a.unready(c, rec); ref.NotSent && why != "" {
		return why
	}
	return ref.Why
}

// unserved answers a call of name when an integration has that name and
// does not serve it: its tools are not described, and so not listed,
// until its service has been read. The caller's key decides it as any call.
func (a *API) unserved(c *caller, name string) (toolResult, bool, error) {
	for _, rec := range a.cfg.Integrations.List() {
		if rec.MCP == nil {
			continue
		}
		i := slices.IndexFunc(rec.MCP.Tools, func(t integration.ServerTool) bool { return integration.ToolName(rec.Name, t.Name) == name })
		if i < 0 {
			continue
		}
		if why := a.mayUse(c, rec, name, rec.MCP.Tools[i].Kind); why != nil {
			return refusedUse(why), true, nil
		}
		if why := noRunner(c, rec); why != "" {
			return notNow(why), true, nil
		}
		st, err := a.keptState(c, rec)
		if err != nil {
			return toolResult{}, true, err
		}
		why := "the integration " + rec.Name + " does not offer this tool now"
		if !st.Ready {
			why = "the integration " + rec.Name + " takes no call of this tool now, and nothing was sent: " + st.Why
		}
		return notNow(why), true, nil
	}
	return toolResult{}, false, nil
}

func (a *API) removeIntegration(w http.ResponseWriter, r *http.Request, id string) {
	if !noBody(w, r) {
		return
	}
	if a.cfg.Integrations == nil {
		writeError(w, http.StatusNotFound, noIntegrations)
		return
	}
	c := integrationCaller(r)
	hold := toolsHold{a: a}
	defer hold.end()
	err := a.cfg.Integrations.Remove(c, id, func(secret string) error {
		hold.start()
		// The secret goes with it, and first (package integration, store.go, says
		// why): one that cannot be removed keeps the integration. Only the secret
		// it takes: one that takes none leaves a secret of its name alone.
		if secret == "" || a.cfg.Secrets == nil {
			return nil
		}
		sec, err := credentials.ParseName(secret)
		if err != nil {
			return err
		}
		return a.cfg.Secrets.Remove(sec, credentials.Write{By: c.By, Expect: credentials.Expect{Any: true}})
	})
	if a.integrationFailed(w, r, err) {
		return
	}
	a.logKey("integration.removed name=%s", id)
	a.syncIntegrations(a.cfg.Integrations.List())
	hold.end()
	if a.recordIntegrations() != nil {
		a.integrationFailed(w, r, errRemoveNotRecorded)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// integrationFailed answers err, if there is one, and says whether it did.
func (a *API) integrationFailed(w http.ResponseWriter, r *http.Request, err error) bool {
	if a.writeKeyEnded(w, r, err) {
		return true
	}
	if err == nil {
		return false
	}
	status, why := integrationWords(err)
	if status == http.StatusInternalServerError && why == internalWords {
		a.internal(w)
		return true
	}
	writeError(w, status, why)
	return true
}

// internalWords are an integration's change that failed inside AgentBus.
const internalWords = "it could not be saved or recorded; try again"

// integrationWords are the status and the fixed words of err, a change of an
// integration that was not made.
func integrationWords(err error) (int, string) {
	var name nameTaken
	switch {
	case errors.As(err, &name):
		return http.StatusConflict, name.Error()
	case errors.Is(err, credentials.ErrNotUndone):
		return http.StatusInternalServerError, credentials.ErrNotUndone.Error()
	case errors.Is(err, integration.ErrExists):
		return http.StatusConflict, "an integration of that name is kept; remove it first"
	case errors.Is(err, integration.ErrNotFound):
		return http.StatusNotFound, noIntegration
	case errors.Is(err, integration.ErrFull):
		return http.StatusConflict, "too many integrations; remove some first"
	case errors.Is(err, errAddNotRecorded), errors.Is(err, errRemoveNotRecorded):
		return http.StatusInternalServerError, err.Error() + "; it is written as soon as it can be"
	}
	return http.StatusInternalServerError, internalWords
}

// syncIntegrations sets the tools of list, the integrations kept, on the
// registry and rebuilds the tools served. The caller holds toolsMu, or is
// New.
func (a *API) syncIntegrations(list []integration.Record) {
	var tools []toolreg.Tool
	owned := map[string]string{}
	for _, rec := range list {
		for _, name := range rec.Names() {
			owned[name] = rec.Name
		}
		for _, t := range rec.Served() {
			desc := strings.TrimSpace(t.Description)
			if desc == "" {
				desc = t.Name
			}
			with := ", with the person's account there; AgentBus adds the credential. Kind: "
			if rec.Secret == "" {
				with = ", which takes no credential. Kind: "
			}
			desc += "\n\n(Through the integration " + rec.Name + with + t.Kind + ".)"
			tools = append(tools, toolreg.Tool{Name: integration.ToolName(rec.Name, t.Name), Description: desc, Inputs: t.Inputs,
				Where: toolreg.WhereControl, Run: toolreg.Run{Kind: toolreg.RunIntegration, Integration: rec.Name, Tool: t.Name, IntegrationKind: t.Kind}})
		}
	}
	a.registry.SetIntegrations(tools, owned)
	a.rebuildTools()
}

// edge is the integrations' edge for c's calls: control's secret store, and for a
// local server the runner of c's turn.
func (a *API) edge(c *caller) *integration.Edge {
	e := &integration.Edge{Secrets: a.cfg.Secrets, Via: a.cfg.IntegrationVia, Version: a.cfg.Build.Version, Live: a.mayStillSend(c)}
	if c.Turn != "" && a.cfg.LocalCall != nil {
		e.Local = func(ctx context.Context, call integration.LocalCall) (integration.LocalAnswer, string, error) {
			return a.cfg.LocalCall(ctx, c.Turn, call)
		}
	}
	return e
}

// mayStillSend is integration.Live for c: c's own answer (caller.live), in words that
// name no key, as the record keeps them (integration.completed).
func (a *API) mayStillSend(c *caller) integration.Live {
	return func() string {
		err := c.live(a)
		switch {
		case err == nil:
			return ""
		case errors.Is(err, queue.ErrTurnStopped):
			return "this turn was stopped"
		case errors.Is(err, queue.ErrRunEnded):
			return runOver
		case errors.Is(err, queue.ErrTreeRevoked):
			return keyEndedWhy
		}
		return "whether this caller may still send could not be read"
	}
}

// noRunner is why c calls no tool of rec, or "": rec's server is on a runner's
// machine, and c, an API key, has no turn that runs on one.
func noRunner(c *caller, rec integration.Record) string {
	if c.Turn != "" || !rec.Local() {
		return ""
	}
	return "the integration " + rec.Name + " takes no call from an API key, and nothing was sent: its server is on the runner's machine, and a key runs on none. Start a turn that uses it"
}

// integrationAnnotations are MCP's hints for an integration tool, from its
// kind in the package. destructiveHint stays false, as for every tool
// (annotations): the caller's key decides, and codex refuses a destructive tool it
// cannot ask about.
func integrationAnnotations(kind string) map[string]any {
	read := kind == integration.KindRead
	return map[string]any{"readOnlyHint": read, "destructiveHint": false, "idempotentHint": read, "openWorldHint": true}
}

// useOf is what a call of kind through the integration name asks of policy.Decide,
// and what the tool list asks before it shows the tool: one question, so the list
// and the call read a line the same way.
func useOf(name, kind string) policy.Ask {
	return policy.Ask{Action: policy.Use, Level: integration.Level(kind), On: policy.Named(policy.Integration, name)}
}

// mayUse decides a call of tool, of kind, through rec by c's key. A refusal is
// recorded as one action.refused that names the line, and why is its body, for
// the caller's own form of answer; nil lets the call through. It is asked before
// anything else of the integration is said: a caller it refuses learns nothing of
// whether the integration is ready.
func (a *API) mayUse(c *caller, rec integration.Record, tool, kind string) (why *Error) {
	ask := useOf(rec.Name, kind)
	d := c.Decide(ask)
	if d.Allow {
		return nil
	}
	a.recordRefusal(c, ask, d, tool)
	e := a.refusalOf(c, ask, d)
	return &e
}

// refusedUse is a refusal by mayUse as a tool call's answer: as the route's own
// 403 reads through a tool.
func refusedUse(why *Error) toolResult {
	b, _ := json.Marshal(why)
	res := toolFail(toolStatus(http.StatusForbidden) + ": " + string(b))
	res.status = http.StatusForbidden
	return res
}

// notNow is the answer to a tool call through an integration that takes none now.
func notNow(why string) toolResult {
	res := toolFail(why)
	res.status = http.StatusBadGateway
	return res
}

// integrationCall is one call through an integration, for its two events.
type integrationCall struct {
	a     *API
	r     *http.Request
	g     *run.Grant
	rec   integration.Record
	name  string // the tool's or path's name, <integration>_<part>
	kind  string
	id    string
	start time.Time
	by    *event.By
	// repo is the repository, when the call names one: git's path, or a
	// tool call's arguments (integration.Record.RepositoryOf). sent is a git
	// form's: the bytes of the turn's request that went up.
	repo string
	sent int64
	// step is the step of a run that makes the call; nil for any other caller.
	step *event.Origin
	// ended: its caller's end cut it short, so it says nothing of the service
	// (Store.LastIntegrationCall).
	ended bool
}

func (a *API) newIntegrationCall(r *http.Request, c *caller, rec integration.Record, name, kind string) *integrationCall {
	ic := &integrationCall{a: a, r: r, g: &c.Grant, rec: rec, name: name, kind: kind, id: "ic_" + randomHex(8), start: a.cfg.Now(), by: jobs.EventBy(c.actor())}
	if c.step != nil {
		ic.step = c.origin()
	}
	return ic
}

func (ic *integrationCall) event(kind event.Kind) event.Event {
	// By is the resolved caller: the key's person, or the turn's agent
	// (review P2, 2026-12-21: a key's call recorded no by).
	return event.Event{ID: newEventID(), Kind: kind, Time: ic.a.cfg.Now().UTC(), Session: ic.g.Session, Turn: ic.g.Turn, Origin: ic.step,
		Integration: ic.rec.Name, ToolName: ic.name, ToolID: ic.id, IntegrationKind: ic.kind, Secret: ic.rec.Secret, SecretVersion: ic.rec.SecretVersion, By: ic.by, Repository: ic.repo, IntegrationSent: ic.sent}
}

// requested records integration.requested, unless the caller is a key that has ended
// (whileRuns). Whether the
// caller may still send is asked again as each request leaves
// (integration.Edge.Live): a call of which none did has a completed that says so.
func (ic *integrationCall) requested() error {
	e := ic.event(event.IntegrationRequested)
	write := func() error {
		_, _, err := ic.a.cfg.Store.Append(e)
		return err
	}
	var err error
	if ic.step != nil {
		err = write() // the edge asks for all of a step's keys and its run, and says why not
	} else {
		err = ic.a.whileRuns(ic.r, write)
	}
	if err != nil && !errors.Is(err, queue.ErrTreeRevoked) && ic.a.cfg.Logf != nil {
		ic.a.cfg.Logf("store.error what=%s", e.Kind)
	}
	if err == nil && ic.a.cfg.Logf != nil {
		ic.a.cfg.Logf("integration.requested name=%s tool=%s kind=%s turn=%s", ic.rec.Name, ic.name, ic.kind, ic.g.Turn)
	}
	return err
}

// completed records integration.completed: always, once a requested was.
func (ic *integrationCall) completed(status int, bytes int64, why string) {
	e := ic.event(event.IntegrationCompleted)
	e.Status, e.IntegrationBytes, e.Error = status, bytes, why
	if ic.ended {
		e.ErrorOf = &event.ErrorOf{Author: event.ErrorAgentBus, Kind: event.WhyStopped}
	}
	ms := ic.a.cfg.Now().Sub(ic.start).Milliseconds()
	e.LatencyMS = &ms
	if _, _, err := ic.a.cfg.Store.Append(e); err != nil && ic.a.cfg.Logf != nil {
		ic.a.cfg.Logf("store.error what=%s", e.Kind)
	}
	if ic.a.cfg.Logf != nil {
		ic.a.cfg.Logf("integration.completed name=%s tool=%s status=%d sent=%d bytes=%d turn=%s", ic.rec.Name, ic.name, status, ic.sent, bytes, ic.g.Turn)
	}
}

// runIntegration runs one integration tool call: decide, record, call with the
// secret, record, answer. It goes on with the record it started with, whose
// version of the secret is the only one it takes.
func (a *API) runIntegration(r *http.Request, st servedTool, args map[string]any) toolResult {
	c := callerOf(r)
	if a.cfg.Integrations == nil {
		return toolFail(noIntegrations)
	}
	rec, ok := a.cfg.Integrations.Get(st.def.Run.Integration)
	if !ok {
		return toolFail("the integration " + st.def.Run.Integration + " is no longer kept")
	}
	tool, ok := rec.ServedTool(st.def.Name)
	if !ok {
		return toolFail("the integration " + rec.Name + " no longer offers this tool")
	}
	if why := a.mayUse(c, rec, st.def.Name, tool.Kind); why != nil {
		return refusedUse(why)
	}
	if why := noRunner(c, rec); why != "" {
		return notNow(why)
	}
	if why := a.unready(c, rec); why != "" {
		return notNow(why)
	}
	ic := a.newIntegrationCall(r, c, rec, st.def.Name, tool.Kind)
	ic.repo = rec.RepositoryOf(args)
	if err := ic.requested(); err != nil {
		res := toolFail(toolStatus(http.StatusUnauthorized) + ": a valid bearer token is required")
		if !errors.Is(err, queue.ErrTreeRevoked) {
			res = toolFail(toolStatus(http.StatusInternalServerError) + ": the call could not be recorded, so it did not leave")
		}
		return res
	}
	ans, err := a.edge(c).CallTool(r.Context(), rec, tool.Name, args)
	var ref *integration.Refused
	if err != nil {
		why, told := callFailed, callFailed
		if errors.As(err, &ref) {
			why, told = ref.Why, a.told(c, rec, ref)
			ic.ended = ref.Ended
		}
		ic.completed(ans.Status, ans.Bytes, why)
		return toolFail("The call through the integration " + rec.Name + " did not complete: " + told)
	}
	why := ""
	if ans.IsError {
		why = "the integration's tool answered with an error"
	}
	ic.completed(ans.Status, ans.Bytes, why)
	text := ans.Text
	if text == "" {
		text = "(the tool answered with no text)"
	}
	return toolResult{Content: []textContent{{"text", text}}, IsError: ans.IsError, said: true}
}

// integrationHTTP passes one request of a turn through an integration's
// http form: GET and POST /api/v0/integrations/{id}/http/{path}.
func (a *API) integrationHTTP(w http.ResponseWriter, r *http.Request, id string) {
	if a.cfg.Integrations == nil {
		writeError(w, http.StatusNotFound, noIntegrations)
		return
	}
	rec, ok := a.cfg.Integrations.Get(id)
	if !ok || rec.HTTP == nil && !rec.Gone() {
		writeError(w, http.StatusNotFound, noIntegration)
		return
	}
	if rec.Gone() {
		writeError(w, http.StatusBadGateway, a.unready(callerOf(r), rec))
		return
	}
	rest := r.PathValue("path")
	p, ok := rec.HTTP.PathFor(r.Method, rest)
	if !ok {
		writeError(w, http.StatusNotFound, "the integration "+rec.Name+" passes no such path")
		return
	}
	if why := integration.Query(r.URL.RawQuery); why != "" {
		writeError(w, http.StatusBadRequest, why)
		return
	}
	c := callerOf(r)
	name := integration.ToolName(rec.Name, p.Name)
	if why := a.mayUse(c, rec, name, p.Kind); why != nil {
		writeJSON(w, http.StatusForbidden, why)
		return
	}
	if why := a.unready(c, rec); why != "" {
		writeError(w, http.StatusBadGateway, why)
		return
	}
	body, refused := integration.Body(r)
	ic := a.newIntegrationCall(r, c, rec, name, p.Kind)
	if err := ic.requested(); err != nil {
		if a.writeKeyEnded(w, r, err) {
			return
		}
		writeError(w, http.StatusInternalServerError, "the call could not be recorded, so it did not leave")
		return
	}
	if refused != nil {
		ic.completed(0, 0, refused.Why)
		writeError(w, http.StatusForbidden, refused.Why)
		return
	}
	sent, err := a.edge(c).Pass(r.Context(), rec, rest, r.URL.RawQuery, r, body, w)
	var ref *integration.Refused
	switch {
	case err == nil:
		ic.completed(sent.Status, sent.Bytes, "")
	case errors.As(err, &ref):
		ic.ended = ref.Ended
		ic.completed(sent.Status, sent.Bytes, ref.Why)
		switch {
		case ref.Status != 0:
			writeError(w, ref.Status, a.told(c, rec, ref))
		case ref.NotSent || sent.Status == 0:
			writeError(w, http.StatusBadGateway, a.told(c, rec, ref))
		}
	default:
		ic.completed(sent.Status, sent.Bytes, callFailed)
	}
}
