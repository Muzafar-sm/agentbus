package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/packages"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// notNamed are the fields that hold an id or a name and have no tag, and why.
var notNamed = map[string]string{
	"Automation.ID":      "what the event is about: its guard has asked",
	"Automation.Name":    "what the event is about: its guard has asked",
	"Automation.Run":     "what the event is about: its guard has asked",
	"Automation.On":      "the automation's own schedule or event",
	"Automation.Session": "the run's own, or its step's",
	"Automation.Turn":    "the run's own, or its step's",
	"Automation.Step":    "a step of the run's own file",
	"Automation.Tool":    "a tool the run's own file names",
	"On.ID":              "what the event is about: its guard has asked",
	"On.Subject":         "the one turn or command of an on made before 0.6.8, asked by the session it delivers to",

	"OnView.ID":     "what the view is about",
	"OnView.Turn":   "the one turn or command of an on made before 0.6.8, asked by the session it delivers to",
	"OnView.Starts": "the turn a timer starts, as it was sent: who may read the timer reads it",

	"RunFacts.ID":         "what the view is about: its route has asked",
	"RunFacts.Automation": "what the view is about: its route has asked",
	"RunFacts.FailedStep": "a step of the run's own file",
	"RunView.Session":     "the run's own",
	"RunView.Turn":        "the run's own",
	"RunStep.ID":          "a step of the run's own file",
	"RunStep.Uses":        "a tool the run's own file names",
	"RunStep.Turn":        "the step's own turn: its result is shown beside it",
	"RunStep.Session":     "the step's own",

	"AutomationFacts.Name": "what the view is about: its route has asked",
	"AutomationFacts.On":   "the automation's own file",
	"AutomationView.ID":    "what the view is about: its route has asked",
	"AutomationView.File":  "the automation's own file",
}

// wordsOnly are the fields, by their JSON names, in which AgentBus puts no id and no
// name of a thing, and why. An error is not one: it is tagged reason.
var wordsOnly = map[string]string{
	"kind":         "person or agent",
	"event":        "a word of a fixed list: what an on waits for",
	"report":       "done or every",
	"reason":       "a word of a fixed list: why an on ended or skipped",
	"trigger":      "a word of a fixed list: what started a run",
	"state":        "a word of a fixed list",
	"start":        "schedule, event or call",
	"every":        "an interval, as the person wrote it",
	"cron":         "five fields of times, as the person wrote them",
	"timezone":     "a zone of the IANA list",
	"at":           "a time with its offset, as the person wrote it",
	"digest":       "a hash of the file",
	"title":        "the automation's own file, which its reader reads",
	"summary":      "the automation's own file, which its reader reads",
	"package_file": "the automation's own file, which its reader reads",
	"inputs":       "content: what a caller gave",
	"with":         "content: what the file and a caller gave",
	"answer":       "content: what an agent, a service or a call said",
	"step_fields":  "content: fields of that answer",
	"outputs":      "content: made of those answers by the file",
	"result":       "content: a step's answer",
}

// Every field of these types that can hold an id or a name says what it names, or
// is excused above. A new one fails here until it does.
func TestEveryNameSaysWhatItNames(t *testing.T) {
	t.Parallel()
	excused, words, seen := map[string]bool{}, map[string]bool{}, map[reflect.Type]bool{}
	var look func(ty reflect.Type, inEvent, inList bool)
	look = func(ty reflect.Type, inEvent, inList bool) {
		for ty.Kind() == reflect.Pointer || ty.Kind() == reflect.Slice {
			ty = ty.Elem()
		}
		if ty.Kind() != reflect.Struct || seen[ty] || !strings.Contains(ty.PkgPath(), "agentbus") {
			return
		}
		seen[ty] = true
		for i := range ty.NumField() {
			f := ty.Field(i)
			if jsonName(f) == "-" {
				continue // never sent
			}
			at := ty.Name() + "." + f.Name
			kind, by, leave := named(f)
			if inEvent && (leave && inList || kind == "reason") {
				t.Errorf("%s: a field in a list cannot be left out of an event, nor a reason told there (resent)", at)
			}
			if notNamed[at] != "" {
				excused[at] = true
				if kind != "" {
					t.Errorf("%s is tagged and excused", at)
				}
				continue
			}
			in := f.Type
			for in.Kind() == reflect.Pointer || in.Kind() == reflect.Slice && in != reflect.TypeFor[json.RawMessage]() {
				in = in.Elem()
			}
			text := in.Kind() == reflect.String || in == reflect.TypeFor[json.RawMessage]() || in.Kind() == reflect.Map || in.Kind() == reflect.Interface
			switch {
			case kind == "" && !text:
				look(f.Type, inEvent, inList || f.Type.Kind() == reflect.Slice)
			case kind == "" && wordsOnly[jsonName(f)] != "":
				words[jsonName(f)] = true
			case kind == "reason" && f.Type.Kind() == reflect.String && by == "" && !leave:
				if k, there := ty.FieldByName("Kept"); !there || k.Type != reflect.TypeFor[kept]() {
					t.Errorf("%s has no Kept beside it, which says who is told it", at)
				}
			case kind == "":
				t.Errorf("%s holds text and does not say what it names: give it the tag names, or a reason here", at)
			case !slices.Contains(nameKinds, kind) || in.Kind() != reflect.String && f.Type.Kind() != reflect.Pointer:
				t.Errorf("%s names a %q, of a %s", at, kind, in)
			}
			of := ty
			if in.Kind() == reflect.Struct {
				of = in // it is named by a field of its own
			}
			if of, there := of.FieldByName(by); by != "" && (!there || of.Type.Kind() != reflect.String) {
				t.Errorf("%s is of %q, which is no text beside it", at, by)
			}
		}
	}
	for _, v := range []any{event.On{}, event.Automation{}, event.By{}} {
		look(reflect.TypeOf(v), true, false)
	}
	for _, v := range []any{OnView{}, RunView{}, AutomationFacts{}, AutomationView{}} {
		look(reflect.TypeOf(v), false, false)
	}
	for at := range notNamed {
		if !excused[at] {
			t.Errorf("%s is excused and is no field here", at)
		}
	}
	for name := range wordsOnly {
		if !words[name] {
			t.Errorf("%s is excused and is no field here", name)
		}
	}
	// Of an event itself, and of a turn's origin, the walker reads these alone.
	for ty, want := range map[reflect.Type]string{reflect.TypeFor[event.Event](): "Owners By JobSession", reflect.TypeFor[event.Origin](): "Title"} {
		var got []string
		for i := range ty.NumField() {
			if f := ty.Field(i); f.Tag.Get("names") != "" {
				got = append(got, f.Name)
			}
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%s: %v are tagged, want %s", ty, got, want)
		}
	}
}

