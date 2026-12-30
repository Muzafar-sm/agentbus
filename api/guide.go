package api

// The guide, /docs/llms.txt: one page for an agent inside a turn and for an
// assistant outside with a key. Its first line names the version it was built
// into. Then comes a hand-written opening (docs/llms-intro.txt), which teaches
// the nouns and the calls, and a table of every route of the client API,
// generated from the same route list as the OpenAPI description (routes), so
// the page cannot name a route that does not exist or leave one out. It is
// built once, when it is first read. A row is one short line built from the
// route's own fields: its summary, its query names, its body's JSON fields
// and its 2xx answer. Removed routes (answering only 410) are left out, and
// the routes at the permissions level, which many keys forbid, are listed
// apart.

import (
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"

	"github.com/staysup/agentbus/docs"
	"github.com/staysup/agentbus/policy"
)

// guide is the page served at /docs/llms.txt: its first line names the version
// of AgentBus it was built into, so a reader knows which one it describes.
func guide(version string) []byte {
	return append([]byte("# AgentBus "+version+": the guide\n\n"), guideBody()...)
}

// guideBody is the guide after its first line, the same for the life of the
// service.
var guideBody = sync.OnceValue(func() []byte {
	var b strings.Builder
	b.Write(docs.LLMsIntro)
	b.WriteString("\n## Every route\n\n")
	b.WriteString("One line each: `{body fields}` (a `?` ends an optional one), `?query`, `→ status {answer of a 202}`. " +
		"`GET /api/v0/openapi.json` has every parameter and reply.\n")
	var person []string
	for _, t := range tags {
		if t.runner {
			continue
		}
		var rows []string
		for _, rt := range routes {
			if rt.self || rt.tag != t.name || removedRoute(rt) {
				continue
			}
			row := "| `" + rt.method + " " + rt.path + "` | " + guideLine(rt) + " |\n"
			if rt.level == policy.Permissions {
				person = append(person, row)
			} else {
				rows = append(rows, row)
			}
		}
		if len(rows) == 0 {
			continue
		}
		b.WriteString("\n### " + t.name + "\n\n| Route | What it does |\n|---|---|\n")
		for _, r := range rows {
			b.WriteString(r)
		}
	}
	b.WriteString("\n" + permissionsHeading + "\n\n" + permissionsNote + "\n\n| Route | What it does |\n|---|---|\n")
	for _, r := range person {
		b.WriteString(r)
	}
	return []byte(b.String())
})

// permissionsHeading and permissionsNote open the guide's routes at the
// permissions level: a key's policy decides them, as every route.
const (
	permissionsHeading = "### At the permissions level"
	permissionsNote    = "They change the saved agents, the tools, the runners, the keys or the sign-ins. " +
		"A key's policy decides them, as every route: a key that forbids permissions may not call them. " +
		"A turn may call one when the key it acts with allows it."
)

// removedRoute reports a route that only answers 410.
func removedRoute(rt route) bool {
	return len(rt.replies) == 1 && rt.replies[0].status == http.StatusGone
}

// guideLine is a route's row: its summary, its body's fields, its query
// names, and its 2xx answer when it is not a plain 200.
func guideLine(rt route) string {
	line := rt.summary + "."
	if f := guideFields(rt.body); len(f) > 0 {
		line += " `{" + strings.Join(f, ",") + "}`"
	}
	var q []string
	for _, p := range rt.query {
		q = append(q, p.name)
	}
	if len(q) > 0 {
		line += " `?" + strings.Join(q, "&") + "`"
	}
	// The first 2xx that is not a plain 200: 201 made, or 202 queued, which
	// lists its fields since they hold the event the outcome is read by.
	for _, r := range rt.replies {
		if r.status > http.StatusOK && r.status < 300 {
			line += " → " + strconv.Itoa(r.status)
			if f := guideFields(r.body); len(f) > 0 && r.status == http.StatusAccepted {
				line += " `{" + strings.Join(f, ",") + "}`"
			}
			break
		}
	}
	return strings.ReplaceAll(line, "|", `\|`)
}

// guideFields names the JSON fields of a body's type, in order; one marked
// omitempty is optional and ends in "?". A body that is not a struct has none.
func guideFields(v any) []string {
	if v == nil {
		return nil
	}
	t := reflect.TypeOf(v)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	var out []string
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		name, opts, _ := strings.Cut(tag, ",")
		if name == "-" || !f.IsExported() {
			continue
		}
		if f.Anonymous && tag == "" {
			out = append(out, guideFields(reflect.Zero(f.Type).Interface())...)
			continue
		}
		if name == "" {
			name = f.Name
		}
		if strings.Contains(opts, "omitempty") {
			name += "?"
		}
		out = append(out, name)
	}
	return out
}
