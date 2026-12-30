package api

// The secret store's routes (0.7.1, step 1): set, remove and list the
// secrets control keeps, by name. Since step 2 (0.7.1) the model keys are
// its secrets model/<name>, which control's relay and its model lists use. There is no read: no route, no reply and
// no event ever holds a value (credentials.Store). Set and remove are the
// owner's (run.ActAdmin); the list holds names, times, who and versions only.
//
// Every set and remove is recorded as secret.set or secret.removed before it
// answers (RecordSecrets); one whose event cannot be stored is undone. A
// write names the version it read, in If-Match, or If-None-Match: * for a
// name not set yet.

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/staysup/agentbus/credentials"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/integration"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/store"
)

// SecretList is GET /api/v0/secrets.
type SecretList struct {
	Secrets []SecretStatus `json:"secrets" doc:"Every secret control keeps, by name. Never a value."`
}

// SecretStatus is what may be shown of one secret: never its value, a part
// of it or its length.
type SecretStatus struct {
	Name     string     `json:"name" doc:"The secret's name, kind/name, such as model/anthropic."`
	Set      bool       `json:"set" doc:"A value is kept. Its value is never sent."`
	Unusable bool       `json:"unusable,omitempty" doc:"A file is kept under the name but cannot be read as a secret. Set it again."`
	SetAt    *time.Time `json:"set_at,omitempty" doc:"When it was set."`
	SetBy    *event.By  `json:"set_by,omitempty" doc:"Who set it: the person (through a key, named) or an agent's turn."`
	Source   string     `json:"source,omitempty" doc:"The store that keeps it: control, its own store, plain files in its data folder."`
	Version  string     `json:"version,omitempty" doc:"The secret's version: it changes with every set. Send it quoted in If-Match to replace or remove this value."`
}

// SecretSaved is the answer to PUT /api/v0/secrets/{kind}/{name}.
type SecretSaved struct {
	SecretStatus
	Integration *SecretIntegration `json:"integration,omitempty" doc:"For a secret integration/<name>: the integration that takes it, and whether it is ready with it."`
}

// SecretInput is the body of PUT /api/v0/secrets/{kind}/{name}.
type SecretInput struct {
	Value string `json:"value" doc:"The secret, as pasted: one line of 16 to 512 characters with no spaces, not only digits, and not only small letters and . _ : / -, so AgentBus can hide it wherever it would be written. Spaces and line ends around it are removed. It is kept on control and never shown, logged or recorded."`
}

const (
	noSecrets = "this service keeps no secrets: it is not control"
	// atRestDoc says plainly how control keeps a secret (his answer,
	// 2026-12-17).
	atRestDoc = "Control keeps each secret as a plain text file, readable by its OS user only (0600), in the secrets folder of its data folder (0700). It is not encrypted. Anyone who can read your files as you, or a backup of them, can read it. A turn in the box cannot read the data folder; one with no box runs as you and can. "
	noReadDoc = "A secret can be set and removed, never read back: no route, reply, event or log line holds its value. "
)

// secretPart is each part of a secret's name in a path.
var secretPart = regexp.MustCompile(credentials.NamePart)

var secretNameDoc = "The secret's name is kind/name, such as model/anthropic: each part small letters, digits, - and _, at most 64 characters, starting with a letter or a digit. Another shape gets 404."

var secretWriteHeaders = []param{
	{name: "If-Match", doc: "The secret's version from GET /api/v0/secrets, quoted, or * for whatever is kept. Send this or If-None-Match."},
	{name: "If-None-Match", doc: "* to set a name that has no value yet. Send this or If-Match."},
}