// eventFields are the fields an event of an on or an automation may have, by their
// JSON names. id and idempotency_key are made of ids the fields beside them hold, and
// owner and for are the record's one owner.
var eventFields = strings.Fields("id seq kind time by on automation job_session state error idempotency_key request_hash owner for error_of")

// The events really recorded hold no other field, so none can name a thing unasked.
func (x *autoEnv) holdsNoOther(t *testing.T) {
	t.Helper()
	recs, err := x.store.After(0, store.Filter{}, 100000)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if !strings.HasPrefix(string(r.Kind), "on.") && !strings.HasPrefix(string(r.Kind), "automation.") {
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(r.Data, &fields); err != nil {
			t.Fatal(err)
		}
		for name, v := range fields {
			if string(v) != `""` && !slices.Contains(eventFields, name) {
				t.Errorf("a %s holds %s, which nothing asks for", r.Kind, name)
			}
		}
	}
}

// stream is every event so far as bearer is sent it, by the seq it is sent with.
func (x *autoEnv) stream(t *testing.T, bearer string) (evs []event.Event, seqs []string) {
	t.Helper()
	if _, _, err := x.store.Append(event.Event{ID: queue.NewID("evt_"), Kind: "x.test.end", Session: "s_end", Time: x.at}); err != nil {
		t.Fatal(err)
	}
	// Up to the newest marker, whichever others are before it.
	n := len(kindEvents(t, x.env, "x.test.end"))
	raw := streamUntilN(t, x.env, bearer, "x.test.end", n)
	for _, m := range strings.Split(raw, "\n\n") {
		id, rest, _ := strings.Cut(strings.TrimPrefix(m, "\n"), "\n")
		_, data, ok := strings.Cut(rest, "data: ")
		var e event.Event
		if !ok || json.Unmarshal([]byte(data), &e) != nil {
			continue
		}
		evs, seqs = append(evs, e), append(seqs, id)
	}
	return evs, seqs
}

