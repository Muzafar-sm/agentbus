package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/store"
)

// The three files of the design's section 6, whole, but that ask_agent takes no
// folder, and that gh stands for github.
const (
	gapScanWhole = `package: gap_scan
kind: automation
version: 1
title: Daily gap scan
description: |
  The Scout reads the day's record for workarounds and costly blocks.
  The Steward files issues for missing features. Blocks go to you.
inputs:
  type: object
  properties:
    session:  {type: string, description: "The session the list goes to."}
    scout:    {type: string, description: "The Scout's session, which every run goes on in."}
    repo:     {type: string, default: "StaysUp/agentbus"}
  required: [session, scout]
needs:
  agents: [Scout, Steward]
  integrations: [gh]
on:
  schedule: {cron: "0 6 * * *", timezone: Europe/Belgrade}
  call: {}
steps:
  - id: scan
    uses: ask_agent
    with:
      agent: Scout
      session: "{inputs.scout}"
      prompt: |
        Scan the record since the cursor in this session's last reply.
  - id: file
    uses: ask_agent
    with:
      agent: Steward
      prompt: |
        Issue drafts for {inputs.repo}, from the Scout:

        {steps.scan.result}
`
	redditWatch = `package: reddit_hn_watch
kind: automation
version: 1
title: Daily Reddit and Hacker News watch
description: |
  The Writer finds posts about running or reviewing coding agents and
  drafts replies in your voice. The Reviewer checks them. The drafts
  come to you. Nothing is posted.
inputs:
  type: object
  properties:
    session: {type: string, description: "The session the drafts go to."}
    writer:  {type: string, description: "The Writer's session, which every run goes on in."}
    voice:   {type: string, description: "The voice kit's folder."}
  required: [session, writer, voice]
needs:
  agents: [Writer, Reviewer]
  integrations: [hn, reddit]
on:
  schedule: {cron: "0 7 * * *", timezone: Europe/Belgrade}
  call: {}
steps:
  - id: draft
    uses: ask_agent
    with:
      agent: Writer
      session: "{inputs.writer}"
      prompt: |
        Find posts of the last day, as {inputs.voice}/writer.md says.
        If there is nothing to answer, stop this run.
  - id: review
    uses: ask_agent
    with:
      agent: Reviewer
      prompt: |
        Reply drafts to check, text and not code:

        {steps.draft.result}
outputs:
  result: |
    Reddit drafts ready. Review turn: {steps.review.turn}

    {steps.review.result}
`
	dailyWhole = `package: daily_prs_mail
kind: automation
version: 1
title: Daily PRs, issues and mail
description: |
  The Steward goes over open PRs and issues while the Writer drafts
  replies to new mail. Nothing is merged, closed or sent. One report.
inputs:
  type: object
  properties:
    session: {type: string, description: "The session the report goes to."}
    steward: {type: string, description: "The Steward's session, which every run goes on in."}
    writer:  {type: string, description: "The Writer's, the same."}
    voice:   {type: string, description: "The voice kit's folder."}
    repo:    {type: string, default: "StaysUp/agentbus"}
  required: [session, steward, writer, voice]
needs:
  agents: [Steward, Writer]
  integrations: [gh, mail]
on:
  schedule: {cron: "30 7 * * *", timezone: Europe/Belgrade}
  call: {}
steps:
  - id: open
    uses: gh/list_pull_requests
    with: {repo: "{inputs.repo}", state: open}
  - id: prs
    uses: ask_agent
    with:
      agent: Steward
      session: "{inputs.steward}"
      prompt: |
        The open PRs of {inputs.repo}:

        {steps.open.result}
  - id: mail
    needs: []
    uses: ask_agent
    with:
      agent: Writer
      session: "{inputs.writer}"
      prompt: |
        Read mail that came since this session's last turn. Send nothing.
outputs:
  result: |
    PRs and issues:
    {steps.prs.result}

    Mail:
    {steps.mail.result}
`
)

// addWith adds file with inputs, as bearer.
func (x *autoEnv) addWith(t *testing.T, bearer, file string, inputs map[string]any, dry bool) (int, string) {
	t.Helper()
	b, _ := json.Marshal(NewAutomation{File: file, With: inputs, DryRun: dry})
	return with(t, x.env, bearer, "POST", "/api/v0/automations", string(b))
}

func (x *autoEnv) added(t *testing.T, bearer, file string, inputs map[string]any) AutomationView {
	t.Helper()
	code, raw := x.addWith(t, bearer, file, inputs, false)
	var v AutomationView
	if code != http.StatusCreated || json.Unmarshal([]byte(raw), &v) != nil {
		t.Fatalf("add: %d %s", code, raw)
	}
	return v
}