var (
	secretChanged  = fail(http.StatusPreconditionFailed, "The secret is not at the version named: it changed since it was read, it was set when If-None-Match: * expected none, or it was removed. GET /api/v0/secrets again.")
	secretNoMatch  = fail(http.StatusPreconditionRequired, "Neither If-Match nor If-None-Match: * was sent.")
	secretNotKept  = fail(http.StatusInternalServerError, "The secret could not be kept, or its event could not be stored. Nothing changed, unless error says the change could not be undone (GET /api/v0/secrets shows what is kept), or that a remove was made and recorded but its old file is not yet deleted (the next change or start tries again, or error says the file is kept and how to clear it).")
	secretsMissing = fail(http.StatusNotFound, noSecrets+", or the path is no secret's name.")
)

var secretRoutes = []route{
	{method: "GET", path: "/api/v0/secrets", op: "listSecrets", level: policy.Permissions, in: inNone,
		tag:     "Settings",
		summary: "List secrets",
		doc: "The secrets control keeps, by name: whether each is set, when, by whom, the store that keeps it, and its version. Never a value. " +
			noReadDoc + atRestDoc + "Which secrets are set is at level permissions, as their writes are: a caller whose key forbids permissions gets 403. No body is read.",
		replies: []reply{ok(200, SecretList{}, "The secrets."), badRequest, fail(404, noSecrets), storeFailed},
		serve:   plain((*API).listSecrets)},
	{method: "PUT", path: "/api/v0/secrets/{kind}/{name}", op: "setSecret", level: policy.Permissions, in: inNone,
		tag:     "Settings",
		summary: "Set a secret",
		doc: "Keep a secret under its name, in place of any value set before. " + secretNameDoc + " " +
			"Name the version you read: If-Match with the version GET /api/v0/secrets lists, quoted, or * for whatever is kept; or If-None-Match: * for a name with nothing kept. " +
			"The set is recorded as secret.set, with the name, the new version and who set it, before the reply; a set whose event cannot be stored is undone. " +
			noReadDoc + atRestDoc +
			"Model keys are secrets of kind model: model/anthropic (claude's access api), model/openai (codex's), model/gemini (agy's), model/openrouter (access openrouter) and model/xai (the xai provider). " +
			"Control's relay sends each agent's model calls with its key, which the agent never holds (it gets a placeholder); a turn whose key is not set is refused before it starts with the name to set. A key is used only for its own vendor's host. " +
			"The cockpit's Keys tab reads whether each is set from api_keys in GET /api/v0/subscriptions too. " +
			"An integration's secret, integration/<name>, is the setting of an integration that is added (POST /api/v0/integrations). It adds none: with no integration of that name the set gets 409, and nothing is kept or sent. " +
			"It goes to the addresses the integration's package names in this release, and to no other; hosts on the reply names them. " +
			"The set binds the integration to the new version, so a call started before the set is refused and one after takes the new value, and the service's tools are read once with it, which says whether it takes it; the tools read are served from then on, and a read that fails keeps those there were. " +
			"integration on the reply says whether it is ready. When the service refused the token or could not be reached, the reply is still 200: the secret is kept, and why says what happened. Set it again to try again. The reply waits for the service, 30 seconds at most. " +
			"The reply is the secret's status, with its new version, which ETag also carries. It is at permissions, for an API key and a turn alike.",
		body:    SecretInput{},
		headers: secretWriteHeaders,
		replies: []reply{ok(200, SecretSaved{}, "Kept."), badRequest, secretsMissing, fail(http.StatusConflict, "For integration/<name>: no integration of that name is added, it takes no secret, or its package is not in this release; error says which. Nothing was kept or sent."), secretChanged, secretNoMatch, secretNotKept},
		serve:   plain((*API).setSecret)},
	{method: "DELETE", path: "/api/v0/secrets/{kind}/{name}", op: "removeSecret", level: policy.Permissions, in: inNone,
		tag:     "Settings",
		summary: "Remove a secret",
		doc: "Forget a secret. " + secretNameDoc + " " +
			"Name the version you read in If-Match, quoted, or * for whatever is kept. Nothing kept under the name is not an error and records nothing, unless If-Match names a version, which gets 412. " +
			"The remove is recorded as secret.removed, with the name and who removed it, before the reply; a remove whose event cannot be stored is undone. " +
			"Control removes the file; a backup of it is yours to remove. No body is read. It is at permissions, for an API key and a turn alike.",
		headers: secretWriteHeaders[:1],
		replies: []reply{{status: 204, doc: "Removed, or nothing was kept.", empty: true}, badRequest, secretsMissing, secretChanged, secretNoMatch, secretNotKept},
		serve:   plain((*API).removeSecret)},
}