func ofKind(evs []event.Event, kind event.Kind) (out []event.Event) {
	for _, e := range evs {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// adder is a turn whose agent's key may add an automation, as one with the Copy
// lines may not.
func (x *autoEnv) adder(t *testing.T) Started {
	t.Helper()
	saveAgent(t, x.env, "POST", "/api/v0/agents", `{"name":"Adder","harness":"claude","access":"subscription","mode":"direct"}`)
	return x.session(t, "Adder")
}

// byKinds are the kinds of events of ons and automations that say who did it.
var byKinds = []event.Kind{event.OnRegistered, event.AutomationAdded, event.AutomationRunEnded, event.AutomationRemoved}

// Who added, stopped and removed an automation, and made its on, is left out,
// whole, for a reader who may not read it, and the event is sent all the same,
// under the seq it has: a person's key to an agent with the Builder's lines, and a turn
// of a session one may not read. The record keeps it.
func TestWhoDidItIsLeftOutAndTheEventStays(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	w := x.adder(t)
	lines, _ := json.Marshal(policy.Spec{Forbid: []policy.Rule{{Action: "permissions"}, {Action: "applyWorkspace"}}})
	copyKey := madeWith(t, x, string(lines))
	private := madeWith(t, x, `{"forbid":[{"action":"read","on":"Session::`+w.Session+`"}]}`)
	for _, c := range []struct{ name, maker, reader, hides string }{
		{"a person, to an agent with the Builder's lines", token, copyKey, "key_"},
		{"a turn, to one that may not read its session", "tok_" + w.Turn, private, w.Session},
	} {
		name := "a" + strings.ToLower(queue.NewID(""))[:8]
		_, seqs := x.stream(t, token)
		from := len(seqs)
		x.added(t, c.maker, startedBy(strings.Replace(gapScan, "gap_scan", name, 1), hourly+"\n  call: {}"), nil)
		x.loop(t)
		run := x.run(t, c.maker, name, `{}`)
		for _, call := range [][2]string{{"POST", "/api/v0/automations/runs/" + run + "/stop"}, {"DELETE", "/api/v0/automations/" + name}} {
			if code, raw := with(t, x.env, c.maker, call[0], call[1], ""); code >= 300 {
				t.Fatalf("%s: %v: %d %s", c.name, call, code, raw)
			}
		}
		x.loop(t)
		all, allSeqs := x.stream(t, token)
		sent, sentSeqs := x.stream(t, c.reader)
		all, allSeqs = all[from:], allSeqs[from:]
		for _, kind := range byKinds {
			whole, got := ofKind(all, kind), ofKind(sent, kind)
			got = got[max(0, len(got)-len(whole)):]
			if len(whole) == 0 || len(got) != len(whole) {
				t.Errorf("%s: %d of %d %s are sent", c.name, len(got), len(whole), kind)
				continue
			}
			for i := range whole {
				if whole[i].By == nil {
					t.Errorf("%s: the root is not told who: %+v", c.name, whole[i])
				}
				if b, _ := json.Marshal(got[i]); got[i].By != nil || got[i].ID != whole[i].ID || kind != event.AutomationRunEnded && c.hides == w.Session && strings.Contains(string(b), c.hides) {
					t.Errorf("%s: %s is sent as %s", c.name, kind, b)
				}
			}
		}
		for i, e := range all {
			if j := slices.IndexFunc(sent, func(s event.Event) bool { return s.ID == e.ID }); j >= 0 && sentSeqs[j] != allSeqs[i] {
				t.Errorf("%s: %s is sent as %s, and is %s", c.name, e.ID, sentSeqs[j], allSeqs[i])
			}
		}
	}
	x.holdsNoOther(t)
}

// An on made by a turn of a session the reader may not read is listed, and not by
// whom; the ons of a key with listOns alone, and the maker's session there, stay.
func TestAnOnDoesNotSayWhoMadeIt(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	w := x.adder(t)
	x.added(t, "tok_"+w.Turn, startedBy(gapScan, hourly), nil)
	list := func(bearer string) string {
		code, raw := with(t, x.env, bearer, "GET", "/api/v0/ons", "")
		if code != http.StatusOK || !strings.Contains(raw, `"automation":"gap_scan"`) {
			t.Fatalf("%d %s", code, raw)
		}
		return raw
	}
	private := madeWith(t, x, `{"forbid":[{"action":"read","on":"Session::`+w.Session+`"}]}`)
	if got := list(private); strings.Contains(got, w.Session) || strings.Contains(got, w.Turn) || strings.Contains(got, `"by"`) {
		t.Errorf("it names its maker: %s", got)
	}
	for _, lines := range []string{`{}`, `{"allow":[{"action":"listOns"},{"action":"getAutomation"}]}`} {
		if got := list(madeWith(t, x, lines)); !strings.Contains(got, w.Session) || !strings.Contains(got, w.Turn) {
			t.Errorf("with %s: %s", lines, got)
		}
	}
}

// The key an automation belongs to, and the one a run acts with, are named to who may
// read that key and to whoever acts with it, in the views, the ons and the events; to
// another the field alone is left out, and all else is sent as it is.
func TestAKeyIsNamedToWhoMayReadIt(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	const noKeys = `"policy":{"forbid":[{"action":"getKey"}]}`
	owner, starter := keyWith(t, x.env, token, "owner", noKeys), keyWith(t, x.env, token, "starter", noKeys)
	blind, reader := madeWith(t, x, `{"forbid":[{"action":"getKey"}]}`), madeWith(t, x, `{"forbid":[{"action":"removeOn"}]}`)
	x.added(t, owner.Key, startedBy(gapScan, hourly+"\n  call: {}"), nil)
	x.goes(t, time.Hour)
	due, called := x.nRuns(t, "gap_scan", 1)[0].ID, x.run(t, starter.Key, "gap_scan", `{}`)
	whole, wholeSeqs := x.stream(t, token)
	for bearer, sees := range map[string][2]bool{token: {true, true}, reader: {true, true}, owner.Key: {true, false}, starter.Key: {false, true}, blind: {false, false}} {
		for path, of := range map[string]struct {
			id   string
			sees bool
		}{
			"/api/v0/automations/gap_scan":       {owner.ID, sees[0]},
			"/api/v0/ons":                        {owner.ID, sees[0]},
			"/api/v0/automations/runs/" + due:    {owner.ID, sees[0]},
			"/api/v0/automations/runs/" + called: {starter.ID, sees[1]},
		} {
			code, raw := with(t, x.env, bearer, "GET", path, "")
			if code != http.StatusOK || strings.Contains(raw, of.id) != of.sees || strings.Contains(raw, `"key":"key_`) != of.sees {
				t.Errorf("%s, sees %v: %d %s", path, of.sees, code, raw)
			}
		}
		sent, seqs := x.stream(t, bearer)
		n := 0
		for i, e := range whole {
			if e.Automation == nil || e.Automation.KeyID == "" {
				continue
			}
			n++
			j := slices.IndexFunc(sent, func(o event.Event) bool { return o.ID == e.ID })
			if j < 0 || seqs[j] != wholeSeqs[i] {
				t.Fatalf("%s is not sent", e.Kind)
			}
			told := map[string]bool{owner.ID: sees[0], starter.ID: sees[1]}[e.Automation.KeyID]
			want, of := e, *e.Automation
			if !told {
				of.KeyID = ""
			}
			want.Automation, want.By = &of, sent[j].By
			if !reflect.DeepEqual(sent[j], want) || !told && sent[j].By != nil && sent[j].By.KeyID != "" {
				t.Errorf("%s, told %v, is sent as\n%+v %+v, want\n%+v", e.Kind, told, sent[j], sent[j].Automation, of)
			}
		}
		if n != 3 {
			t.Errorf("%d events name a key, want 3", n)
		}
	}
	x.holdsNoOther(t)
}

// The start of a run says the runs it is below, however far up, to who may read
// each of them; and an older one is asked alike.
func TestARunBelowOneThatMayNotBeRead(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	x.add(t, strings.Replace(gapScan, "gap_scan", "low", 1))
	x.add(t, runsAnother("mid", "low"))
	x.add(t, strings.Replace(runsAnother("top", "mid"), "{inputs: {repo: x/y}}", "{}", 1))
	up := x.run(t, token, "top", `{}`)
	x.loop(t)
	low := x.nRuns(t, "low", 1)[0].ID
	starts := func(bearer string) (out []string) {
		evs, _ := x.stream(t, bearer)
		for _, e := range ofKind(evs, event.AutomationRunStarted) {
			out = append(out, e.Automation.Name)
		}
		return out
	}
	if got := starts(token); !slices.Equal(got, []string{"top", "mid", "low"}) {
		t.Fatalf("%v", got)
	}
	// It may read every definition, and the runs of the other two.
	blind := madeWith(t, x, `{"forbid":[{"action":"getRun","on":"Automation::top"}]}`)
	if got := starts(blind); len(got) != 0 {
		t.Errorf("sent the starts of %v, below a run of top", got)
	}
	code, raw := with(t, x.env, blind, "GET", "/api/v0/automations/runs/"+low, "")
	if code != http.StatusOK || strings.Contains(raw, up) || !strings.Contains(raw, `"via"`) || !strings.Contains(raw, `"origin"`) {
		t.Errorf("the lowest run: %d %s", code, raw)
	}
	x.holdsNoOther(t)
}

// facts is the one automation of name as bearer's list has it.
func (x *autoEnv) facts(t *testing.T, bearer, name string) AutomationFacts {
	t.Helper()
	code, raw := with(t, x.env, bearer, "GET", "/api/v0/automations", "")
	var l AutomationList
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &l) != nil {
		t.Fatalf("%d %s", code, raw)
	}
	i := slices.IndexFunc(l.Automations, func(f AutomationFacts) bool { return f.Name == name })
	if i < 0 {
		t.Fatalf("no %s in %s", name, raw)
	}
	return l.Automations[i]
}

// The list holds what a page of automations shows: the last run, the next due time
// and the last skip, each as the caller may read it; and says when it may not read
// the runs, which is not the same as none.
func TestTheListOfAutomationsHoldsAPage(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	file := startedBy(gapScan, hourly+"\n  call: {}")
	x.added(t, token, file, nil)
	noRuns := madeWith(t, x, `{"forbid":[{"action":"getRun","on":"Automation::gap_scan"}]}`)
	noOns := madeWith(t, x, `{"forbid":[{"action":"listOns"}]}`)
	due := x.list(t)[0].Due
	if f := x.facts(t, token, "gap_scan"); f.LastRun != nil || f.RunsHidden || f.Skipped != nil || f.Due == nil || !f.Due.Equal(*due) {
		t.Errorf("before it ran: %+v", f)
	}
	hidden := x.facts(t, noRuns, "gap_scan")
	if hidden.LastRun != nil || !hidden.RunsHidden || hidden.Due == nil {
		t.Errorf("to one that may not read its runs, none there: %+v", hidden)
	}

	x.goes(t, time.Hour)
	first := x.nRuns(t, "gap_scan", 1)[0]
	x.goes(t, time.Hour) // skipped: the first has not ended
	f := x.facts(t, token, "gap_scan")
	if f.LastRun == nil || f.LastRun.ID != first.ID || f.LastRun.State != "working" || f.LastRun.Trigger != "schedule" || f.LastRun.Ended != nil ||
		f.Skipped == nil || f.Skipped.Reason != "overlap" || f.Due == nil || !f.Due.After(*due) {
		t.Errorf("at work: %+v, %+v", f, f.LastRun)
	}
	x.ends(t, first.ID, "scan", "", "the model said no")
	called := x.run(t, token, "gap_scan", `{}`)
	x.ends(t, called, "scan", "", "no again")
	f = x.facts(t, token, "gap_scan")
	if r := f.LastRun; r == nil || r.ID != called || r.State != "failed" || r.FailedStep != "scan" || r.Ended == nil || r.Trigger != "call" || r.Started.IsZero() {
		t.Errorf("ended: %+v", f.LastRun)
	}
	if f := x.facts(t, noRuns, "gap_scan"); f.LastRun != nil || !f.RunsHidden {
		t.Errorf("to one that may not read its runs: %+v", f)
	}
	// The answer for one says the same of what starts it.
	for bearer, hides := range map[string]bool{token: false, noOns: true} {
		_, raw := with(t, x.env, bearer, "GET", "/api/v0/automations/gap_scan", "")
		var one AutomationView
		if f := x.facts(t, bearer, "gap_scan"); json.Unmarshal([]byte(raw), &one) != nil || !reflect.DeepEqual(one.OwnStarts, f.OwnStarts) || (one.Due == nil) != hides || (one.Skipped == nil) != hides || one.Ended != nil {
			t.Errorf("one (hidden %v): %s, the list %+v", hides, raw, f)
		}
	}
	if f := x.facts(t, noOns, "gap_scan"); f.Due != nil || f.Skipped != nil || f.LastRun == nil {
		t.Errorf("to one that may not read its ons: %+v", f)
	}

	runs := func(bearer, query string) RunList {
		code, raw := with(t, x.env, bearer, "GET", "/api/v0/automations/runs"+query, "")
		var l RunList
		if code != http.StatusOK || json.Unmarshal([]byte(raw), &l) != nil {
			t.Fatalf("%d %s", code, raw)
		}
		return l
	}
	if l := runs(token, "?automation=gap_scan"); len(l.Runs) != 2 || l.Runs[0].Trigger != "call" || l.Runs[1].Trigger != "schedule" || l.RunsHidden || l.NextBefore != nil {
		t.Errorf("its runs: %+v", l)
	}
	one := runs(token, "?limit=1")
	if len(one.Runs) != 1 || one.Runs[0].ID != called || one.NextBefore == nil {
		t.Errorf("a page: %+v", one)
	}
	if l := runs(noRuns, "?automation=gap_scan"); len(l.Runs) != 0 || !l.RunsHidden {
		t.Errorf("its runs, to one that may not read them: %+v", l)
	}
	if l := runs(noRuns, ""); len(l.Runs) != 0 || l.RunsHidden {
		t.Errorf("every run, to that one: %+v", l)
	}
	// One that is not there is told alike, and one that may read says there are none.
	if l := runs(token, "?automation=nobody"); len(l.Runs) != 0 || l.RunsHidden {
		t.Errorf("no such automation: %+v", l)
	}
	other := madeWith(t, x, `{"forbid":[{"action":"getRun","on":"Automation::nobody"}]}`)
	if l := runs(other, "?automation=nobody"); !l.RunsHidden {
		t.Errorf("no such automation, to one that may not read its runs: %+v", l)
	}

	// Added again under its name, it has not run.
	if code, raw := with(t, x.env, token, "DELETE", "/api/v0/automations/gap_scan", ""); code != http.StatusNoContent {
		t.Fatal(raw)
	}
	x.added(t, token, file, nil)
	if f := x.facts(t, token, "gap_scan"); f.LastRun != nil || f.RunsHidden {
		t.Errorf("added again: %+v", f)
	}
}

// The last skip of an automation names the turn that started nothing only to who
// may read the ons of its session.
func TestTheLastSkipNamesNoUnreadTurn(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	x.added(t, token, follows("look", "Scout", "{agent: Writer}"), nil)
	one, two := x.session(t, "Writer"), x.session(t, "Writer")
	for _, s := range []Started{one, two} {
		x.finish(t, turnJob(t, x.env, s.Turn), "hi", "")
		x.loop(t)
	}
	skip := x.facts(t, token, "look").Skipped
	if skip == nil || skip.Turn != two.Turn || skip.Reason != "overlap" {
		t.Fatalf("%+v", skip)
	}
	blind := madeWith(t, x, `{"forbid":[{"action":"read","on":"Session::`+two.Session+`"}]}`)
	if got := x.facts(t, blind, "look").Skipped; got == nil || got.Turn != "" || got.Reason != "overlap" {
		t.Errorf("to one that may not read it: %+v", got)
	}
}

// A turn a step asked for says its automation's title, waiting, in the list and
// alone, and so does the turn that hears a run's result; to who may read the
// automation, and of the file its run started with. The record holds none.
func TestATurnsOriginSaysTheTitle(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	w := x.session(t, "Writer")
	x.finish(t, turnJob(t, x.env, w.Turn), "ready", "")
	x.loop(t)
	x.added(t, token, gapScan, nil)
	x.delivers()
	run := x.run(t, "tok_"+w.Turn, "gap_scan", `{}`)
	step := x.theTurn(t, run, "scan")
	x.ends(t, run, "scan", "", "the model said no")
	x.loop(t)
	heard := x.results(t, run)
	if len(heard) != 1 {
		t.Fatalf("%d heard it", len(heard))
	}
	if code, raw := with(t, x.env, token, "DELETE", "/api/v0/automations/gap_scan", ""); code != http.StatusNoContent {
		t.Fatal(raw)
	}
	x.added(t, token, strings.Replace(gapScan, "title: ", "title: Another ", 1), nil)
	blind := madeWith(t, x, `{"forbid":[{"action":"getAutomation","on":"Automation::gap_scan"}]}`)
	var title string
	for _, l := range strings.Split(gapScan, "\n") {
		if s, ok := strings.CutPrefix(l, "title: "); ok {
			title = s
		}
	}
	// The session a step opened has that title too, in the list and alone.
	for bearer, want := range map[string]string{token: title, blind: ""} {
		var alone OneSession
		var all Snapshot
		_, raw := with(t, x.env, bearer, "GET", "/api/v0/sessions/"+step.Session, "")
		_, list := with(t, x.env, bearer, "GET", "/api/v0/sessions", "")
		if json.Unmarshal([]byte(raw), &alone) != nil || json.Unmarshal([]byte(list), &all) != nil {
			t.Fatalf("%s\n%s", raw, list)
		}
		i := slices.IndexFunc(all.Sessions, func(s Session) bool { return s.ID == step.Session })
		if i < 0 {
			t.Fatal("the step's session is not listed")
		}
		for _, o := range []*event.Origin{alone.Session.Origin, all.Sessions[i].Origin} {
			if o == nil || o.Title != want || o.Run != run {
				t.Errorf("the session, want %q: %+v", want, o)
			}
		}
	}
	for _, turn := range []string{step.Turn, heard[0].Turn} {
		for bearer, want := range map[string]string{token: title, blind: ""} {
			var alone OneTurn
			var all TurnList
			_, raw := with(t, x.env, bearer, "GET", "/api/v0/turns/"+turn, "")
			_, list := with(t, x.env, bearer, "GET", "/api/v0/turns", "")
			if json.Unmarshal([]byte(raw), &alone) != nil || json.Unmarshal([]byte(list), &all) != nil {
				t.Fatalf("%s\n%s", raw, list)
			}
			i := slices.IndexFunc(all.Turns, func(v Turn) bool { return v.ID == turn })
			if i < 0 {
				t.Fatalf("%s is not listed", turn)
			}
			for _, o := range []*event.Origin{alone.Turn.Origin, all.Turns[i].Origin} {
				if o == nil || o.Title != want || o.Automation != "gap_scan" || o.Run != run {
					t.Errorf("want %q: %+v", want, o)
				}
			}
		}
	}
	recs, err := x.store.After(0, store.Filter{}, 100000)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		var e event.Event
		if json.Unmarshal(r.Data, &e) == nil && e.Origin != nil && e.Origin.Title != "" {
			t.Errorf("%s holds a title", r.Kind)
		}
	}
}