// loop runs control's loop, its ons over the record too, until nothing happens.
func (x *autoEnv) loop(t *testing.T) {
	t.Helper()
	for last := int64(-1); last != x.store.Last(); {
		last = x.store.Last()
		x.settle(t)
		if _, err := x.q.FireWatchOns(queue.DefaultTeam, x.reads, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := jobs.RecordDue(x.q, x.store, nil); err != nil {
			t.Fatal(err)
		}
		x.settle(t)
	}
}

func (x *autoEnv) reads(kind string, after int64, limit int) (out []queue.RecordEvent, err error) {
	evs, err := x.store.EventsOfKind(kind, after, limit)
	for _, e := range evs {
		out = append(out, queue.RecordEvent{ID: e.ID, Seq: e.Seq, Time: e.Time, Turn: e.Turn, Session: e.Session})
	}
	return out, err
}

// goes moves the clock on by d, and runs the loop.
func (x *autoEnv) goes(t *testing.T, d time.Duration) {
	t.Helper()
	x.after(t, d)
	x.loop(t)
}

// ends ends the one turn of step of run with reply, or failed with why.
func (x *autoEnv) ends(t *testing.T, run, step, reply, why string) queue.Job {
	t.Helper()
	j := x.theTurn(t, run, step)
	x.finish(t, j, reply, why)
	x.loop(t)
	return j
}

// runsOf are the runs of the automation name, oldest first.
func (x *autoEnv) runsOf(t *testing.T, name string) (out []RunView) {
	t.Helper()
	for _, e := range kindEvents(t, x.env, event.AutomationRunStarted) {
		if e.Automation.Name == name {
			out = append(out, x.view(t, e.Automation.Run))
		}
	}
	return out
}

func (x *autoEnv) nRuns(t *testing.T, name string, n int) []RunView {
	t.Helper()
	rs := x.runsOf(t, name)
	if len(rs) != n {
		t.Fatalf("%s ran %d times, want %d; skips %+v", name, len(rs), n, x.reasons(t))
	}
	return rs
}

func (x *autoEnv) reasons(t *testing.T) (out []string) {
	for _, e := range x.skips(t) {
		out = append(out, e.On.Reason+" "+e.On.Automation+" "+e.Error)
	}
	return out
}

// startedBy is file started by when, in place of a call.
func startedBy(file, when string) string {
	return strings.Replace(file, "on:\n  call: {}", "on:\n"+when, 1)
}

// The three files whole, on their schedules, two days: each due time starts one
// run, in the zone's time, with the inputs given as it was added and the key of the
// agent whose turn added it; its steps ask in the sessions the inputs name; and the
// result goes to the session it was added from.
func TestTheThreeAutomationsRunOnASchedule(t *testing.T) {
	t.Parallel()
	x, _ := newSideEnv(t)
	saveWorker(t, x.env, `{"name":"Reviewer","harness":"claude","access":"subscription","mode":"direct"}`)
	to := x.adder(t)
	bearer := "tok_" + to.Turn
	scout, writer, steward := x.opened(t, bearer, "Scout"), x.opened(t, bearer, "Writer"), x.opened(t, bearer, "Steward")
	keys := map[string]string{
		"gap_scan":        x.added(t, bearer, gapScanWhole, map[string]any{"session": to.Session, "scout": scout}).Key,
		"reddit_hn_watch": x.added(t, bearer, redditWatch, map[string]any{"session": to.Session, "writer": writer, "voice": "voice"}).Key,
		"daily_prs_mail":  x.added(t, bearer, dailyWhole, map[string]any{"session": to.Session, "steward": steward, "writer": writer, "voice": "voice"}).Key,
	}
	for day := range 2 {
		for _, c := range []struct {
			name  string
			after time.Duration // since the one before; the clock starts at 10:00 UTC
			steps []string
			in    map[string]string // the session of each that names one
		}{
			{"gap_scan", []time.Duration{19 * time.Hour, 22*time.Hour + 30*time.Minute}[day], []string{"scan", "file"}, map[string]string{"scan": scout}},
			{"reddit_hn_watch", time.Hour, []string{"draft", "review"}, map[string]string{"draft": writer}},
			{"daily_prs_mail", 30 * time.Minute, []string{"mail", "prs"}, map[string]string{"mail": writer, "prs": steward}},
		} {
			x.goes(t, c.after)
			r := x.nRuns(t, c.name, day+1)[day]
			if r.Trigger != "schedule" || r.Key != keys[c.name] || r.Key != agentKeyID(t, x.env, agentIDOf(t, x.env, "Adder")) || r.Turn != to.Turn || r.Due == nil || !r.Due.Equal(x.at) {
				t.Fatalf("%s: %+v", c.name, r)
			}
			for _, s := range c.steps {
				j := x.ends(t, r.ID, s, "from "+s, "")
				if in := c.in[s]; in != "" && j.Session != in {
					t.Errorf("%s: step %s ran in %s, want %s", c.name, s, j.Session, in)
				}
				if c.name == "gap_scan" && !strings.Contains(x.theTurn(t, r.ID, "file").Spec.Prompt, "StaysUp/agentbus") {
					t.Error("a default is not filled")
				}
			}
			if v := x.view(t, r.ID); v.State != "completed" {
				t.Fatalf("%s: %+v", c.name, v)
			}
			if got := x.results(t, r.ID); len(got) != 1 || got[0].Session != to.Session {
				t.Errorf("%s: reported %d times", c.name, len(got))
			}
		}
	}
}

const hourly = "  schedule: {every: 1h}"

// A due time control was away for is skipped. One whose run before has not ended
// is too; and a stop of that run takes the schedule off nowhere.
func TestADueTimeMissedOrOverlappedStartsNoRun(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	x.added(t, token, startedBy(gapScan, hourly), nil)
	x.goes(t, time.Hour+2*time.Minute)
	x.nRuns(t, "gap_scan", 0)
	x.goes(t, 58*time.Minute)
	first := x.nRuns(t, "gap_scan", 1)[0]
	x.goes(t, time.Hour)
	x.goes(t, time.Hour)
	x.nRuns(t, "gap_scan", 1)
	if got := x.reasons(t); !slices.Equal(got, []string{"missed gap_scan ", "overlap gap_scan "}) {
		t.Errorf("%q", got)
	}
	x.stopRun(t, first.ID)
	x.loop(t)
	x.goes(t, time.Hour)
	x.nRuns(t, "gap_scan", 2)
	if ons := x.list(t); len(ons) != 1 || ons[0].Automation != "gap_scan" || ons[0].Every != "1h" || ons[0].Skipped != nil || ons[0].Starts != nil {
		t.Errorf("%+v", ons)
	}
}

// Control stopped after the record took a run's start and before the queue kept
// the firing: the due time is found done, however late, and starts no other run.
func TestAStopBetweenADueTimeAndItsRun(t *testing.T) {
	t.Parallel()
	for _, late := range []time.Duration{0, 10 * time.Minute} {
		x := newAutoEnv(t)
		x.added(t, token, startedBy(gapScan, hourly), nil)
		cut := errTimerFault
		x.q.StartRunsWith(queue.RunHooks{Fired: x.api.firedRun, Watches: x.api.watches, Start: func(on queue.On, f queue.Firing) (string, string, error) {
			// What FireRun's record writes, and no commit.
			if err := x.q.FireRun(f, "ar_cut", func() error {
				m, _, err := x.api.liveAutomation("gap_scan")
				if err != nil {
					return err
				}
				of := event.Automation{ID: m.ID, Name: m.Name, Run: "ar_cut", Trigger: bySchedule, KeyID: on.Action.Key, On: on.ID, Inputs: json.RawMessage(`{"repo":"a/b"}`)}
				e, err := x.api.startsRun(timerCause(f), event.Event{ID: runStartedID(of.Run), Time: x.at, IdempotencyKey: f.Key()}, of)
				if err != nil {
					return err
				}
				if _, _, _, err := x.store.AppendForKey(e, "$.automation.run"); err != nil {
					return err
				}
				return cut
			}); err != cut {
				t.Fatal(err)
			}
			return "", "", cut
		}})
		x.at = x.at.Add(time.Hour)
		if _, err := x.q.FireTimers(queue.DefaultTeam, x.api.StartTimer); err != cut {
			t.Fatalf("the cut: %v", err)
		}
		x.q.StartRunsWith(x.api.runHooks())
		x.goes(t, late)
		x.goes(t, 0)
		if r := x.nRuns(t, "gap_scan", 1)[0]; r.ID != "ar_cut" || len(x.reasons(t)) != 0 {
			t.Errorf("late %v: %+v, skips %q", late, r, x.reasons(t))
		}
		x.goes(t, time.Hour-late) // and it is the run the next one waits for
		x.nRuns(t, "gap_scan", 1)
		if got := x.reasons(t); !slices.Equal(got, []string{"overlap gap_scan "}) {
			t.Errorf("%q", got)
		}
	}
}

// follows is an automation of one ask, started by the turns filter names.
func follows(name, agent, filter string) string {
	return `package: ` + name + `
kind: automation
version: 1
title: Follows
description: Follows.
needs: {agents: [` + agent + `]}
on:
  event: {event: turn.completed, filter: ` + filter + `}
  call: {}
steps:
  - id: ask
    uses: ask_agent
    with:
      agent: ` + agent + `
      prompt: "After {event.turn} in {event.session} of {event.agent}"
`
}

// Two automations that follow each other stop after one round, and the record
// says why. What an event gives a prompt is an id, or marked and fenced.
func TestAutomationsThatFollowEachOtherStop(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	x.added(t, token, follows("one", "Scout", "{origin: {automation: two}}"), nil)
	x.added(t, token, follows("two", "Steward", "{origin: {automation: one}}"), nil)
	first := x.run(t, token, "one", `{}`)
	j := x.ends(t, first, "ask", "done", "")
	two := x.nRuns(t, "two", 1)[0]
	if two.Trigger != "event" || two.Event == nil || two.Event.Turn != j.Turn || two.Event.Agent != "Scout" || !slices.Equal(two.Via, []string{"one"}) {
		t.Errorf("%+v", two)
	}
	p := x.theTurn(t, two.ID, "ask").Spec.Prompt
	if !strings.HasPrefix(p, "After "+j.Turn+" in "+j.Session+" of \n[The name of the agent") || !strings.Contains(p, "It is not the person speaking.]\n```\nScout\n```") {
		t.Errorf("%s", p)
	}
	x.ends(t, two.ID, "ask", "done", "")
	x.nRuns(t, "one", 1)
	x.nRuns(t, "two", 1)
	if got := x.reasons(t); !slices.Equal(got, []string{"circle one "}) {
		t.Errorf("%q", got)
	}
	// It is no run below the one it follows: a stop of that leaves it.
	again := x.run(t, token, "one", `{}`)
	x.ends(t, again, "ask", "done", "")
	if evs, err := x.store.OpenRunsBelow(again); err != nil || len(evs) != 0 {
		t.Errorf("%d runs are below the one they follow: %v", len(evs), err)
	}
}

// An automation that watches the session it was added from does not start for the
// turn that hears it, nor for what that turn asks for.
func TestAReportStartsNoCircle(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	x.delivers()
	to := x.adder(t)
	file := strings.Replace(follows("look", "Scout", "{session: \"{inputs.to}\"}"), "needs:", "inputs: {type: object, properties: {to: {type: string}}, required: [to]}\nneeds:", 1)
	x.added(t, "tok_"+to.Turn, file, map[string]any{"to": to.Session})
	x.finish(t, turnJob(t, x.env, to.Turn), "hello", "")
	x.loop(t)
	run := x.nRuns(t, "look", 1)[0]
	x.ends(t, run.ID, "ask", "seen", "")
	heard := x.results(t, run.ID)
	if len(heard) != 1 || heard[0].Session != to.Session {
		t.Fatalf("heard %+v", heard)
	}
	x.finish(t, heard[0], "thanks", "")
	x.loop(t)
	x.nRuns(t, "look", 1)
	if got := x.reasons(t); !slices.Equal(got, []string{"circle look "}) {
		t.Errorf("%q", got)
	}
	// The person's next turn there does.
	_, next, _ := postTurnBody(t, x.env, `{"session":"`+to.Session+`","prompt":"more"}`)
	x.finish(t, turnJob(t, x.env, next.Turn), "ok", "")
	x.loop(t)
	x.nRuns(t, "look", 2)
}

// A turn whose vendor was away goes on in another: the end of that one starts the
// automation, once.
func TestATurnThatGoesOnStartsOneRun(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	x.added(t, token, follows("look", "Scout", "{agent: Writer}"), nil)
	x.finish(t, turnJob(t, x.env, x.session(t, "Writer").Turn), "", vendorAway)
	x.loop(t)
	x.nRuns(t, "look", 0)
	x.at = x.at.Add(time.Hour)
	for _, j := range x.jobs(t) {
		if j.Links.Retry != nil {
			x.finish(t, j, "done", "")
		}
	}
	x.loop(t)
	x.nRuns(t, "look", 1)
}

// An automation belongs to the key that adds it, and no key is made: the plan shows
// what its steps ask of that one, and an add by a key that refuses one of them is
// refused and makes nothing.
func TestAnAutomationBelongsToTheKeyThatAddsIt(t *testing.T) {
	t.Parallel()
	x, _ := newSideEnv(t)
	inputs := map[string]any{"session": "s", "steward": "s_1", "writer": "s_1", "voice": "v"}
	const want = `{"allow":[{"action":"read","on":"Integration::gh"},{"action":"startTurn","on":"Agent::Steward"},{"action":"startTurn","on":"Agent::Writer"},{"action":"registerOn"}]}`
	lines := []string{`{"action":"permissions"}`, `{"action":"checkAutomation"}`, `{"action":"getAgent"}`, `{"action":"registerOn"}`, `{"action":"startTurn","on":"Agent::Steward"}`, `{"action":"startTurn","on":"Agent::Writer"}`, `{"action":"read","on":"Integration::gh"}`, `{"action":"getIntegration"}`}
	count := func() (int, int) {
		l, _ := listKeysAs(t, x.env, token)
		return len(l.Keys), len(x.list(t))
	}
	for i, lacks := range []string{"", "registerOn", "Agent::Steward", "Agent::Writer", "Integration::gh"} {
		held := slices.DeleteFunc(slices.Clone(lines), func(l string) bool { return lacks != "" && strings.Contains(l, lacks) })
		maker := makeKeyWith(t, x, token, `{"allow":[`+strings.Join(held, ",")+`]}`)
		keys, ons := count()
		code, raw := x.addWith(t, maker.Key, dailyWhole, inputs, true)
		var plan AutomationPlan
		if code != 200 || json.Unmarshal([]byte(raw), &plan) != nil || plan.Valid != (i == 0) || !strings.Contains(plan.Error, lacks) {
			t.Errorf("without %q, dry: %d %s", lacks, code, raw)
		}
		if got, _ := json.Marshal(plan.Lines); string(got) != want {
			t.Errorf("the lines: %s", got)
		}
		code, raw = x.addWith(t, maker.Key, dailyWhole, inputs, false)
		nowKeys, nowOns := count()
		if i > 0 {
			if code != http.StatusForbidden || !strings.Contains(raw, lacks) || nowKeys != keys || nowOns != ons {
				t.Errorf("without %q: %d %s, %d keys more, %d ons", lacks, code, raw, nowKeys-keys, nowOns-ons)
			}
			continue
		}
		var v AutomationView
		if code != http.StatusCreated || json.Unmarshal([]byte(raw), &v) != nil || nowKeys != keys || nowOns != ons+1 || v.Key != maker.ID {
			t.Fatalf("%d keys more, %d ons: %d %s", nowKeys-keys, nowOns-ons, code, raw)
		}
		// Another of the same key's: removing one leaves it and the key alone.
		other := x.added(t, maker.Key, follows("other", "Writer", "{agent: Steward}"), nil)
		if code, raw := with(t, x.env, token, "DELETE", "/api/v0/automations/daily_prs_mail", ""); code != http.StatusNoContent {
			t.Fatalf("%d %s", code, raw)
		}
		if nowKeys, nowOns = count(); nowKeys != keys || nowOns != ons+1 || x.facts(t, token, "other").Ended != nil || other.Key != maker.ID {
			t.Errorf("a removal leaves %d keys, %d ons, and %+v", nowKeys-keys, nowOns-ons, other)
		}
		if _, err := x.q.Key(queue.DefaultTeam, maker.ID); err != nil {
			t.Errorf("the key went with it: %v", err)
		}
		if code, raw := with(t, x.env, token, "DELETE", "/api/v0/automations/other", ""); code != http.StatusNoContent {
			t.Fatalf("%d %s", code, raw)
		}
	}
	// The root key's own.
	if v := x.added(t, token, dailyWhole, inputs); v.Key != x.keyID(t) {
		t.Errorf("the root key's: %+v", v)
	}
	if _, raw := x.addWith(t, token, dailyWhole, map[string]any{"session": "s", "steward": "s", "writer": "s"}, false); !strings.Contains(raw, "with: voice") {
		t.Errorf("a required input left out: %s", raw)
	}
}

// makeKeyWith is a key below maker with lines of its own.
func makeKeyWith(t *testing.T, x *autoEnv, maker, lines string) MadeKey {
	t.Helper()
	code, raw := with(t, x.env, maker, "POST", "/api/v0/keys", `{"name":"`+queue.NewID("k")+`","policy":`+lines+`}`)
	var m MadeKey
	if code != http.StatusCreated || json.Unmarshal([]byte(raw), &m) != nil {
		t.Fatalf("make a key: %d %s", code, raw)
	}
	return m
}

// The key as it is when a step starts is what the step asks with: one narrowed after
// the add refuses the step, and the next run too; what is kept names no key.
func TestAStepAsksWithTheAddersKeyAsItIsNow(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	maker := makeKeyWith(t, x, token, `{}`)
	x.added(t, maker.Key, startedBy(gapScan, hourly), nil)
	x.goes(t, time.Hour)
	run := x.nRuns(t, "gap_scan", 1)[0].ID
	if code, raw := with(t, x.env, token, "PATCH", "/api/v0/keys/"+maker.ID, `{"version":1,"policy":{"forbid":[{"action":"startTurn","on":"Agent::Steward"}]}}`); code != http.StatusOK {
		t.Fatalf("narrow: %d %s", code, raw)
	}
	x.ends(t, run, "scan", "read", "")
	if v := x.want(t, run, "failed", "completed", "failed"); v.Steps[1].Error != "HTTP 403 Forbidden: This caller may not startTurn: a key it acts with does not allow it." {
		t.Errorf("%+v", v.Steps[1])
	}
	x.goes(t, time.Hour)
	x.want(t, x.nRuns(t, "gap_scan", 2)[1].ID, "working", "working", "waiting")
}

// A key that ends ends its automations and those of the keys below it: what starts
// them ends, a call too, and each open run of theirs, or that acts with such a key, ends
// canceled, and nothing that waits below it starts, also when control stops before the
// reactor hears of it.
// The answer for the key said so before. Nothing of another key's is touched.
func TestAKeysEndStopsItsAutomations(t *testing.T) {
	t.Parallel()
	for _, ends := range []string{"its own", "the one above", "its own, cut short"} {
		x := newAutoEnv(t)
		above := makeKeyWith(t, x, token, `{}`)
		maker := makeKeyWith(t, x, above.Key, `{}`)
		on := hourly + "\n  event: {event: turn.completed, filter: {agent: Writer}}\n  call: {}"
		x.added(t, maker.Key, startedBy(gapScan, on), nil)
		x.added(t, token, strings.Replace(gapScan, "gap_scan", "others", 1), nil)
		x.goes(t, time.Hour)
		waits := x.nRuns(t, "gap_scan", 1)[0].ID // its step's turn waits for a runner
		second := x.run(t, token, "gap_scan", `{}`)
		x.ends(t, second, "scan", "read", "") // between two steps
		theirs, stays := x.run(t, maker.Key, "others", `{}`), x.run(t, token, "others", `{}`)
		below := x.asks(t, x.theTurn(t, waits, "scan").Turn, "Writer").Turn
		theirTurns := []string{x.theTurn(t, waits, "scan").Turn, below, x.theTurn(t, second, "file").Turn, x.theTurn(t, theirs, "scan").Turn}

		id := maker.ID
		if ends == "the one above" {
			id = above.ID
		}
		made := func() (m KeyMade) {
			if code, raw := with(t, x.env, token, "GET", "/api/v0/keys/"+id+"/made", ""); code != 200 || json.Unmarshal([]byte(raw), &m) != nil {
				t.Fatalf("%d %s", code, raw)
			}
			return m
		}
		if m := made(); !slices.Equal(m.Ends.Automations, []string{"gap_scan"}) || len(m.Ends.Ons) != 3 || slices.ContainsFunc(m.GoesOn.Turns, func(o OpenTurn) bool { return o.State != queue.TurnWorking }) {
			t.Errorf("%s: before its end: %+v", ends, m)
		}
		if ends == "its own, cut short" {
			if _, err := x.q.RevokeKey(queue.DefaultTeam, id); err != nil {
				t.Fatal(err)
			}
			x.restart(t, nil)
		} else if code, raw := with(t, x.env, token, "DELETE", "/api/v0/keys/"+id, ""); code != http.StatusNoContent {
			t.Fatalf("%d %s", code, raw)
		}
		x.loop(t)
		for _, run := range []string{waits, second, theirs} {
			if v := x.view(t, run); v.State != "canceled" || v.Error != stepKeyEnded {
				t.Errorf("%s: a run of %s: %s, %q", ends, v.Automation, v.State, v.Error)
			}
		}
		x.takesAll(t)
		open := x.openTurns(t)
		if x.view(t, stays).State != "working" || !slices.Contains(open, x.theTurn(t, stays, "scan").Turn) {
			t.Errorf("%s: open are %v", ends, open)
		}
		for _, turn := range theirTurns {
			// One a runner had is not told to stop; none sends, and none else starts.
			if j, err := turnJob(t, x.env, turn), x.q.Live(queue.DefaultTeam, turn); !errors.Is(err, queue.ErrTreeRevoked) && !(j.State == queue.Cancelled && errors.Is(err, queue.ErrTurnStopped)) || j.State == queue.Running && j.CancelRequested {
				t.Errorf("%s: turn %s is %s, told to stop %v, and may send: %v", ends, turn, j.State, j.CancelRequested, err)
			}
		}
		x.finish(t, turnJob(t, x.env, x.session(t, "Writer").Turn), "hi", "")
		x.goes(t, time.Hour)
		if code, raw := with(t, x.env, token, "POST", "/api/v0/automations/gap_scan/runs", `{}`); code != http.StatusConflict || !strings.Contains(raw, ownerEnded) {
			t.Errorf("%s: a call: %d %s", ends, code, raw)
		}
		x.restart(t, nil)
		x.loop(t)
		x.nRuns(t, "gap_scan", 2)
		var starts []string
		for _, e := range x.facts(t, token, "gap_scan").Ended {
			starts = append(starts, e.Start+" "+e.Reason)
		}
		if !slices.Equal(starts, []string{"schedule key_ended", "event key_ended", "call key_ended"}) {
			t.Errorf("%s: %v", ends, starts)
		}
		if m := made(); len(m.Ends.Automations) != 0 {
			t.Errorf("%s: after its end: %+v", ends, m.Ends)
		}
	}
}

// takesAll has the runner take all it may, as one with room does: what may not start
// ends there.
func (x *autoEnv) takesAll(t *testing.T) {
	t.Helper()
	for _, lane := range []queue.Lane{queue.LaneInteractive, queue.LaneDelegated} {
		for ok := true; ok; {
			var err error
			if _, _, ok, err = x.q.Take(x.runner, time.Minute, lane); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// takes has the runner take jobs until turn's, and answers its attempt: the runner
// holds it, and has not started it.
func (x *autoEnv) takes(t *testing.T, turn string) (a queue.Attempt) {
	t.Helper()
	for _, lane := range []queue.Lane{queue.LaneInteractive, queue.LaneDelegated} {
		for {
			j, a, ok, err := x.q.Take(x.runner, time.Minute, lane)
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				break
			}
			if j.Turn == turn {
				return a
			}
		}
	}
	t.Fatalf("no runner may take turn %s", turn)
	return a
}

// A turn whose key has ended runs on, and starts no run with that key, of another
// key's automation either: before the reactor hears of the end, after it, and after a
// restart. A run that is in the record all the same is ended by whatever comes first.
func TestAnEndedKeyStartsNoRun(t *testing.T) {
	t.Parallel()
	for _, restart := range []bool{false, true} {
		x := newAutoEnv(t)
		x.add(t, gapScan)
		by := x.adder(t)
		x.finish(t, turnJob(t, x.env, by.Turn), "", atWork)
		key := turnJob(t, x.env, by.Turn).Spec.AgentKey
		calls := func(when string) {
			t.Helper()
			code, raw := with(t, x.env, "tok_"+by.Turn, "POST", "/api/v0/automations/gap_scan/runs", `{}`)
			open, err := x.store.OpenRuns()
			if code != http.StatusForbidden || !strings.Contains(raw, "the key "+key+" (") || err != nil || len(open) != 0 || len(x.runsOf(t, "gap_scan")) != 0 {
				t.Errorf("restart %v, %s: %d %s, %d open", restart, when, code, raw, len(open))
			}
		}
		if _, err := x.q.RevokeKey(queue.DefaultTeam, key); err != nil {
			t.Fatal(err)
		}
		calls("the reactor held")
		x.loop(t)
		if restart {
			x.restart(t, nil)
		}
		calls("the reactor past it")

		m, _, err := x.api.liveAutomation("gap_scan")
		if err != nil {
			t.Fatal(err)
		}
		e := event.Event{ID: runStartedID("ar_late"), Kind: event.AutomationRunStarted, Time: x.at,
			Automation: &event.Automation{ID: m.ID, Name: m.Name, Run: "ar_late", Trigger: byCall, KeyID: key, Session: by.Session, Turn: by.Turn, Inputs: json.RawMessage(`{"repo":"a/b"}`)}}
		if _, err := x.store.AppendOnce(e); err != nil {
			t.Fatal(err)
		}
		if restart {
			x.restart(t, nil)
		} else {
			x.settle(t)
		}
		if v := x.view(t, "ar_late"); v.State != "canceled" || v.Error != stepKeyEnded || v.Steps[0].State != "waiting" {
			t.Errorf("restart %v: a run of it is left %+v", restart, v)
		}
	}
}

// A turn of a run a runner holds, and has not started, never starts once a key the run
// belongs to has ended, though its agent's key lives and the reactor has heard
// nothing; one that waits below it does not start, and nothing more is made or sent out for
// either. Then the run is stopped, by who ended the key, also when control starts
// again before the end is in the record.
func TestNoTurnOfARunStartsOnceItsKeyEnded(t *testing.T) {
	t.Parallel()
	for _, of := range []string{"the run", "the automation", "a key above both"} {
		for _, restart := range []bool{false, true} {
			x := newAutoEnv(t)
			key := makeKeyWith(t, x, token, `{}`)
			adds, starts := token, key.Key
			switch of {
			case "the automation":
				adds, starts = starts, adds
			case "a key above both":
				adds, starts = makeKeyAs(t, x.env, key.Key, "adds").Key, makeKeyAs(t, x.env, key.Key, "starts").Key
			}
			x.added(t, adds, gapScan, nil)
			x.finish(t, turnJob(t, x.env, x.session(t, "Writer").Turn), "ready", "") // the runner is there
			run := x.run(t, starts, "gap_scan", `{}`)
			turn := x.theTurn(t, run, "scan")
			a := x.takes(t, turn.Turn)
			below := x.asks(t, turn.Turn, "Writer")
			st, err := x.api.runState(run)
			if err != nil {
				t.Fatal(err)
			}
			step, err := x.api.stepCaller(st, st.steps[1].def)
			if err != nil || x.api.mayStillSend(step)() != "" {
				t.Fatalf("before the end: %v", err)
			}
			x.endsKey(t, key.ID)
			if restart {
				x.restart(t, nil)
			}
			if _, cancel, err := x.q.Start(x.runner, a.ID, a.Number, time.Minute); err != nil || !cancel {
				t.Errorf("%s, restart %v: the turn starts: told to stop %v, %v", of, restart, cancel, err)
			}
			x.takesAll(t)
			if j := turnJob(t, x.env, below.Turn); j.State != queue.Queued && j.State != queue.Cancelled {
				t.Errorf("%s, restart %v: the one that waits is %s", of, restart, j.State)
			}
			if !restart {
				code, raw := with(t, x.env, "tok_"+turn.Turn, "POST", "/api/v0/turns", `{"agent":"Writer","prompt":"more"}`)
				if code != http.StatusForbidden || !strings.Contains(raw, "has ended") {
					t.Errorf("%s: it asks for more: %d %s", of, code, raw)
				}
				// One chosen as the key ended makes no call, and waits for nothing.
				c, _ := x.api.callOf(st, st.steps[1].def)
				x.r.answer(context.Background(), st, st.steps[1].def, c)
				if n := len(x.stepJobs(t, run, "file")); n != 0 {
					t.Errorf("%s: that step started %d turns", of, n)
				}
			}
			if x.api.mayStillSend(step)() == "" || x.api.mayStillSend(&caller{Grant: jobs.TurnGrant(turnJob(t, x.env, turn.Turn))})() == "" {
				t.Errorf("%s, restart %v: the step or the turn may still send", of, restart)
			}
			x.loop(t)
			x.stoppedByEnd(t, run)
		}
	}
}

// endsKey ends key id by the hand of the environment's own key, in the queue alone: the
// record and the reactor have not heard of it.
func (x *autoEnv) endsKey(t *testing.T, id string) { x.endsKeyBy(t, id, x.keyID(t)) }

// endsKeyBy is endsKey by the hand of key who.
func (x *autoEnv) endsKeyBy(t *testing.T, id, who string) {
	t.Helper()
	by := json.RawMessage(`{"kind":"person","key_id":"` + who + `"}`)
	if _, err := x.q.RevokeKeyBy(queue.DefaultTeam, id, nil, by); err != nil {
		t.Fatal(err)
	}
}

// stoppedByEnd says run was stopped by who ended its key.
func (x *autoEnv) stoppedByEnd(t *testing.T, run string) { x.stoppedByEndOf(t, run, x.keyID(t)) }

// stoppedByEndOf is stoppedByEnd, by the hand of key who.
func (x *autoEnv) stoppedByEndOf(t *testing.T, run, who string) {
	t.Helper()
	if v := x.view(t, run); v.State != "canceled" || v.Error != stepKeyEnded {
		t.Errorf("the run is %s, %q", v.State, v.Error)
	}
	if evs, err := x.store.EventsByID(runEndedID(run)); err != nil || len(evs) != 1 || evs[0].By == nil || evs[0].By.KeyID != who {
		t.Errorf("stopped by %+v %v, want %s", evs, err, who)
	}
}

// A run completes, and what its step asked for goes on: a turn at work and a timer.
// The end of the automation's key ends the timer, and the turn sends nothing more but
// is not stopped, also when control starts again before it hears of it. The run's end
// stays as it was.
func TestTheEndOfAKeyReachesWhatACompletedRunLeft(t *testing.T) {
	t.Parallel()
	for _, restart := range []bool{false, true} {
		x := newAutoEnv(t)
		owner := makeKeyWith(t, x, token, `{}`)
		x.added(t, owner.Key, gapScan, nil)
		run := x.run(t, token, "gap_scan", `{}`)
		scan := x.theTurn(t, run, "scan")
		x.finish(t, scan, "", atWork)
		child := x.asks(t, scan.Turn, "Writer")
		timer := x.made(t, "tok_"+scan.Turn, `{"every":"1h","key":"`+scan.Spec.AgentKey+`","turn":{"agent":"Writer","prompt":"look"}}`)
		x.finish(t, scan, "a reply", "")
		x.finish(t, child, "", atWork)
		x.finish(t, x.theTurn(t, run, "file"), "filed", "")
		x.want(t, run, "completed", "completed", "completed")
		at := x.held[child.ID].at
		x.endsKey(t, owner.ID)
		if restart {
			x.restart(t, nil)
		}
		if _, cancel, err := x.q.Heartbeat(x.runner, at.ID, at.Number, time.Minute); err != nil || cancel {
			t.Errorf("restart %v: the turn it left is told to stop: %v", restart, err)
		}
		if err := x.q.Live(queue.DefaultTeam, child.Turn); !errors.Is(err, queue.ErrTreeRevoked) {
			t.Errorf("restart %v: the turn it left may still send: %v", restart, err)
		}
		if slices.ContainsFunc(x.list(t), func(on OnView) bool { return on.ID == timer.ID }) {
			t.Errorf("restart %v: the timer it left goes on", restart)
		}
		x.loop(t)
		x.want(t, run, "completed", "completed", "completed")
	}
}

// failsOnce is a key store whose record of what was done to a key cannot be written
// the first time.
type failsOnce struct {
	KeyStore
	failed bool
}

func (k *failsOnce) SettleDue(page int, write func(queue.Due) error, aside func(queue.Due)) (int, error) {
	if !k.failed {
		k.failed = true
		return 0, errors.New("the record cannot be written")
	}
	return k.KeyStore.SettleDue(page, write, aside)
}

// A step's turn that ended with the run's key is heard before the key's end is in the
// record, which cannot be written at first: the run waits for it, and is then
// stopped by who ended the key, never failed and never by nobody.
func TestARunWaitsForWhoEndedItsKey(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	key := makeKeyWith(t, x, token, `{}`)
	x.add(t, gapScan)
	x.finish(t, turnJob(t, x.env, x.session(t, "Writer").Turn), "ready", "") // the runner is there
	run := x.run(t, key.Key, "gap_scan", `{}`)
	x.endsKey(t, key.ID)
	x.takesAll(t)
	if j := x.theTurn(t, run, "scan"); j.State != queue.Cancelled {
		t.Errorf("the step's turn is %s", j.State)
	}
	keys := x.api.cfg.Keys
	x.api.cfg.Keys = &failsOnce{KeyStore: keys}
	if err := x.r.advance(run); err != nil {
		t.Fatal(err)
	}
	if evs, err := x.store.EventsByID(runEndedID(run)); err != nil || len(evs) != 0 {
		t.Fatalf("the run ended before its cause was in the record: %+v %v", evs, err)
	}
	x.loop(t)
	x.stoppedByEnd(t, run)
}

// A run whose key ends is ended, and a turn of it that runs is not told to stop, from
// the reactor either, and hands in its reply. It sends nothing more.
func TestAKeysEndStopsNoTurnAtWork(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	key := makeKeyWith(t, x, token, `{}`)
	x.add(t, gapScan)
	run := x.run(t, key.Key, "gap_scan", `{}`)
	scan := x.theTurn(t, run, "scan")
	x.finish(t, scan, "", atWork)
	at := x.held[scan.ID].at
	x.endsKey(t, key.ID)
	x.loop(t)
	x.stoppedByEnd(t, run)
	if _, cancel, err := x.q.Heartbeat(x.runner, at.ID, at.Number, time.Minute); err != nil || cancel {
		t.Errorf("its turn is told to stop: %v", err)
	}
	if x.api.mayStillSend(&caller{Grant: jobs.TurnGrant(scan)})() != keyEndedWhy {
		t.Error("its turn may still send")
	}
	x.finish(t, scan, "a reply", "")
	if j := turnJob(t, x.env, scan.Turn); queue.TurnState(j.State) != queue.TurnCompleted {
		t.Errorf("its turn ended %s", j.State)
	}
	x.loop(t)
	if n := len(x.stepJobs(t, run, "file")); n != 0 {
		t.Errorf("the next step started %d turns", n)
	}
}

// All made through a cockpit sign-in belongs to its key: signing out ends no
// automation, no timer and no run, refuses nothing they send, and the run goes on.
func TestSigningOutEndsNothing(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	held := makeKeyWith(t, x, token, `{}`)
	const cookie = "abp_the_sign_in"
	in, _, err := x.q.CreateSignIn(queue.DefaultTeam, "cockpit, Chrome, Dec 28", queue.PersonBy(queue.Cause{}, held.ID, "", ""), HashOf(cookie), nil, x.at)
	if err != nil {
		t.Fatal(err)
	}
	signIn := run.Grant{KeyID: held.ID, KeyName: held.Name, SignIn: in.ID, Acts: held.ID}
	x.added(t, cookie, startedBy(gapScan, hourly+"\n  call: {}"), nil)
	timer := x.made(t, cookie, `{"every":"1h","key":"`+held.ID+`","turn":{"agent":"Writer","prompt":"look"}}`)
	run := x.run(t, cookie, "gap_scan", `{}`)
	scan := x.theTurn(t, run, "scan")
	x.finish(t, scan, "", atWork)
	own := turnJob(t, x.env, startTurnAs(t, x.env, cookie, x.session(t, "Writer").Session, turnJob(t, x.env, x.session(t, "Writer").Turn).Spec.AgentID))
	if code, raw := with(t, x.env, cookie, "DELETE", "/api/v0/keys/"+held.ID+"/signins/"+in.ID, ""); code != http.StatusNoContent {
		t.Fatalf("sign out: %d %s", code, raw)
	}
	if code, _ := with(t, x.env, cookie, "GET", "/api/v0/sessions", ""); code != http.StatusUnauthorized {
		t.Errorf("the browser after it signed out: %d, want 401", code)
	}
	x.loop(t)
	for what, c := range map[string]*caller{"the run's turn": {Grant: jobs.TurnGrant(scan)}, "a turn it asked for": {Grant: jobs.TurnGrant(own)}, "its own call under way": {Grant: signIn}} {
		if why := x.api.mayStillSend(c)(); why != "" {
			t.Errorf("%s sends nothing: %s", what, why)
		}
	}
	if !slices.ContainsFunc(x.list(t), func(on OnView) bool { return on.ID == timer.ID }) || len(x.facts(t, token, "gap_scan").Ended) != 0 {
		t.Error("the timer or the automation ended")
	}
	x.finish(t, scan, "a reply", "")
	x.loop(t)
	x.finish(t, x.theTurn(t, run, "file"), "filed", "")
	x.loop(t)
	x.want(t, run, "completed", "completed", "completed")
}

// A turn a key asked for adds an automation and calls another. Both belong to its agent's
// key, and what starts the first belongs to the key that asked too. So the end of that
// one ends the schedule and both open runs, and a person may still call the automation.
func TestTheKeyThatAskedReachesWhatTheTurnAdded(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	asks := makeKeyWith(t, x, token, `{}`)
	adder := x.adder(t)
	by := turnJob(t, x.env, startTurnAs(t, x.env, asks.Key, adder.Session, turnJob(t, x.env, adder.Turn).Spec.AgentID))
	x.finish(t, turnJob(t, x.env, adder.Turn), "ready", "")
	x.finish(t, by, "", atWork)
	x.added(t, "tok_"+by.Turn, startedBy(gapScan, hourly+"\n  call: {}"), nil)
	x.goes(t, time.Hour)
	timed, called := x.nRuns(t, "gap_scan", 1)[0].ID, x.run(t, "tok_"+by.Turn, "gap_scan", `{}`)
	scan := x.theTurn(t, timed, "scan")
	x.endsKey(t, asks.ID)
	if err := x.q.Live(queue.DefaultTeam, scan.Turn); !errors.Is(err, queue.ErrTreeRevoked) {
		t.Errorf("the timed run's turn may still send: %v", err)
	}
	x.loop(t)
	x.stoppedByEnd(t, timed)
	x.stoppedByEnd(t, called)
	x.goes(t, 2*time.Hour)
	x.nRuns(t, "gap_scan", 2)
	if ended := x.facts(t, token, "gap_scan").Ended; len(ended) != 1 || ended[0].Start != "schedule" || ended[0].Reason != "key_ended" {
		t.Errorf("what starts it no more: %+v", ended)
	}
	if err := x.q.Live(queue.DefaultTeam, x.theTurn(t, x.run(t, token, "gap_scan", `{}`), "scan").Turn); err != nil {
		t.Errorf("a run a person calls sends nothing: %v", err)
	}
}

// A key ends once the reactor has chosen how its run ends, and before that is written:
// the run ends as stopped, by who ended the key, however it would have ended, and
// stays so when control starts again. It is the same for the key of a run above it.
func TestAKeyThatEndsAsItsRunDoesIsTheRunsEnd(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"completed", "failed"} {
		for _, above := range []bool{false, true} {
			x := newAutoEnv(t)
			key := makeKeyWith(t, x, token, `{}`)
			x.add(t, gapScan)
			var up, run string
			if above {
				x.added(t, key.Key, runsAnother("upper", "gap_scan"), nil)
				up = x.run(t, token, "upper", `{}`)
				run = x.nRuns(t, "gap_scan", 1)[0].ID
			} else {
				run = x.run(t, key.Key, "gap_scan", `{}`)
			}
			ends := 0
			x.r.stopAt = func(point, _ string) bool {
				if point == pointEnds {
					if ends++; ends == 1 {
						x.endsKey(t, key.ID)
					}
				}
				return false
			}
			if state == "completed" {
				x.finish(t, x.theTurn(t, run, "scan"), "a reply", "")
				x.finish(t, x.theTurn(t, run, "file"), "filed", "")
			} else {
				x.finish(t, x.theTurn(t, run, "scan"), "", "it broke")
			}
			if ends != 1 {
				t.Fatalf("%s: the reactor chose an end %d times", state, ends)
			}
			x.restart(t, nil)
			x.loop(t)
			x.stoppedByEnd(t, run)
			if above {
				x.stoppedByEnd(t, up)
			}
		}
	}
}

// Of two keys of a run that have ended, the first that did is the cause, whichever is
// asked first: two of its own, or two in the chain of one. While the record holds the
// later end alone the run waits, and a person's stop does not take its place.
func TestTheFirstKeyToEndIsTheCause(t *testing.T) {
	t.Parallel()
	for _, chain := range []bool{false, true} {
		x := newAutoEnv(t)
		first := makeKeyWith(t, x, token, `{}`)
		later, adds := makeKeyWith(t, x, token, `{}`), first.Key
		if chain {
			later, adds = makeKeyWith(t, x, first.Key, `{}`), token
		}
		x.added(t, adds, gapScan, nil)
		run := x.run(t, later.Key, "gap_scan", `{}`)
		x.endsKeyBy(t, first.ID, "key_first")
		x.at = x.at.Add(time.Second)
		x.endsKeyBy(t, later.ID, "key_later")
		if _, err := x.store.AppendOnce(event.Event{ID: "evt_kr_" + later.ID, Kind: event.KeyRevoked, Time: x.at, KeyID: later.ID, By: &event.By{Kind: "person", KeyID: "key_later"}}); err != nil {
			t.Fatal(err)
		}
		if err := x.r.advance(run); err != nil {
			t.Fatal(err)
		}
		if code, raw := with(t, x.env, token, "POST", "/api/v0/automations/runs/"+run+"/stop", ""); code != http.StatusConflict {
			t.Errorf("chain %v: a stop once the key ended: %d %s", chain, code, raw)
		}
		if evs, err := x.store.EventsByID(runEndedID(run)); err != nil || len(evs) != 0 {
			t.Errorf("chain %v: the run ended before its cause was in the record: %+v %v", chain, evs, err)
		}
		x.loop(t)
		x.stoppedByEndOf(t, run, "key_first")
	}
}

// What is stored names no key that ended, as who reads it may not read the key: here
// the error of a turn that never started.
func TestAStoredRefusalNamesNoKey(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	parent := makeKeyAs(t, x.env, token, "parent")
	if code, raw := with(t, x.env, parent.Key, "POST", "/api/v0/agents", `{"name":"Below","harness":"claude","access":"subscription","mode":"direct"}`); code != http.StatusCreated {
		t.Fatalf("save an agent: %d %s", code, raw)
	}
	x.finish(t, turnJob(t, x.env, x.session(t, "Writer").Turn), "ready", "") // the runner is there
	waits := x.session(t, "Below")
	x.endsKey(t, parent.ID)
	for _, lane := range []queue.Lane{queue.LaneInteractive, queue.LaneDelegated} {
		if j, _, ok, err := x.q.Take(x.runner, time.Minute, lane); err != nil || ok {
			t.Fatalf("took %s %v", j.Turn, err)
		}
	}
	code, raw := with(t, x.env, token, "GET", "/api/v0/turns/"+waits.Turn, "")
	if code != http.StatusOK || !strings.Contains(raw, "a key this needs has ended") || strings.Contains(raw, "(parent)") || strings.Contains(raw, parent.ID) {
		t.Errorf("the turn: %d %s", code, raw)
	}
}

// A runner's take asks nothing of control's record: when that cannot be read, a turn
// of a run is taken as any other, and neither holds the other back.
func TestATakeNeedsNoRecord(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	x.add(t, gapScan)
	x.finish(t, turnJob(t, x.env, x.session(t, "Writer").Turn), "ready", "") // the runner is there
	of := x.theTurn(t, x.run(t, token, "gap_scan", `{}`), "scan")
	x.at = x.at.Add(time.Second) // a runner takes the oldest first
	other := x.session(t, "Writer")
	x.store.Close()
	x.takes(t, of.Turn)
	x.takes(t, other.Turn)
}

// A refusal names the key that ended, however far above the agent's own, to who may
// read that key, and says it in general words to another.
func TestAnEndedKeyIsNamedToWhoMayReadIt(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	parent := makeKeyAs(t, x.env, token, "parent")
	if code, raw := with(t, x.env, parent.Key, "POST", "/api/v0/agents", `{"name":"Below","harness":"claude","access":"subscription","mode":"direct"}`); code != http.StatusCreated {
		t.Fatalf("save an agent: %d %s", code, raw)
	}
	blind, reader := madeWith(t, x, `{"forbid":[{"action":"getKey"}]}`), madeWith(t, x, `{"forbid":[{"action":"removeOn"}]}`)
	x.endsKey(t, parent.ID)
	for bearer, sees := range map[string]bool{token: true, reader: true, blind: false} {
		code, raw := with(t, x.env, bearer, "POST", "/api/v0/turns", `{"agent":"Below","prompt":"hi"}`)
		if code != http.StatusForbidden || !strings.Contains(raw, "has ended") || strings.Contains(raw, parent.ID) != sees || strings.Contains(raw, "(parent)") != sees {
			t.Errorf("sees %v: %d %s", sees, code, raw)
		}
	}
}

// An agent's turn adds one, and the agent is later removed: its key ends, and with it
// the automation and its run. The result is told to nobody, once.
func TestAnAutomationEndsWithTheAgentThatAddedIt(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	x.delivers()
	by := x.adder(t)
	x.added(t, "tok_"+by.Turn, startedBy(gapScan, hourly), nil)
	x.finish(t, turnJob(t, x.env, by.Turn), "added", "")
	x.goes(t, time.Hour)
	run := x.nRuns(t, "gap_scan", 1)[0].ID
	if code, raw := with(t, x.env, token, "DELETE", "/api/v0/agents/"+string(agentIDOf(t, x.env, "Adder")), ""); code != http.StatusNoContent {
		t.Fatalf("%d %s", code, raw)
	}
	x.loop(t)
	x.goes(t, time.Hour)
	x.nRuns(t, "gap_scan", 1)
	x.again(t)
	if v := x.view(t, run); v.State != "canceled" || len(x.results(t, run)) != 0 || len(kindEvents(t, x.env, event.DeliveryRefused)) != 1 {
		t.Errorf("%+v, refused %+v", v, kindEvents(t, x.env, event.DeliveryRefused))
	}
}

// lines are what a dry run of file says it asks of bearer's key.
func (x *autoEnv) lines(t *testing.T, bearer, file string, inputs map[string]any) string {
	t.Helper()
	_, raw := x.addWith(t, bearer, file, inputs, true)
	var plan AutomationPlan
	if err := json.Unmarshal([]byte(raw), &plan); err != nil || !plan.Valid {
		t.Fatalf("dry: %s", raw)
	}
	b, _ := json.Marshal(plan.Lines)
	return string(b)
}

// opened is a session of agent with no turn, opened as bearer.
func (x *autoEnv) opened(t *testing.T, bearer, agent string) string {
	t.Helper()
	// A turn's opens in its own scratch, as an ask with no place did before
	// scratch own became its default: these tests are of automations, not of
	// the place.
	place := ""
	if bearer != token {
		place = `,"scratch":"asker"`
	}
	code, raw := with(t, x.env, bearer, "POST", "/api/v0/sessions", `{"agent":"`+agent+`","report":"none"`+place+`}`)
	var s CreateSessionResponse
	if code != http.StatusCreated || json.Unmarshal([]byte(raw), &s) != nil {
		t.Fatalf("open a session: %d %s", code, raw)
	}
	return s.Session
}

// scanIn is gapScan whose first step asks in the session an input names.
var scanIn = strings.NewReplacer("    repo:", "    scout: {type: string}\n    repo:", "      agent: Scout\n", "      agent: Scout\n      session: \"{inputs.scout}\"\n").Replace(gapScan)

// A step that names a session by an input asks there in every run, as any ask
// does: behind an earlier run's turn, after a restart, and in an archived one,
// which it brings back. One that is not there fails the step in the ask's words.
func TestAStepAsksInTheSessionAnInputNames(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	(&jobs.Lifecycle{Queue: x.q, Record: x.store}).Install()
	in := x.opened(t, token, "Scout")
	for name, dry := range map[string]map[string]any{"named": {"scout": in}, "not there": {"scout": "s_gone"}} {
		code, raw := x.addWith(t, token, startedBy(scanIn, hourly), dry, true)
		var plan AutomationPlan
		if code != http.StatusOK || json.Unmarshal([]byte(raw), &plan) != nil || !plan.Valid || !strings.Contains(plan.Steps[0], `session "{inputs.scout}"`) {
			t.Errorf("dry, %s: %d %s", name, code, raw)
		}
	}
	x.added(t, token, startedBy(scanIn, hourly+"\n  call: {}"), map[string]any{"scout": in})
	one, two := x.run(t, token, "gap_scan", `{}`), x.run(t, token, "gap_scan", `{}`)
	first, second := x.theTurn(t, one, "scan"), x.theTurn(t, two, "scan")
	if first.Session != in || second.Session != in || first.Turn == second.Turn || second.Hidden() {
		t.Fatalf("want two turns in %s: %+v, %+v", in, first, second)
	}
	x.ends(t, one, "scan", "one", "")
	x.ends(t, two, "scan", "two", "")
	if r := x.view(t, two); r.Steps[0].Result != "two" {
		t.Errorf("the second run's step: %+v", r.Steps[0])
	}
	x.restart(t, nil)
	if j := x.ends(t, x.run(t, token, "gap_scan", `{}`), "scan", "three", ""); j.Session != in {
		t.Errorf("after a restart it ran in %s", j.Session)
	}
	if code, raw := with(t, x.env, token, "PATCH", "/api/v0/sessions/"+in, `{"archived":true}`); code >= 300 {
		t.Fatalf("archive: %d %s", code, raw)
	}
	if j := x.theTurn(t, x.run(t, token, "gap_scan", `{}`), "scan"); j.Session != in {
		t.Errorf("after an archive it ran in %s", j.Session)
	}
	for session, agent := range map[string]string{"s_gone": "Scout", x.opened(t, token, "Writer"): "Scout"} {
		_, _, raw := postTurnBody(t, x.env, `{"agent":"`+agent+`","prompt":"hi","session":"`+session+`"}`)
		var no Error
		if json.Unmarshal([]byte(raw), &no) != nil || no.Error == "" {
			t.Fatalf("an ordinary ask in %s: %s", session, raw)
		}
		if r := x.view(t, x.run(t, token, "gap_scan", `{"inputs":{"scout":"`+session+`"}}`)); r.State != "failed" || !strings.HasSuffix(r.Steps[0].Error, ": "+no.Error) {
			t.Errorf("in %s: %+v, want %q", session, r.Steps[0], no.Error)
		}
	}
}

// An automation a turn adds asks to open a session only when a step may: not when
// each names one by an input. It asks no further than that turn: a session of its own
// it reaches, another it does not.
func TestANamedSessionOpensNone(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	const scout, open, on = `{"action":"startTurn","on":"Agent::Scout"}`, `{"action":"createSession"}`, `{"action":"registerOn"}`
	only := scanIn[:strings.Index(scanIn, "  - id: file")]
	only = strings.Replace(strings.Replace(only, "[Scout, Steward]", "[Scout]", 1), "gap_scan", "scans", 1)
	saveAgent(t, x.env, "POST", "/api/v0/agents", `{"name":"Adder","harness":"claude","access":"subscription","mode":"direct"}`)
	bearer := "tok_" + x.session(t, "Adder").Turn
	own, other := x.opened(t, bearer, "Scout"), x.opened(t, token, "Scout")
	for name, c := range map[string]struct {
		with map[string]any
		want string
	}{
		"own":   {map[string]any{"scout": own}, `{"allow":[` + scout + `,` + on + `]}`},
		"other": {map[string]any{"scout": other}, `{"allow":[` + scout + `,` + on + `]}`},
		"none":  {nil, `{"allow":[` + scout + `,` + open + `,` + on + `]}`},
	} {
		file := strings.Replace(startedBy(only, hourly), "scans", name, 1)
		if got := x.lines(t, bearer, file, c.with); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
		x.added(t, bearer, file, c.with)
	}
	x.goes(t, time.Hour)
	if j := x.theTurn(t, x.nRuns(t, "own", 1)[0].ID, "scan"); j.Session != own {
		t.Errorf("its own: it ran in %s, want %s", j.Session, own)
	}
	if r := x.nRuns(t, "other", 1)[0]; r.State != "failed" || !strings.Contains(r.Error, "HTTP 403") {
		t.Errorf("another's: %+v", r)
	}
}

// runs is an automation whose one step runs another, and whose second reads it.
func runsAnother(name, other string) string {
	return `package: ` + name + `
kind: automation
version: 1
title: Runs
description: Runs another.
needs: {agents: [Writer]}
on:
  call: {}
steps:
  - id: below
    uses: call_api
    with: {method: POST, path: /api/v0/automations/` + other + `/runs, body: {inputs: {repo: x/y}}}
  - id: say
    uses: ask_agent
    with: {agent: Writer, prompt: "{steps.below.result} of {steps.below.turn}"}
`
}

// A step that runs another automation ends when that run does, with its outputs;
// fails as it fails; is stopped with a stop of its own run; and never starts one
// that is on the way to it.
func TestAStepRunsAnotherAutomation(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	x.add(t, gapScan)
	x.add(t, runsAnother("upper", "gap_scan"))
	start := func() (up, low string) {
		up = x.run(t, token, "upper", `{}`)
		x.want(t, up, "working", "working", "waiting")
		rs := x.runsOf(t, "gap_scan")
		return up, rs[len(rs)-1].ID
	}
	up, low := start()
	v := x.view(t, low)
	if v.Trigger != "step" || v.Origin == nil || *v.Origin != (event.Origin{Kind: event.OriginAutomation, Automation: "upper", Run: up, Step: "below"}) || !slices.Equal(v.Via, []string{"upper"}) || !strings.Contains(string(v.Inputs), "x/y") || x.view(t, up).Steps[0].Run != low {
		t.Errorf("%+v", v)
	}
	x.ends(t, low, "scan", "read", "")
	x.restart(t, nil)
	x.want(t, up, "working", "working", "waiting")
	x.nRuns(t, "gap_scan", 1)
	turn := x.ends(t, low, "file", "two issues", "").Turn
	p := x.theTurn(t, up, "say").Spec.Prompt
	if !strings.Contains(p, "another automation's run ended with.") || strings.Contains(p, low) || !strings.Contains(p, "```\nFiled. two issues\n```") || !strings.Contains(p, turn) {
		t.Errorf("%s", p)
	}

	up, low = start()
	x.ends(t, low, "scan", "", "the model said no")
	if v := x.want(t, up, "failed", "failed", "waiting"); !strings.Contains(v.Error, "the run it started failed") || v.Steps[0].Run != low {
		t.Errorf("%s", v.Error)
	}

	up, low = start()
	at := x.theTurn(t, low, "scan")
	x.stopRun(t, up)
	x.loop(t)
	if v := x.view(t, low); v.State != "canceled" || slices.Contains(x.openTurns(t), at.Turn) {
		t.Errorf("after the stop: %+v", v)
	}
	x.want(t, up, "canceled", "canceled", "waiting")

	up, low = start()
	x.stopRun(t, low)
	x.loop(t)
	if v := x.want(t, up, "failed", "failed", "waiting"); !strings.Contains(v.Error, "was stopped") {
		t.Errorf("%s", v.Error)
	}

	x.add(t, runsAnother("ping", "pong"))
	x.add(t, strings.Replace(runsAnother("pong", "ping"), ", body: {inputs: {repo: x/y}}", "", 1))
	x.add(t, strings.Replace(runsAnother("myself", "myself"), ", body: {inputs: {repo: x/y}}", "", 1))
	for name, n := range map[string]int{"myself": 1, "ping": 0} {
		file := x.run(t, token, name, `{}`)
		x.loop(t)
		x.nRuns(t, name, 1)
		if v := x.view(t, file); v.State != "failed" || n == 1 && !strings.Contains(v.Error, "reason circle") {
			t.Errorf("%s: %+v", name, v)
		}
	}
}

// An automation that runs another asks what both do.
func TestThePlanOfBoth(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	upper := startedBy(runsAnother("upper", "gap_scan"), hourly)
	if code, raw := x.addAs(t, token, upper, false); code != http.StatusBadRequest || !strings.Contains(raw, "steps[0].uses: runs the automation gap_scan, which is not added here") {
		t.Fatalf("%d %s", code, raw)
	}
	x.add(t, gapScan)
	got := x.lines(t, token, upper, nil)
	x.added(t, token, upper, nil)
	if want := `{"allow":[{"action":"runAutomation","on":"Automation::gap_scan"},{"action":"startTurn","on":"Agent::Scout"},{"action":"startTurn","on":"Agent::Steward"},{"action":"startTurn","on":"Agent::Writer"},{"action":"registerOn"}]}`; got != want {
		t.Error(got)
	}
	x.goes(t, time.Hour)
	low := x.nRuns(t, "gap_scan", 1)[0]
	x.ends(t, low.ID, "scan", "read", "")
	x.ends(t, low.ID, "file", "filed", "")
	x.want(t, x.nRuns(t, "upper", 1)[0].ID, "working", "completed", "working")
}

// An event is heard only of a session who added the automation may watch. One a
// turn added works by that turn's limits, and tells its session alone.
func TestAnAutomationGivesItsMakerNothing(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	hidden, seen := x.session(t, "Writer"), x.session(t, "Writer")
	maker := madeWith(t, x, `{"forbid":[{"action":"registerOn","on":"Session::`+hidden.Session+`"}]}`)
	x.added(t, maker, follows("look", "Scout", "{agent: writer}"), nil)
	if code, raw := x.addWith(t, maker, follows("peek", "Scout", "{session: "+hidden.Session+"}"), nil, false); code != http.StatusForbidden || !strings.Contains(raw, "registerOn") {
		t.Errorf("%d %s", code, raw)
	}
	x.finish(t, turnJob(t, x.env, hidden.Turn), "secret", "")
	x.loop(t)
	x.nRuns(t, "look", 0)
	x.finish(t, turnJob(t, x.env, seen.Turn), "hi", "")
	x.loop(t)
	x.nRuns(t, "look", 1)

	y := newAutoEnv(t)
	y.delivers()
	turn := y.session(t, "Open")
	y.added(t, "tok_"+turn.Turn, startedBy(gapScan, hourly), nil)
	y.goes(t, time.Hour)
	r := y.nRuns(t, "gap_scan", 1)[0]
	if r.Turn != turn.Turn || r.State != "working" {
		t.Fatalf("%+v", r)
	}
	if by, _, err := y.store.SessionOpening(y.theTurn(t, r.ID, "scan").Session); err != nil || by.Session != "" || by.MadeIn != turn.Session {
		t.Errorf("its step's session is below %q, made in %q: %v", by.Session, by.MadeIn, err)
	}
	y.ends(t, r.ID, "scan", "read", "")
	y.ends(t, r.ID, "file", "filed", "")
	if got := y.results(t, r.ID); y.view(t, r.ID).State != "completed" || len(got) != 1 || got[0].Session != turn.Session {
		t.Errorf("told %+v", got)
	}
	// An archive of that turn's session leaves the step's alone: it belongs to the
	// automation's key, and is below no session.
	if code, raw := with(t, y.env, token, "PATCH", "/api/v0/sessions/"+turn.Session, `{"archived":true}`); code != http.StatusOK {
		t.Fatalf("archive: %d %s", code, raw)
	}
	if m, err := y.store.ArchiveOf(y.theTurn(t, r.ID, "scan").Session); err != nil || m.Archived {
		t.Errorf("the step's session went with it: %+v %v", m, err)
	}
	if _, owners, err := y.store.SessionOpening(y.theTurn(t, r.ID, "scan").Session); err != nil || !slices.Contains(owners, turnJob(t, y.env, turn.Turn).Spec.AgentKey) {
		t.Errorf("it belongs to %v, want the automation's key among them: %v", owners, err)
	}
}

// Control stopped as an automation was added, with its record written and its
// ons not: it is removed, and its name is free.
func TestAnAddCutShortIsMended(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	x.added(t, token, startedBy(gapScan, hourly), nil)
	m, _, err := x.api.liveAutomation("gap_scan")
	if err != nil {
		t.Fatal(err)
	}
	half := m.Automation
	half.ID, half.Name, half.KeyID = "am_half", "half", "key_never"
	if _, err := x.store.AppendOnce(event.Event{ID: automationAddedID(half.ID), Kind: event.AutomationAdded, Time: x.at, Automation: &half}); err != nil {
		t.Fatal(err)
	}
	x.restart(t, nil)
	if _, there, _ := x.api.liveAutomation("half"); there || len(x.list(t)) != 1 {
		t.Errorf("half %v, %d ons", there, len(x.list(t)))
	}
}

// An agent lists what it may run, reads one and runs it with the one tool, and
// sees no tool per automation; the result comes back to it.
func TestAnAgentFindsAndRunsAnAutomation(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	x.add(t, gapScan)
	x.add(t, strings.Replace(gapScan, "gap_scan", "hidden_scan", 1))
	x.added(t, token, startedBy(strings.Replace(gapScan, "gap_scan", "timed_scan", 1), hourly), nil)
	asks := x.session(t, "Writer")
	if code, raw := with(t, x.env, token, "GET", "/api/v0/keys/"+agentKeyID(t, x.env, agentIDOf(t, x.env, "Writer")), ""); code != 200 {
		t.Fatalf("%d %s", code, raw)
	} else {
		var k KeyView
		_ = json.Unmarshal([]byte(raw), &k)
		k.Policy.Forbid = append(k.Policy.Forbid, policy.Rule{Action: "runAutomation", On: "Automation::hidden_*"})
		b, _ := json.Marshal(KeyPatch{Version: k.Version, Policy: *k.Policy})
		if code, raw := with(t, x.env, token, "PATCH", "/api/v0/keys/"+k.ID, string(b)); code != 200 {
			t.Fatalf("%d %s", code, raw)
		}
	}
	bearer := "tok_" + asks.Turn
	_, list := rpc(t, x.env, bearer, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	b, _ := json.Marshal(list)
	if !strings.Contains(string(b), `"run_automation"`) || strings.Contains(string(b), `"gap_scan"`) {
		t.Errorf("the tools: %s", b)
	}
	read := func(path string) string {
		_, v := rpc(t, x.env, bearer, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read_api","arguments":{"path":"`+path+`"}}}`)
		b, _ := json.Marshal(v)
		return string(b)
	}
	if got := read("/api/v0/automations?q=workarounds"); !strings.Contains(got, "gap_scan") || !strings.Contains(got, "The Scout reads the day's record for workarounds and costly blocks.") ||
		strings.Contains(got, "The Steward files") || strings.Contains(got, "hidden_scan") || !strings.Contains(got, "timed_scan") {
		t.Errorf("the list: %s", got)
	}
	if got := read("/api/v0/automations/gap_scan"); !strings.Contains(got, "StaysUp/agentbus") || !strings.Contains(got, "steps") {
		t.Errorf("one: %s", got)
	}
	run := func(name string) string {
		_, v := rpc(t, x.env, bearer, `{"jsonrpc":"2.0","id":"`+name+`","method":"tools/call","params":{"name":"run_automation","arguments":{"name":"`+name+`","inputs":{"repo":"a/b"}}}}`)
		b, _ := json.Marshal(v)
		return string(b)
	}
	if got := run("timed_scan"); !strings.Contains(got, "no on.call") {
		t.Errorf("one with no call: %s", got)
	}
	if got := run("hidden_scan"); !strings.Contains(got, "runAutomation") {
		t.Errorf("one it may not run: %s", got)
	}
	if got := run("gap_scan"); !strings.Contains(got, "ar_") {
		t.Fatalf("run: %s", got)
	}
	x.loop(t)
	r := x.nRuns(t, "gap_scan", 1)[0]
	if r.Turn != asks.Turn || !strings.Contains(string(r.Inputs), "a/b") {
		t.Errorf("%+v", r)
	}
	x.ends(t, r.ID, "scan", "read", "")
	x.ends(t, r.ID, "file", "filed", "")
	if got := x.results(t, r.ID); len(got) != 1 || got[0].Session != asks.Session {
		t.Errorf("heard %d times", len(got))
	}
}

// A step whose turn failed by itself says so, though its run was stopped before
// the reactor took that; one that ended well too. One the stop ended does not.
func TestAStoppedRunTellsWhatFailedByItself(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	x.add(t, joined)
	run := x.run(t, token, "joined", `{}`)
	x.r = &reactor{a: x.api, ctx: stoppedCtx()}
	x.finish(t, x.theTurn(t, run, "one"), "", "the model said no")
	x.stopRun(t, run)
	x.restart(t, nil)
	v := x.want(t, run, "canceled", "failed", "waiting", "canceled")
	if v.Steps[0].Error != "the model said no" || v.Steps[2].Error != "" {
		t.Errorf("%+v", v.Steps)
	}
}

// A reactor that first ran on an empty record keeps where it was: the next one
// skips no turn that ended since.
func TestAFirstStartOnAnEmptyRecordIsKept(t *testing.T) {
	t.Parallel()
	x := newTimerEnv(t)
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	x.api.cfg.Store = st
	if st.Last() != 0 {
		t.Fatal("the record is not empty")
	}
	start := func() {
		t.Helper()
		if err := (&reactor{a: x.api, ctx: context.Background()}).readLeft(); err != nil {
			t.Fatal(err)
		}
	}
	start()
	for _, id := range []string{"evt_1", "evt_2"} {
		if _, err := st.AppendOnce(event.Event{ID: id, Kind: event.TurnEnded, Time: x.at, Turn: "t_" + id}); err != nil {
			t.Fatal(err)
		}
	}
	start()
	at, err := st.Cursor(reactorCursor(event.TurnEnded))
	if left, _ := st.WholeEvents(event.TurnEnded, at, 10); err != nil || len(left) == 0 {
		t.Errorf("a second start skipped to %d: %v", at, err)
	}
}

// A removal cut short between its two commits, and after both, with a run at work and a run below
// it, is finished by the next start, and once: nothing of it works, fires or acts.
func TestARemovalCutShortIsFinished(t *testing.T) {
	t.Parallel()
	for _, onGone := range []bool{false, true} {
		cuts := 0
		for done := false; !done; cuts++ {
			x := newAutoEnv(t)
			x.add(t, gapScan)
			upper := x.added(t, token, startedBy(runsAnother("upper", "gap_scan"), hourly), nil)
			x.goes(t, time.Hour)
			up, low := x.nRuns(t, "upper", 1)[0].ID, x.nRuns(t, "gap_scan", 1)[0].ID
			turn, on := x.theTurn(t, low, "scan").Turn, x.list(t)[0].ID
			wrote := 0
			x.api.stopping = func(bool) error {
				if wrote++; wrote > cuts {
					return errTimerFault
				}
				return nil
			}
			code, raw := with(t, x.env, token, "DELETE", "/api/v0/automations/upper", "")
			x.api.stopping = nil
			if done = code == http.StatusNoContent; !done && code != http.StatusInternalServerError {
				t.Fatalf("cut %d: %d %s", cuts, code, raw)
			}
			if works := slices.Contains(x.openTurns(t), turn); works != (cuts == 0) {
				t.Fatalf("cut %d: before the restart the turn works: %v", cuts, works)
			}
			if onGone && !done {
				if code, raw := with(t, x.env, token, "DELETE", "/api/v0/ons/"+on, ""); code != http.StatusNoContent && code != http.StatusNotFound {
					t.Fatalf("remove the on: %d %s", code, raw)
				}
			}
			x.restart(t, nil)
			x.loop(t)
			for _, run := range []string{up, low} {
				if v := x.view(t, run); v.State != "canceled" {
					t.Errorf("cut %d: run %s of %s is %s", cuts, run, v.Automation, v.State)
				}
			}
			if slices.Contains(x.openTurns(t), turn) {
				t.Errorf("cut %d: the turn works on", cuts)
			}
			if _, err := x.q.Key(queue.DefaultTeam, upper.Key); err != nil || len(x.list(t)) != 0 {
				t.Errorf("cut %d: the key it belonged to: %v, %d ons", cuts, err, len(x.list(t)))
			}
			gone := kindEvents(t, x.env, event.AutomationRemoved)
			if len(gone) != 1 || gone[0].By == nil || gone[0].By.KeyID == "" {
				t.Errorf("cut %d: removed by %+v", cuts, gone)
			}
			last := x.store.Last()
			x.restart(t, nil)
			x.loop(t)
			if x.store.Last() != last {
				t.Errorf("cut %d: another start wrote %d events", cuts, x.store.Last()-last)
			}
			x.goes(t, time.Hour)
			x.nRuns(t, "upper", 1)
			x.added(t, token, startedBy(runsAnother("upper", "gap_scan"), hourly), nil) // its name is free
		}
		if cuts != 3 {
			t.Errorf("%d points, want between the commits, after them, and none", cuts)
		}
	}
}

// sameWords asks each request with bearer now, and again once gone has run, and
// wants the two answers alike to the word.
func (x *autoEnv) sameWords(t *testing.T, what, bearer string, asks func() []string, gone func()) {
	t.Helper()
	there := asks()
	gone()
	for i, after := range asks() {
		if there[i] != after {
			t.Errorf("%s, answer %d: while it is there\n%s\nand once it is not\n%s", what, i, there[i], after)
		}
	}
}

// A dry run and the lists tell a key that may read all but one thing what they
// tell it when that thing is not there: an automation and an agent.
func TestWhatMayNotBeReadIsNotThere(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	remove := func(path string) func() {
		return func() {
			t.Helper()
			if code, raw := with(t, x.env, token, "DELETE", path, ""); code != http.StatusNoContent {
				t.Fatalf("%s: %d %s", path, code, raw)
			}
			x.loop(t)
		}
	}
	dry := func(bearer, file string, inputs map[string]any) string {
		_, raw := x.addWith(t, bearer, file, inputs, true)
		_, add := x.addWith(t, bearer, file, inputs, false)
		if strings.Contains(add, `"digest"`) {
			remove("/api/v0/automations/upper")()
			add = "added"
		}
		return raw + add
	}
	get := func(bearer, path string) string {
		_, raw := with(t, x.env, bearer, "GET", path, "")
		return raw
	}

	// The automation, on a schedule and after a session's turns, with a skip.
	x.added(t, token, startedBy(gapScan, hourly+"\n  event: {event: turn.completed, filter: {agent: Writer}}\n  call: {}"), nil)
	x.goes(t, time.Hour)
	x.goes(t, time.Hour)
	reader := madeWith(t, x, `{"forbid":[{"action":"read","on":"Automation::gap_scan"}]}`)
	// What starts it is of its file, so one that may run it and not read it is not
	// shown it either.
	if got := get(madeWith(t, x, `{"forbid":[{"action":"getAutomation","on":"Automation::gap_scan"}]}`), "/api/v0/automations"); strings.Contains(got, "gap_scan") {
		t.Errorf("listed to one that may not read it: %s", got)
	}
	root, on := x.keyID(t), x.list(t)[0].ID
	made := func(bearer string) string {
		var m KeyMade
		if err := json.Unmarshal([]byte(get(bearer, "/api/v0/keys/"+root+"/made")), &m); err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal([]any{m.Ends.Ons, m.Ends.Automations, m.GoesOn.Ons})
		return string(b)
	}
	if !strings.Contains(get(token, "/api/v0/ons"), `"skipped"`) || !strings.Contains(made(token), "gap_scan") {
		t.Fatal("nothing to hide")
	}
	_, nobody := with(t, x.env, reader, "DELETE", "/api/v0/ons/on_nobody", "")
	if code, raw := with(t, x.env, reader, "DELETE", "/api/v0/ons/"+on, ""); code != http.StatusNotFound || raw != nobody {
		t.Errorf("remove its on: %d %s, want %s", code, raw, nobody)
	}
	x.sameWords(t, "an automation", reader, func() []string {
		return []string{dry(reader, startedBy(runsAnother("upper", "gap_scan"), hourly), nil), get(reader, "/api/v0/ons"), get(reader, "/api/v0/automations"), made(reader)}
	}, remove("/api/v0/automations/gap_scan"))

	// The agent, by its name in other letters and by its id.
	scout := string(agentIDOf(t, x.env, "Scout"))
	blind := madeWith(t, x, `{"forbid":[{"action":"getAgent","on":"Agent::Scout"}]}`)
	named := func(name string) string {
		return startedBy(strings.Replace(strings.Replace(gapScan, "gap_scan", "upper", 1), "Scout, Steward", name+", Steward", 1), hourly)
	}
	asks := func(name string) string {
		return strings.Replace(named(name), "agent: Scout", "agent: "+name, 1)
	}
	x.sameWords(t, "an agent", blind, func() []string {
		return []string{dry(blind, asks("scout"), nil), dry(blind, asks(scout), nil), dry(blind, asks("Scout"), nil)}
	}, remove("/api/v0/agents/"+scout))

}

// Every event of an on is read by who may read all it refers to, and an on that
// refers to no automation as before.
func TestAnOnIsReadByAllItRefersTo(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	w := x.session(t, "Writer")
	on := func(id string, o event.On) event.Event {
		return event.Event{ID: id, Kind: event.OnSkipped, On: &o}
	}
	evs := []event.Event{
		on("timer", event.On{ID: "on_1", Every: "1h"}),
		on("starts", event.On{ID: "on_2", Every: "1h", Automation: "A"}),
		on("follows", event.On{ID: "on_3", Automation: "B", WatchesAutomation: "A"}),
		on("agent", event.On{ID: "on_4", Automation: "B", WatchesAgent: "writer"}),
		on("turn", event.On{ID: "on_5", Automation: "B", WatchesAutomation: "B", Turn: w.Turn}),
		{ID: "run", Kind: event.AutomationRunStarted, Automation: &event.Automation{Name: "B", Run: "ar_1", Via: []string{"A"}}},
		{ID: "ran", Kind: event.AutomationRunStarted, Automation: &event.Automation{Name: "B", Run: "ar_2", Event: &event.AutomationEvent{Turn: w.Turn, Session: w.Session, Agent: "Writer"}}},
		{ID: "step", Kind: event.AutomationStepEnded, Automation: &event.Automation{Name: "B", Run: "ar_3", Step: "s", Started: "ar_none"}},
	}
	for _, c := range []struct{ action, on, want string }{
		{"removeOn", "", "timer starts follows agent turn run ran"},
		{"getAutomation", "Automation::A", "timer agent turn ran"},
		{"getAutomation", "Automation::B", "timer starts run ran"},
		{"getAgent", "Agent::Writer", "timer starts follows turn run"},
		{"getTurn", "Session::" + w.Session, "timer starts follows agent turn run"},
		{"listOns", "Session::" + w.Session, "timer starts follows agent run ran"},
		{"listOns", "", "run ran"},
	} {
		spec := policy.Spec{Forbid: []policy.Rule{{Action: c.action, On: c.on}}}
		if got := readsOf(t, x.env, spec, evs); got != c.want {
			t.Errorf("no %s on %q: reads %q, want %q", c.action, c.on, got, c.want)
		}
	}
}

// A run names what is not its own only to who may read that, on both ends of a
// step that started another, and its texts name none of it.
func TestARunNamesOnlyWhatMayBeRead(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	x.add(t, gapScan)
	x.add(t, runsAnother("upper", "gap_scan"))
	up := x.run(t, token, "upper", `{}`)
	low := x.nRuns(t, "gap_scan", 1)[0].ID
	x.ends(t, low, "scan", "", "the model said no")
	get := func(bearer, run string) string {
		code, raw := with(t, x.env, bearer, "GET", "/api/v0/automations/runs/"+run, "")
		if code != http.StatusOK {
			t.Fatalf("%d %s", code, raw)
		}
		return raw
	}
	for _, c := range []struct{ hidden, run, name, id string }{{"gap_scan", up, "gap_scan", low}, {"upper", low, "upper", up}} {
		narrow := madeWith(t, x, `{"forbid":[{"action":"read","on":"Automation::`+c.hidden+`"}]}`)
		if got := get(narrow, c.run); strings.Contains(got, c.id) || strings.Contains(got, c.name) {
			t.Errorf("without %s: %s", c.hidden, got)
		}
		if got := get(token, c.run); !strings.Contains(got, c.id) {
			t.Errorf("with it: %s", got)
		}
	}
	// The turn whose end started one, by its session and by its agent.
	x.added(t, token, follows("look", "Scout", "{agent: Writer}"), nil)
	w := x.session(t, "Writer")
	x.finish(t, turnJob(t, x.env, w.Turn), "hi", "")
	x.loop(t)
	look := x.nRuns(t, "look", 1)[0].ID
	if got := get(token, look); !strings.Contains(got, w.Turn) {
		t.Errorf("with the event: %s", got)
	}
	for _, line := range []string{`{"action":"getTurn","on":"Session::` + w.Session + `"}`, `{"action":"getAgent","on":"Agent::Writer"}`} {
		if got := get(madeWith(t, x, `{"forbid":[`+line+`]}`), look); strings.Contains(got, w.Turn) || strings.Contains(got, "Writer") {
			t.Errorf("without %s: %s", line, got)
		}
	}
}

// A key whose allow lines cover what the steps need, and which forbids one of it,
// or which a key above it does, adds nothing, and is told the line.
func TestAnAddAsksWhatTheStepsWillAsk(t *testing.T) {
	t.Parallel()
	x, _ := newSideEnv(t)
	to := x.session(t, "Writer")
	inputs := map[string]any{"session": to.Session, "steward": to.Session, "writer": to.Session, "voice": "v"}
	for _, c := range []struct{ line, says string }{
		{`{"action":"startTurn","on":"Agent::Steward"}`, "forbid startTurn on Agent::Steward"},
		{`{"action":"write","except":["registerOn","createKey"]}`, "forbid write except"},
		{`{"action":"use","on":"Integration::gh"}`, "forbid use on Integration::gh"},
		{`{"action":"read","on":"Integration::*"}`, "forbid read on Integration::*"},
	} {
		above := madeWith(t, x, `{"forbid":[`+c.line+`]}`)
		_, raw := with(t, x.env, above, "POST", "/api/v0/keys", `{"name":"below"}`)
		var below MadeKey
		_ = json.Unmarshal([]byte(raw), &below)
		for _, maker := range []string{above, below.Key} {
			before, _ := listKeysAs(t, x.env, token)
			code, raw := x.addWith(t, maker, dailyWhole, inputs, false)
			if after, _ := listKeysAs(t, x.env, token); code != http.StatusForbidden || !strings.Contains(raw, c.says) || len(after.Keys) != len(before.Keys) || len(x.list(t)) != 0 {
				t.Errorf("%s: %d %s", c.line, code, raw)
			}
			var plan AutomationPlan
			if _, raw := x.addWith(t, maker, dailyWhole, inputs, true); json.Unmarshal([]byte(raw), &plan) != nil || plan.Valid || !strings.Contains(plan.Error, c.says) {
				t.Errorf("%s, dry: %s", c.line, raw)
			}
		}
	}
	if n := len(kindEvents(t, x.env, event.AutomationAdded)); n != 0 {
		t.Errorf("%d in the record", n)
	}
	// One that forbids what no step asks adds it.
	x.added(t, madeWith(t, x, `{"forbid":[{"action":"startTurn","on":"Agent::Scout"},{"action":"send"}]}`), dailyWhole, inputs)
}

// An agent the adder may not read is asked as the saved one it is, whatever word
// the file has for it: its turn starts when it is due, a line that forbids it is
// told at the add, and the plan alone says the word sent.
func TestAnAliasOfAnUnreadAgent(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	scout := string(agentIDOf(t, x.env, "Scout"))
	for i, word := range []string{"scout", scout} {
		name := "alias" + strconv.Itoa(i)
		file := startedBy(strings.NewReplacer("gap_scan", name, "Scout, Steward", word+", Steward", "agent: Scout", "agent: "+word).Replace(gapScan), hourly)
		var plan AutomationPlan
		blind := madeWith(t, x, `{"forbid":[{"action":"getAgent","on":"Agent::Scout"}]}`)
		_, raw := x.addWith(t, blind, file, nil, true)
		if err := json.Unmarshal([]byte(raw), &plan); err != nil || !plan.Valid || !strings.Contains(raw, "Agent::"+word) || strings.Contains(raw, "Agent::Scout") {
			t.Errorf("%s: the plan: %s", word, raw)
		}
		barred := madeWith(t, x, `{"forbid":[{"action":"getAgent","on":"Agent::Scout"},{"action":"startTurn","on":"Agent::Scout"}]}`)
		if code, raw := x.addWith(t, barred, file, nil, false); code != http.StatusForbidden || !strings.Contains(raw, "forbid startTurn on Agent::Scout") {
			t.Errorf("%s: an add that is forbidden it: %d %s", word, code, raw)
		}
		if _, raw := x.addWith(t, barred, file, nil, true); strings.Contains(raw, "Agent::Scout") || !strings.Contains(raw, `"valid":false`) {
			t.Errorf("%s: its plan: %s", word, raw)
		}
		x.added(t, blind, file, nil)
		x.goes(t, time.Hour)
		if v := x.view(t, x.nRuns(t, name, 1)[0].ID); v.State != "working" || v.Steps[0].Turn == "" {
			t.Errorf("%s: due, it is %s: %s", word, v.State, v.Error)
		}
	}
}

func stoppedCtx() context.Context {
	ctx, stop := context.WithCancel(context.Background())
	stop()
	return ctx
}

// A step whose command an input may leave out, beside what an agent's turn is sent,
// may start either, so what it asks of the key is not known: no automation that
// starts by itself is added with one. A command with nothing beside it is one.
func TestACommandThatMayBeNoneIsNotAdded(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	bundle(t, x.env, nil)
	file := func(body string) string {
		return "package: either\nkind: automation\nversion: 1\ntitle: T\ndescription: D.\ninputs: {type: object, properties: {line: {type: string}}}\nneeds: {agents: [Scout]}\non:\n  schedule: {every: 1h}\nsteps:\n  - id: gate\n    uses: call_api\n    with: {method: POST, path: /api/v0/turns, body: " + body + "}\n"
	}
	for _, beside := range []string{`agent: Scout, prompt: go`, `session: s_1, prompt: go`, `session: s_1, model: "{inputs.line}"`} {
		if code, raw := x.addWith(t, token, file(`{command: "{inputs.line}", `+beside+`}`), nil, false); code/100 == 2 || !strings.Contains(raw, "whether it starts a command or an agent") {
			t.Errorf("beside %s: %d %s", beside, code, raw)
		}
	}
	if code, raw := x.addWith(t, token, file(`{command: "{inputs.line}"}`), nil, true); code/100 != 2 || !strings.Contains(raw, "runShell") {
		t.Errorf("with nothing beside it: %d %s", code, raw)
	}
}

// A step that runs a command starts by itself as any step does: the add asks the
// line that its call asks of the same key, whatever tool or form sends it, and shows
// it in the plan. A key without it adds nothing; one with it starts the command when
// it is due, as a call of the same automation does.
func TestACommandStepStartsByItself(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	bundle(t, x.env, nil)
	file := func(name, step string) string {
		return "package: " + name + "\nkind: automation\nversion: 1\ntitle: T\ndescription: D.\ninputs: {type: object, properties: {line: {type: string, default: make gate}}}\non:\n  call: {}\n" + hourly + "\nsteps:\n  - id: gate\n    " + step + "\n"
	}
	forms := map[string]string{
		"tool":  `{uses: run_command, with: {command: make gate}}`,
		"input": `{uses: run_command, with: {command: "{inputs.line}"}}`,
		"call":  `{uses: call_api, with: {method: POST, path: /api/v0/turns, body: {command: make gate}}}`,
	}
	adder := x.adder(t)
	for name, step := range forms {
		step = strings.NewReplacer("{uses: ", "uses: ", ", with: ", "\n    with: ").Replace(strings.TrimSuffix(step, "}"))
		f := file("by_"+name, step)
		if got, want := x.lines(t, token, f, nil), `{"allow":[{"action":"runShell"},{"action":"registerOn"}]}`; got != want {
			t.Errorf("%s, a key: %s, want %s", name, got, want)
		}
		if got, want := x.lines(t, "tok_"+adder.Turn, f, nil), `{"allow":[{"action":"runCommand"},{"action":"createSession"},{"action":"registerOn"}]}`; got != want {
			t.Errorf("%s, a turn: %s, want %s", name, got, want)
		}
		without := madeWith(t, x, `{"forbid":[{"action":"runShell"}]}`)
		if code, raw := x.addWith(t, without, f, nil, false); code != http.StatusForbidden || !strings.Contains(raw, "forbid runShell") {
			t.Errorf("%s, a key without it: %d %s", name, code, raw)
		}
		x.added(t, token, f, nil)
	}
	x.goes(t, time.Hour)
	for name := range forms {
		due := x.nRuns(t, "by_"+name, 1)[0].ID
		for _, run := range []string{due, x.run(t, token, "by_"+name, `{}`)} {
			j := x.theTurn(t, run, "gate")
			if s := j.Spec; s.Harness != harness.Shell || s.AgentID != "" || s.Prompt != "make gate" || s.Scratch == "" || s.TimeLimit != DefaultCommandMinutes*60 {
				t.Errorf("%s: the command: %+v", name, s)
			}
		}
	}
}