// secretName is the request's secret name, or false once it has answered.
func secretName(w http.ResponseWriter, r *http.Request) (credentials.Name, bool) {
	n, err := credentials.NameOf(r.PathValue("kind"), r.PathValue("name"))
	if err != nil {
		writeError(w, http.StatusNotFound, "no such API path: "+credentials.ErrBadName.Error())
		return credentials.Name{}, false
	}
	return n, true
}

// secretExpect is what a write expects, from If-Match and If-None-Match,
// or false once it has answered.
func secretExpect(w http.ResponseWriter, r *http.Request, none bool) (credentials.Expect, bool) {
	m, nm := strings.TrimSpace(r.Header.Get("If-Match")), strings.TrimSpace(r.Header.Get("If-None-Match"))
	switch {
	case m != "" && nm != "":
		writeError(w, http.StatusBadRequest, "send If-Match or If-None-Match, not both")
		return credentials.Expect{}, false
	case nm != "":
		if !none || nm != "*" {
			writeError(w, http.StatusBadRequest, "If-None-Match takes only *, on a set")
			return credentials.Expect{}, false
		}
		return credentials.Expect{None: true}, true
	case m == "*":
		return credentials.Expect{Any: true}, true
	case m != "":
		v, err := strconv.Unquote(m)
		if err != nil || v == "" || v == "*" {
			writeError(w, http.StatusBadRequest, "If-Match must be a quoted version, as GET /api/v0/secrets lists it, or *")
			return credentials.Expect{}, false
		}
		return credentials.Expect{Version: v}, true
	}
	msg := "send If-Match with the secret's version from GET /api/v0/secrets, or *"
	if none {
		msg += ", or If-None-Match: * for a name with nothing kept"
	}
	writeError(w, http.StatusPreconditionRequired, msg)
	return credentials.Expect{}, false
}

// secretStatus is s as the API shows it.
func secretStatus(s credentials.Status) SecretStatus {
	out := SecretStatus{Name: s.Name.String(), Set: s.Set, Unusable: s.Unusable, Source: s.Source, Version: s.Version}
	if s.Set {
		at := s.SetAt
		out.SetAt = &at
	}
	if len(s.SetBy) > 0 {
		var by event.By
		if json.Unmarshal(s.SetBy, &by) == nil && by.Kind != "" {
			out.SetBy = &by
		}
	}
	return out
}

// secretWriteFailed answers a set or remove that failed, in fixed words.
func (a *API) secretWriteFailed(w http.ResponseWriter, r *http.Request, err error) {
	if a.writeKeyEnded(w, r, err) {
		return
	}
	switch {
	case errors.Is(err, credentials.ErrBadValue):
		writeError(w, http.StatusBadRequest, credentials.ErrBadValue.Error())
	case errors.Is(err, credentials.ErrChanged):
		writeError(w, http.StatusPreconditionFailed, "the secret is not at the version named; GET /api/v0/secrets again")
	case errors.Is(err, credentials.ErrNotUndone):
		writeError(w, http.StatusInternalServerError, credentials.ErrNotUndone.Error())
	case errors.Is(err, credentials.ErrNotCleaned):
		writeError(w, http.StatusInternalServerError, credentials.ErrNotCleaned.Error())
	case errors.Is(err, credentials.ErrNotCleanedKept):
		writeError(w, http.StatusInternalServerError, credentials.ErrNotCleanedKept.Error())
	default:
		writeError(w, http.StatusInternalServerError, "the secret could not be changed, and nothing changed")
	}
}