// errorsOf is why run failed as bearer is told it: in the list of automations, the
// runs, the run, its step and the events of the last two.
func (x *autoEnv) errorsOf(t *testing.T, bearer, name, run string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if last := x.facts(t, bearer, name).LastRun; last != nil && last.ID == run {
		out["the list"] = last.Error
	}
	var l RunList
	var v RunView
	_, runs := with(t, x.env, bearer, "GET", "/api/v0/automations/runs?automation="+name, "")
	_, one := with(t, x.env, bearer, "GET", "/api/v0/automations/runs/"+run, "")
	if json.Unmarshal([]byte(runs), &l) != nil || json.Unmarshal([]byte(one), &v) != nil || len(v.Steps) == 0 {
		t.Fatalf("%s\n%s", runs, one)
	}
	for _, r := range l.Runs {
		if r.ID == run {
			out["the runs"] = r.Error
		}
	}
	out["the run"], out["the step"] = v.Error, v.Steps[0].Error
	evs, _ := x.stream(t, bearer)
	for _, e := range evs {
		if e.Automation != nil && e.Automation.Run == run && (e.Kind == event.AutomationStepEnded || e.Kind == event.AutomationRunEnded) {
			out[string(e.Kind)] = e.Error
		}
	}
	if len(out) != 6 {
		t.Fatalf("told in %d places: %v", len(out), out)
	}
	return out
}

