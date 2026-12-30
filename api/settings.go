package api

// GET /api/v0/settings: the settings database's state. The values it keeps
// (home_files, the history budget) have no route, and
// nothing in the service changes them.
//
// A change an earlier release stored and had not recorded yet still reaches the
// record, as its settings.changed event (RecordSettings).

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

// SettingsInfo is the body of GET /api/v0/settings.
type SettingsInfo struct {
	Version       int64      `json:"version" doc:"The settings version: it moves up by one with every change of a value it keeps. Each turn records the version it started under (settings_version on turn.started). Also the ETag."`
	Created       time.Time  `json:"created" doc:"When the settings database was made."`
	Changed       *time.Time `json:"changed,omitempty" doc:"When the settings last changed. Absent when they never did."`
	Imported      *time.Time `json:"imported,omitempty" doc:"When a release before 0.7.1 imported the settings files of 0.4 and before into the database. Absent when no import ran: 0.7.1 and later import nothing."`
	ImportedFiles []string   `json:"imported_files" doc:"The files that import read: permissions.toml, instructions.md and agents.json, those that were there. Empty when no import ran."`
}

// settingsDB is a store that keeps a settings database: control's.
type settingsDB interface {
	Info() (settings.Info, error)
}

// SettingsEvent is the settings.changed event of a change.
func SettingsEvent(c settings.Change) event.Event {
	e := event.Event{ID: c.ID, Kind: event.SettingsChanged, Time: c.Time.UTC(), Setting: c.Setting,
		Keys: c.Keys, File: c.File, SettingsVersion: c.Version}
	// Who made it, stored with the change. A by that does
	// not read as one names nobody, as AgentBus's own changes do.
	if len(c.By) > 0 {
		var by event.By
		if json.Unmarshal(c.By, &by) == nil && by.Kind != "" {
			e.By = &by
		}
	}
	return e
}

// actorOf is who r acts as, as the record's by in JSON, for a change it makes:
// the person through the key control named, or the agent's turn.
func actorOf(r *http.Request) json.RawMessage {
	b, _ := json.Marshal(jobs.EventBy(askedBy(r)))
	return b
}

// RecordSettings is the settings database's sink (settings.DB.SetSink): it
// stores a change's event in the record once, however often it is handed
// the same change.
func RecordSettings(st *store.Store) func(settings.Change) error {
	return func(c settings.Change) error {
		_, err := st.AppendOnce(SettingsEvent(c))
		return err
	}
}

var (
	noSettings = fail(http.StatusNotFound, "This service has no settings store.")
)

var settingsRoutes = []route{
	{method: "GET", path: "/api/v0/settings", op: "getSettings", level: policy.Read, in: inNone,
		tag:     "Settings",
		summary: "Read the settings' state",
		doc: "The settings database's state: the settings version, when the settings last changed, " +
			"and what an older release's one-time import of the settings files read.\n\n" +
			"Control keeps the settings in settings.db in its data folder: home_files and the history budget, each its default in the code until changed. No route reads or changes them. " +
			"What an agent may do is no setting: it is its key's policy (GET /api/v0/keys). " +
			"No release since 0.7.1 copies the data folder, imports the files of 0.4, or writes old defaults: upgrade from a release older than 0.7.0 through 0.7.0 first.\n\nETag and Settings-Version are the settings version.",
		replies:   []reply{ok(200, SettingsInfo{}, "The settings' state."), noSettings, fail(http.StatusInternalServerError, "The settings could not be read.")},
		versioned: true,
		serve:     plain((*API).getSettings)},
}

// SettingsVersionHeader carries the settings version an answer's value
// belongs to.
const SettingsVersionHeader = "Settings-Version"

// settingsExposed are the headers a page on another origin may read from a
// settings answer.
const settingsExposed = "ETag, " + SettingsVersionHeader

// settingsVersionDoc says what SettingsVersionHeader holds, in the spec.
const settingsVersionDoc = "The settings version the value in this answer belongs to, read with it in one transaction: " +
	"it moves up by one with every change of the policy, so of two answers the one with the higher number is newer. " +
	"ETag holds the same number."

// settingsInfo is the body of GET /api/v0/settings.
func settingsInfo(in settings.Info) SettingsInfo {
	out := SettingsInfo{Version: in.Version, Created: in.Created.UTC(), ImportedFiles: append([]string{}, in.Files...)}
	if !in.Changed.IsZero() {
		t := in.Changed.UTC()
		out.Changed = &t
	}
	if !in.Imported.IsZero() {
		t := in.Imported.UTC()
		out.Imported = &t
	}
	return out
}

// GET /api/v0/settings
func (a *API) getSettings(w http.ResponseWriter, _ *http.Request) {
	db, ok := a.cfg.Settings.(settingsDB)
	if !ok {
		writeError(w, http.StatusNotFound, "this service keeps no settings database: a runner's settings are the server's")
		return
	}
	in, err := db.Info()
	if err != nil {
		a.internal(w)
		return
	}
	v := strconv.FormatInt(in.Version, 10)
	w.Header().Set("ETag", strconv.Quote(v))
	w.Header().Set(SettingsVersionHeader, v)
	// A page on another origin reads them only when they are exposed.
	w.Header().Set("Access-Control-Expose-Headers", settingsExposed)
	writeJSON(w, http.StatusOK, settingsInfo(in))
}