func (a *API) listSecrets(w http.ResponseWriter, r *http.Request) {
	if !noBody(w, r) {
		return
	}
	if a.cfg.Secrets == nil {
		writeError(w, http.StatusNotFound, noSecrets)
		return
	}
	list, err := a.cfg.Secrets.List()
	if err != nil {
		a.internal(w)
		return
	}
	out := SecretList{Secrets: make([]SecretStatus, 0, len(list))}
	for _, s := range list {
		out.Secrets = append(out.Secrets, secretStatus(s))
	}
	writeJSON(w, http.StatusOK, out)
}

// secretIsAgentBusToken: a model key set to a token AgentBus minted.
const secretIsAgentBusToken = "this value is a token of AgentBus, not the vendor's key, and AgentBus never sends one to a vendor; nothing was set"

// readSecret is the secret a body carried in sent, which it empties, or false
// once it has answered. Every route that takes a value reads it here, first of
// all it does with the body: from then on this process hides it in all it
// writes (credentials.NewValue), whatever the request comes to. A call_api that
// carries one is recorded without it (event.WithoutSecret).
func readSecret(w http.ResponseWriter, sent *string) (credentials.Value, bool) {
	v, err := credentials.NewValue([]byte(*sent))
	*sent = ""
	if err != nil {
		writeError(w, http.StatusBadRequest, credentials.ErrBadValue.Error())
	}
	return v, err == nil
}

func (a *API) setSecret(w http.ResponseWriter, r *http.Request) {
	if a.cfg.Secrets == nil {
		writeError(w, http.StatusNotFound, noSecrets)
		return
	}
	n, ok := secretName(w, r)
	if !ok {
		return
	}
	var in SecretInput
	if !decodeObject(r, &in) {
		writeError(w, http.StatusBadRequest, "the body must be one JSON object with value")
		return
	}
	v, ok := readSecret(w, &in.Value)
	if !ok {
		return
	}
	// A model key that carries a token AgentBus minted is a paste mistake,
	// and AgentBus never sends one to a vendor. The value is read as it is
	// kept, after NewValue trims it (Codex, 2026-12-22: a leading space got
	// a token past a check of the value as sent), by the guard's own answer.
	if strings.HasPrefix(n.String(), credentials.ModelKind+"/") && v.CarriesAgentBusToken() {
		writeError(w, http.StatusBadRequest, secretIsAgentBusToken)
		return
	}
	expect, ok := secretExpect(w, r, true)
	if !ok {
		return
	}
	// An integration's secret is its setting: with no integration to take it,
	// none is kept. The set binds the integration to the new version
	// (integration.Record.SecretVersion), in one step: no remove or add of it
	// comes between.
	integ, isInteg := strings.CutPrefix(n.String(), "integration/")
	var s credentials.Status
	var err error
	made := false
	set := func() (string, error) {
		var err error
		s, err = a.cfg.Secrets.Set(n, v, credentials.Write{By: actorOf(r), Expect: expect})
		made = err == nil
		return s.Version, err
	}
	switch {
	case !isInteg:
		err = a.withLive(r, func() error { _, err := set(); return err })
	case a.cfg.Integrations == nil:
		err = integration.ErrNotFound
	default:
		err = a.cfg.Integrations.Bind(integrationCaller(r), integ, set)
	}
	a.forgetKeyModels(n)
	switch {
	case err == nil:
	case made:
		writeError(w, http.StatusInternalServerError, "the secret was set, but the integration "+integ+" could not be bound to it: its calls are refused until the secret is set again, or the integration removed and added again")
		return
	case errors.Is(err, integration.ErrNotFound):
		writeError(w, http.StatusConflict, "no integration "+integ+" is added, so nothing was kept or sent: add it first with POST /api/v0/integrations, then set its secret")
		return
	case errors.Is(err, integration.ErrGone):
		writeError(w, http.StatusConflict, "the integration "+integ+" has no package in this release of AgentBus, so nothing was kept or sent: it can only be removed")
		return
	case errors.Is(err, integration.ErrNoSecret):
		writeError(w, http.StatusConflict, "the integration "+integ+" takes no secret, so nothing was kept or sent")
		return
	default:
		a.secretWriteFailed(w, r, err)
		return
	}
	out := SecretSaved{SecretStatus: secretStatus(s)}
	if rec, kept := a.cfg.Integrations.Get(integ); isInteg && kept {
		// After the set is made and recorded, and with no lock held: the
		// service may take its time, and nothing here undoes the set.
		now, err := a.checkIntegration(r, rec)
		if a.writeKeyEnded(w, r, err) {
			return
		}
		out.Integration = &SecretIntegration{Name: now.Name, Title: now.Title, Hosts: now.Hosts(), ToolsRead: now.ToolsRead, IntegrationState: now.IntegrationState}
		// The version kept, not the one shown: a caller who may not list
		// secrets is shown none.
		if last, _ := a.cfg.Integrations.Get(integ); err == nil && last.SecretVersion != s.Version {
			// Another set, or a removal, came since: what is kept now says
			// nothing of this value.
			out.Integration = &SecretIntegration{Name: integ, IntegrationState: IntegrationState{
				Why: "the secret was set again or removed since this one was saved; GET /api/v0/integrations says whether it is ready"}}
		}
		if err != nil {
			out.Integration = &SecretIntegration{Name: integ, IntegrationState: IntegrationState{SecretSet: shown(true),
				Why: "the secret was saved, but its integration could not be brought up to date with it; GET /api/v0/integrations says whether it is ready"}}
		}
	}
	w.Header().Set("ETag", strconv.Quote(s.Version))
	w.Header().Set("Access-Control-Expose-Headers", "ETag")
	writeJSON(w, http.StatusOK, out)
}