// An automation's name may look like an id, another's even: it is a name, and is
// asked as that, in a turn's title, the ons, the list and the stream.
func TestAnAutomationNamedLikeAnID(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	other := x.added(t, token, strings.Replace(gapScan, "gap_scan", "other", 1), nil).ID
	named := func(name string) string {
		return strings.NewReplacer("gap_scan", name, "title: ", "title: Private ").Replace(startedBy(gapScan, hourly+"\n  call: {}"))
	}
	for _, name := range []string{other, "am_scan"} {
		x.added(t, token, named(name), nil)
		turn := x.theTurn(t, x.run(t, token, name, `{}`), "scan").Turn
		// Who may not read it reads the other, and who may not read the other reads it.
		for lines, sees := range map[string]bool{
			`{"forbid":[{"action":"getAutomation","on":"Automation::` + name + `"}]}`: false,
			`{"forbid":[{"action":"getAutomation","on":"Automation::other"}]}`:        true,
		} {
			bearer := madeWith(t, x, lines)
			_, one := with(t, x.env, bearer, "GET", "/api/v0/turns/"+turn, "")
			_, ons := with(t, x.env, bearer, "GET", "/api/v0/ons", "")
			_, list := with(t, x.env, bearer, "GET", "/api/v0/automations", "")
			evs, _ := x.stream(t, bearer)
			on := slices.ContainsFunc(ofKind(evs, event.OnRegistered), func(e event.Event) bool { return e.On.Automation == name })
			if !strings.Contains(one, turn) || strings.Contains(one, `"title":"Private`) != sees || strings.Contains(ons, `"automation":"`+name+`"`) != sees ||
				strings.Contains(list, `"name":"`+name+`"`) != sees || on != sees {
				t.Errorf("%s with %s (sees %v): on sent %v\n%s\n%s\n%s", name, lines, sees, on, one, ons, list)
			}
			if f := sees && x.facts(t, bearer, name).Due == nil; f {
				t.Errorf("%s with %s is not due", name, lines)
			}
		}
	}
}

// A reason of AgentBus's own names what the caller asked for in words, such as an
// agent that is gone: whole to who may read the automation and the run's key, and
// not a word of it to any other.
func TestAReasonThatNamesAnAgentIsWholeOrNot(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	own := makeKeyAs(t, x.env, token, "my own laptop")
	x.add(t, strings.ReplaceAll(gapScan, "Scout", "PrivateScout"))
	run := x.run(t, own.Key, "gap_scan", `{}`)
	const agent = `{"action":"getAgent","on":"Agent::PrivateScout"}`
	for lines, sees := range map[string]bool{
		`{"forbid":[{"action":"removeOn"}]}`:                                       true,
		`{"forbid":[{"action":"getKey","on":"Key::my own laptop"},` + agent + `]}`: false,
	} {
		for at, text := range x.errorsOf(t, madeWith(t, x, lines), "gap_scan", run) {
			if strings.Contains(text, `agent "PrivateScout" is not a saved agent`) != sees || !sees && text != "it was refused; your key may not read the details" {
				t.Errorf("%s, sees %v: %q", at, sees, text)
			}
		}
	}
	// Who may not read the automation is told none of it, by either.
	blind := madeWith(t, x, `{"forbid":[{"action":"getAutomation","on":"Automation::gap_scan"}]}`)
	code, raw := with(t, x.env, blind, "GET", "/api/v0/automations/runs/"+run, "")
	_, runs := with(t, x.env, blind, "GET", "/api/v0/automations/runs", "")
	if code != http.StatusOK || strings.Contains(raw+runs, "PrivateScout") || strings.Count(raw+runs, "it was refused; ") != 3 {
		t.Errorf("without the automation: %s\n%s", raw, runs)
	}
	evs, _ := x.stream(t, blind)
	for _, e := range append(ofKind(evs, event.AutomationStepEnded), ofKind(evs, event.AutomationRunEnded)...) {
		if !strings.HasPrefix(e.Error, "it was refused; ") {
			t.Errorf("without the automation: %s %q", e.Kind, e.Error)
		}
	}
}

// What a turn's agent or a service said is content: told to the letter to whoever
// reads the run, though it looks like an id. An error with no author, as from an older
// runner, is AgentBus's, though the turn's agent failed.
func TestContentOfAnErrorIsUnchanged(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	x.add(t, gapScan)
	const said = "Error: request t_0123456789abcdef was rejected by key_0123456789abcdef"
	readers := []string{token, madeWith(t, x, `{"forbid":[{"action":"removeOn"}]}`), madeWith(t, x, `{"forbid":[{"action":"getKey"},{"action":"getTurn"}]}`)}
	run := x.run(t, token, "gap_scan", `{}`)
	x.ends(t, run, "scan", "", said)
	for _, bearer := range readers {
		for at, text := range x.errorsOf(t, bearer, "gap_scan", run) {
			if text != said && text != "step scan failed: "+said {
				t.Errorf("%s: %q", at, text)
			}
		}
	}
	x.unsigned = true
	run = x.run(t, token, "gap_scan", `{}`)
	x.ends(t, run, "scan", "", said)
	for i, bearer := range readers {
		for at, text := range x.errorsOf(t, bearer, "gap_scan", run) {
			if strings.Contains(text, said) != (i < 2) {
				t.Errorf("of no author, %s: %q", at, text)
			}
		}
	}
}

// Why a run of a key failed is told to that key and to the turn whose agent acts
// with it, though they may read no key; and so to who may read it. To another it is
// one sentence, in the ons and their events as well; the event stays, and its seq.
func TestAReasonIsForItsStarterAndTheKeysReaders(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	to := x.session(t, "Writer")
	w := turnJob(t, x.env, to.Turn)
	own := keyWith(t, x.env, token, "own", `"policy":{"forbid":[{"action":"getKey"}]}`)
	blind, reader := madeWith(t, x, `{"forbid":[{"action":"getKey"}]}`), madeWith(t, x, `{"forbid":[{"action":"removeOn"}]}`)
	const scout = `{"action":"startTurn","on":"Agent::Scout"}`
	narrow := func(id, version, lines string) {
		if code, raw := with(t, x.env, token, "PATCH", "/api/v0/keys/"+id, `{"version":`+version+`,"policy":{"forbid":[`+lines+`]}}`); code != http.StatusOK {
			t.Fatalf("narrow: %d %s", code, raw)
		}
	}
	const words = "a call was not allowed; your key may not read the details"
	x.add(t, gapScan)
	narrow(own.ID, "1", `{"action":"getKey"},`+scout)
	narrow(w.Spec.AgentKey, "1", `{"action":"getKey"},`+scout)
	for starter, key := range map[string]string{own.Key: own.ID, "tok_" + to.Turn: w.Spec.AgentKey} {
		run := x.run(t, starter, "gap_scan", `{}`)
		for bearer, sees := range map[string]bool{starter: true, token: true, reader: true, blind: false} {
			for at, text := range x.errorsOf(t, bearer, "gap_scan", run) {
				if strings.Contains(text, "This caller may not startTurn: a key it acts with does not allow it") != sees || strings.Contains(text, key) || !sees && text != words {
					t.Errorf("%s, sees %v: %q", at, sees, text)
				}
			}
		}
	}

	// A timer's start that was skipped.
	parent := makeKeyAs(t, x.env, token, "parent")
	timer := x.made(t, parent.Key, `{"every":"1h","key":"parent","turn":{"agent":"Writer","prompt":"hi"}}`).ID
	narrow(parent.ID, "1", `{"action":"startTurn","on":"Agent::Writer"}`)
	x.goes(t, time.Hour)
	const refused = "it was refused; your key may not read the details"
	for bearer, sees := range map[string]bool{token: true, reader: true, blind: false} {
		_, raw := with(t, x.env, bearer, "GET", "/api/v0/ons", "")
		var ons OnList
		if json.Unmarshal([]byte(raw), &ons) != nil {
			t.Fatal(raw)
		}
		texts := map[string]string{}
		for _, on := range ons.Ons {
			if on.Skipped != nil {
				texts["on "+on.ID] = on.Skipped.Error
			}
		}
		evs, _ := x.stream(t, bearer)
		for _, e := range ofKind(evs, event.OnSkipped) {
			texts["event of "+e.On.ID] = e.Error
		}
		if len(texts) != 2 || texts["on "+timer] == "" {
			t.Errorf("told in %v", texts)
		}
		for at, text := range texts {
			if strings.Contains(text, "a key it acts with does not allow it") != sees || strings.Contains(text, parent.ID) || !sees && text != refused {
				t.Errorf("%s, sees %v: %q", at, sees, text)
			}
		}
	}

	// Nothing else of the events changes; and one kept before, with no author, is
	// AgentBus's own.
	old := event.Event{ID: stepEndedID(x.runsOf(t, "gap_scan")[0].ID, "file"), Kind: event.AutomationStepEnded, Time: x.at, State: "failed", Error: "of " + own.ID,
		Automation: &event.Automation{Name: "gap_scan", Run: x.runsOf(t, "gap_scan")[0].ID, Step: "file"}}
	if _, err := x.store.AppendOnce(old); err != nil {
		t.Fatal(err)
	}
	whole, seqs := x.stream(t, token)
	told, toldSeqs := x.stream(t, blind)
	same, _ := x.stream(t, reader)
	n := 0
	for i, e := range whole {
		if e.Error == "" || e.On == nil && e.Automation == nil {
			continue
		}
		n++
		j := slices.IndexFunc(told, func(o event.Event) bool { return o.ID == e.ID })
		k := slices.IndexFunc(same, func(o event.Event) bool { return o.ID == e.ID })
		if j < 0 || k < 0 || same[k].Error != e.Error || told[j].Error == e.Error || toldSeqs[j] != seqs[i] {
			t.Fatalf("%s %q is sent at %d and %d", e.Kind, e.Error, j, k)
		}
		if e.ID == old.ID && told[j].Error != "it could not go on; your key may not read the details" {
			t.Errorf("of before: %q", told[j].Error)
		}
		want := e
		want.Error, want.By = told[j].Error, told[j].By
		if !reflect.DeepEqual(told[j], want) {
			t.Errorf("sent as\n%+v, want\n%+v", told[j], want)
		}
	}
	if n != 6 {
		t.Errorf("%d events have an error, want 6", n)
	}
}