func (a *API) removeSecret(w http.ResponseWriter, r *http.Request) {
	if !noBody(w, r) {
		return
	}
	if a.cfg.Secrets == nil {
		writeError(w, http.StatusNotFound, noSecrets)
		return
	}
	n, ok := secretName(w, r)
	if !ok {
		return
	}
	expect, ok := secretExpect(w, r, false)
	if !ok {
		return
	}
	err := a.withLive(r, func() error {
		return a.cfg.Secrets.Remove(n, credentials.Write{By: actorOf(r), Expect: expect})
	})
	a.forgetKeyModels(n)
	if err != nil {
		a.secretWriteFailed(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// forgetKeyModels drops the list of models fetched with n, when n is a
// model key (model/<name>): it was replaced or removed.
func (a *API) forgetKeyModels(n credentials.Name) {
	if kind, name, _ := strings.Cut(n.String(), "/"); kind == credentials.ModelKind {
		a.forgetModels(name)
	}
}

// SecretEvent is the event of a secret's change: names, never a value.
func SecretEvent(c credentials.Change) event.Event {
	kind := event.SecretSet
	if c.Kind == credentials.ChangeRemoved {
		kind = event.SecretRemoved
	}
	e := event.Event{ID: newEventID(), Kind: kind, Time: c.Time.UTC(), Secret: c.Name.String(),
		SecretSource: c.Source, SecretVersion: c.Version}
	if len(c.By) > 0 {
		var by event.By
		if json.Unmarshal(c.By, &by) == nil && by.Kind != "" {
			e.By = &by
		}
	}
	return e
}

// RecordSecrets is control's secret store's record (credentials.Files.Record):
// it stores each change's event, with a line in the service log, and says
// when it could not, so the store undoes the change.
func RecordSecrets(st *store.Store, logf func(string, ...any)) func(credentials.Change) error {
	return func(c credentials.Change) error {
		e := SecretEvent(c)
		if logf != nil {
			logf("%s name=%s", e.Kind, e.Secret)
		}
		if _, _, err := st.Append(e); err != nil {
			if logf != nil {
				logf("store.error what=%s", e.Kind)
			}
			return err
		}
		return nil
	}
}