// Each kind has its sentence, and each status its kind.
func TestEachKindOfReasonHasASentence(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for code, why := range map[int]string{401: event.WhyNotAllowed, 403: event.WhyNotAllowed, 404: event.WhyNotFound, 410: event.WhyNotFound, 429: event.WhyFull,
		400: event.WhyRefused, 409: event.WhyRefused, 500: event.WhyFailed, 503: event.WhyFailed, 0: event.WhyFailed} {
		if got := whyOf(code); got != why {
			t.Errorf("%d is %s, want %s", code, got, why)
		}
		seen[why] = true
	}
	seen[event.WhyStopped] = true
	for why := range seen {
		if told[why] == "" {
			t.Errorf("%s has no sentence", why)
		}
	}
	if len(told) != len(seen) {
		t.Errorf("%d sentences for %d kinds", len(told), len(seen))
	}
	// One of no author, of none known or of no kind known is AgentBus's own.
	blind := &caller{limits: noLimits{}}
	all, none := policy.Root(), policy.Spec{Forbid: []policy.Rule{{Action: "read"}}}
	blind.Chain = []policy.Link{{Key: "root", Spec: &all}, {Key: "k", Spec: &none}}
	see := newAutoEnv(t).api.seenBy(blind)
	for _, of := range []*event.ErrorOf{nil, {}, {Kind: event.WhyFull}, {Author: "harness", Kind: event.WhyFull}, {Author: event.ErrorAgentBus}, {Author: event.ErrorAgentBus, Kind: "new"}} {
		if got := see.reason("of somebody", kept{of: of, key: "key_0"}); got != "it could not go on; your key may not read the details" {
			t.Errorf("%+v: %q", of, got)
		}
	}
	for _, by := range []string{event.ErrorTurn, event.ErrorService} {
		if got := see.reason("of somebody", kept{of: &event.ErrorOf{Author: by}, key: "key_0"}); got != "of somebody" {
			t.Errorf("%s: %q", by, got)
		}
	}
	// One whose key is not known is told to nobody but who holds everything, a caller
	// with no key of its own neither.
	root, spec := policy.Root(), policy.Spec{Forbid: []policy.Rule{{Action: "removeOn"}}}
	c := &caller{limits: noLimits{}}
	c.Chain = []policy.Link{{Key: "root", Spec: &root}, {Key: "k", Spec: &spec}}
	if got := newAutoEnv(t).api.seenBy(c).reason("of somebody", kept{}); strings.Contains(got, "somebody") {
		t.Errorf("with no key known: %q", got)
	}
}

// viewTypes are the views of ons, automations and runs, whose reader is asked.
var viewTypes = []reflect.Type{reflect.TypeFor[OnView](), reflect.TypeFor[RunFacts](), reflect.TypeFor[AutomationFacts](), reflect.TypeFor[AutomationView]()}

// viewIn is the first of viewTypes in the value v, in an any too, "" for none.
func viewIn(v reflect.Value) string {
	if !v.IsValid() {
		return ""
	}
	if slices.Contains(viewTypes, v.Type()) {
		return v.Type().Name()
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		return viewIn(v.Elem())
	case reflect.Slice, reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return ""
		}
		for i := range v.Len() {
			if name := viewIn(v.Index(i)); name != "" {
				return name
			}
		}
	case reflect.Map:
		for it := v.MapRange(); it.Next(); {
			if name := viewIn(it.Value()); name != "" {
				return name
			}
		}
	case reflect.Struct:
		for i := range v.NumField() {
			if name := viewIn(v.Field(i)); name != "" {
				return name
			}
		}
	}
	return ""
}

// unasked are the views any test of this package was answered with whose reader was
// not asked, by the line that wrote them. One fails the package.
var unasked sync.Map

func TestMain(m *testing.M) {
	answers = func(v any, asked bool) {
		if name := viewIn(reflect.ValueOf(v)); name != "" && !asked {
			_, file, line, _ := runtime.Caller(3)
			unasked.Store(fmt.Sprintf("%s:%d answers with a %s, and did not ask for its reader (writeShown)", filepath.Base(file), line, name), true)
		}
	}
	code := m.Run()
	unasked.Range(func(at, _ any) bool {
		fmt.Println("--- FAIL:", at)
		code = 1
		return true
	})
	os.Exit(code)
}

// Every route that answers with a view of an on, an automation or a run is driven
// here, so TestMain sees its real answer; a new one fails until it is.
func TestEveryViewIsAskedOfItsReader(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	to := x.session(t, "Writer")
	x.added(t, token, startedBy(gapScan, hourly+"\n  call: {}"), nil)
	run := x.run(t, token, "gap_scan", `{}`)
	file, _ := json.Marshal(NewAutomation{File: strings.Replace(gapScan, "gap_scan", "another", 1)})
	calls := map[string][][3]string{
		"addAutomation":   {{"POST", "/api/v0/automations", string(file)}},
		"listAutomations": {{"GET", "/api/v0/automations", ""}},
		"getAutomation":   {{"GET", "/api/v0/automations/gap_scan", ""}},
		"listRuns":        {{"GET", "/api/v0/automations/runs", ""}},
		"getRun":          {{"GET", "/api/v0/automations/runs/" + run, ""}},
		"listOns":         {{"GET", "/api/v0/ons", ""}},
		"getKeyMade":      {{"GET", "/api/v0/keys/" + x.keyID(t) + "/made", ""}},
		"registerOn": {{"POST", "/api/v0/ons", `{"event":"turn.completed","filter":{"session":"` + to.Session + `"},"session":"` + x.session(t, "Writer").Session + `"}`},
			{"POST", "/api/v0/ons", `{"every":"1h","key":"test","turn":{"agent":"Scout","prompt":"hi"}}`}},
	}
	var holds func(ty reflect.Type, seen map[reflect.Type]bool) bool
	holds = func(ty reflect.Type, seen map[reflect.Type]bool) bool {
		if slices.Contains(viewTypes, ty) {
			return true
		}
		if seen[ty] {
			return false
		}
		seen[ty] = true
		switch ty.Kind() {
		case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
			return holds(ty.Elem(), seen)
		case reflect.Struct:
			for i := range ty.NumField() {
				if holds(ty.Field(i).Type, seen) {
					return true
				}
			}
		}
		return false
	}
	for _, rt := range routes {
		for _, re := range rt.replies {
			if re.body == nil || !holds(reflect.TypeOf(re.body), map[reflect.Type]bool{}) {
				continue
			}
			if len(calls[rt.op]) == 0 {
				t.Errorf("%s %s (%s) answers with a view, and is not driven here", rt.method, rt.path, rt.op)
			}
			for _, c := range calls[rt.op] {
				if code, raw := with(t, x.env, token, c[0], c[1], c[2]); code != re.status {
					t.Errorf("%s: %d %s", rt.op, code, raw)
				}
			}
			delete(calls, rt.op)
		}
	}
	if len(calls) != 0 {
		t.Errorf("no route answers with a view: %v", calls)
	}
	for _, v := range []any{map[string]any{"automation": AutomationView{}}, []any{&RunView{}}, &struct{ X any }{OnList{Ons: []OnView{{}}}}} {
		if viewIn(reflect.ValueOf(v)) == "" {
			t.Errorf("no view is seen in %T", v)
		}
	}

	// Such an answer with one more field, tagged: gone for who may not read what it
	// names, that of an embedded struct too.
	root, spec := policy.Root(), policy.Spec{Forbid: []policy.Rule{{Action: "read", On: "Session::" + to.Session}}}
	private := &caller{limits: noLimits{}}
	private.Chain = []policy.Link{{Key: "root", Spec: &root}, {Key: "k", Spec: &spec}}
	all := &caller{limits: noLimits{}}
	all.Chain = private.Chain[:1]
	type more struct {
		Related string `json:"related,omitempty" names:"session,leave"`
	}
	for c, sees := range map[*caller]bool{private: false, all: true} {
		w := httptest.NewRecorder()
		x.api.writeShown(w, c, http.StatusOK, &struct {
			AutomationView
			more
		}{more: more{to.Session}}, "getTurn")
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), to.Session) != sees {
			t.Errorf("sees %v: %d %s", sees, w.Code, w.Body)
		}
	}
}

// A dry run answers with the checked file as one automation's answer has it, valid
// or not, when it can be read as one; a package named by from only to who may read
// packages.
func TestAPlanHoldsItsFile(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	plan := func(bearer, body string) (AutomationPlan, string) {
		t.Helper()
		code, raw := with(t, x.env, bearer, "POST", "/api/v0/automations", body)
		var p struct {
			AutomationPlan
			File json.RawMessage `json:"package"`
		}
		if code != http.StatusOK || json.Unmarshal([]byte(raw), &p) != nil {
			t.Fatalf("%d %s", code, raw)
		}
		return p.AutomationPlan, string(p.File)
	}
	sent := func(file string) string {
		b, _ := json.Marshal(NewAutomation{File: file, DryRun: true})
		return string(b)
	}
	valid, got := plan(token, sent(gapScan))
	x.add(t, gapScan)
	var one struct {
		File json.RawMessage `json:"package"`
	}
	if _, raw := with(t, x.env, token, "GET", "/api/v0/automations/gap_scan", ""); json.Unmarshal([]byte(raw), &one) != nil || !valid.Valid || got != string(one.File) || got == "" {
		t.Errorf("valid: %s\nwant %s", got, one.File)
	}
	if bad, got := plan(token, sent(strings.Replace(gapScan, "uses: ask_agent", "uses: no_such_tool", 1))); bad.Valid || bad.Error == "" || !strings.Contains(got, `"no_such_tool"`) {
		t.Errorf("not valid: %+v %s", bad, got)
	}
	if bad, got := plan(token, sent("package: [")); bad.Valid || got != "" {
		t.Errorf("no package: %+v %s", bad, got)
	}
	if bad, got := plan(token, sent("package: x\nkind: tool\nversion: 1\ntitle: X\ndescription: X.\n")); bad.Valid || got != "" {
		t.Errorf("another kind: %+v %s", bad, got)
	}
	// By a package's name.
	set, err := packages.Load(fstest.MapFS{"automations/gap_scan.yaml": &fstest.MapFile{Data: []byte(gapScan)}}, "builtin")
	if err != nil {
		t.Fatal(err)
	}
	x.api.cfg.Packages = set
	const from = `{"from":{"package":"gap_scan"},"dry_run":true}`
	for lines, sees := range map[string]bool{`{"forbid":[{"action":"removeOn"}]}`: true, `{"forbid":[{"action":"getPackage"}]}`: false} {
		if p, got := plan(madeWith(t, x, lines), from); !p.Valid || strings.Contains(got, `"gap_scan"`) != sees || sees != (got != "") {
			t.Errorf("from, sees %v: %+v %s", sees, p, got)
		}
	}
}

// What starts an automation by itself and has ended says so, and why, in the list
// and in the answer for one, to whoever may read it, its ons or not; what lives, and
// an automation that only a call starts, say nothing.
func TestAnEndedStartSaysSo(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	noOns := madeWith(t, x, `{"forbid":[{"action":"listOns"}]}`)
	named := func(name, when string) string { return strings.Replace(startedBy(gapScan, when), "gap_scan", name, 1) }
	const both = hourly + "\n  event: {event: turn.completed, filter: {agent: Writer}}"
	want := func(name string, ends ...string) {
		t.Helper()
		for _, bearer := range []string{token, noOns} {
			var one AutomationView
			_, raw := with(t, x.env, bearer, "GET", "/api/v0/automations/"+name, "")
			if json.Unmarshal([]byte(raw), &one) != nil {
				t.Fatal(raw)
			}
			for _, of := range []OwnStarts{one.OwnStarts, x.facts(t, bearer, name).OwnStarts} {
				var got []string
				for _, e := range of.Ended {
					if e.Ended == nil || e.Ended.IsZero() {
						t.Errorf("%s: %+v says no time", name, e)
					}
					got = append(got, e.Start+" "+e.Reason)
				}
				if !slices.Equal(got, ends) {
					t.Errorf("%s: %v, want %v", name, got, ends)
				}
				if of.Due != nil && slices.ContainsFunc(ends, func(e string) bool { return strings.HasPrefix(e, "schedule") }) {
					t.Errorf("%s is due and ended", name)
				}
			}
		}
	}
	maker := makeKeyAs(t, x.env, token, "maker")
	x.add(t, gapScan)
	x.added(t, token, named("lives", both), nil)
	x.added(t, maker.Key, named("keyless", both), nil)
	x.added(t, token, named("withdrawn", both), nil)
	want("gap_scan")
	want("lives")
	want("keyless")
	for _, on := range x.list(t) {
		if on.Automation == "withdrawn" && on.Every == "" {
			if code, raw := with(t, x.env, token, "DELETE", "/api/v0/ons/"+on.ID, ""); code >= 300 {
				t.Fatalf("%d %s", code, raw)
			}
		}
	}
	if code, raw := with(t, x.env, token, "DELETE", "/api/v0/keys/"+maker.ID, ""); code != http.StatusNoContent {
		t.Fatalf("%d %s", code, raw)
	}
	want("keyless", "schedule key_ended", "event key_ended")
	want("withdrawn", "event withdrawn")
	want("lives")
	x.loop(t)
	x.restart(t, nil)
	want("keyless", "schedule key_ended", "event key_ended")

	// One a step's turn added goes with a stop of that run.
	saveAgent(t, x.env, "POST", "/api/v0/agents", `{"name":"Adder","harness":"claude","access":"subscription","mode":"direct"}`)
	x.add(t, strings.NewReplacer("gap_scan", "above", "Scout", "Adder").Replace(gapScan))
	run := x.run(t, token, "above", `{}`)
	x.added(t, "tok_"+x.theTurn(t, run, "scan").Turn, named("below", hourly), nil)
	want("below")
	x.stopRun(t, run)
	x.loop(t)
	want("below", "schedule run_stopped")
}
