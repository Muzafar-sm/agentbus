package runner

// The calls of an integration's local server that the turn's agent made
// (jobs/localcall.go): the runner makes each on its own loopback and sends the
// answer. It decides nothing: control decided and recorded the call before a
// heartbeat named it.

import (
	"context"
	"net/http"
	"strconv"

	"github.com/staysup/agentbus/integration"
	"github.com/staysup/agentbus/jobs"
)

// localRuns are the local calls of one attempt that this runner has started and
// control still named at the last heartbeat, each with what ends it. Only the
// heartbeat loop uses it.
type localRuns map[string]context.CancelFunc

// heard starts each call a heartbeat's answer names that is not started yet, and
// ends each it names no more: nobody waits for that one. A call that ended stays
// here until control names it no more, so none is made twice.
func (l localRuns) heard(ctx context.Context, at *attempt, ids []string) {
	named := map[string]bool{}
	for _, id := range ids {
		named[id] = true
		if l[id] != nil {
			continue
		}
		run, end := context.WithCancel(ctx)
		l[id] = end
		go at.localCall(run, id)
	}
	for id, end := range l {
		if !named[id] {
			end()
			delete(l, id)
		}
	}
}

// end ends every call: the attempt is over here.
func (l localRuns) end() {
	for _, end := range l {
		end()
	}
}

// localCall reads the call id from control, makes it, and sends the answer. It
// reads it again before each request to the server, so one whose turn was stopped
// goes no further. A
// step that does not get through while control answers the runner's other calls
// (await) ends the call with that, so the agent never waits for nothing.
func (at *attempt) localCall(ctx context.Context, id string) {
	var call integration.LocalCall
	op := "calls/" + id
	read := func(into *integration.LocalCall) (end awaitEnd, status int) {
		end = at.await(ctx, forSetup, func(try context.Context) verdict {
			var err error
			status, err = callErr(try, at.r.client(), at.path(op)+"?number="+strconv.Itoa(at.a.Number), at.r.token, nil, into, nil)
			return verdictOf(status, err)
		})
		return end, status
	}
	end, status := read(&call)
	if end == awaitHeard && status != http.StatusOK {
		return // nobody waits for it any more
	}
	ans := integration.LocalAnswer{Failed: integration.LocalNotDelivered}
	if end == awaitHeard {
		call.Live = func() string {
			if end, status := read(&integration.LocalCall{}); end != awaitHeard || status != http.StatusOK {
				return "control did not say that this call may go on"
			}
			return ""
		}
		ans = integration.RunLocal(ctx, at.r.cfg.Version, call)
		at.r.cfg.Logf("integration.local_call name=%s tool=%s status=%d bytes=%d failed=%s job=%s", call.Integration, call.Tool, ans.Status, ans.Bytes, ans.Failed, at.job.ID)
	}
	send := func() awaitEnd {
		return at.await(ctx, forSetup, func(try context.Context) verdict {
			return verdictOf(callErr(try, at.r.client(), at.path(op), at.r.token, jobs.LocalAnswered{Number: at.a.Number, Answer: ans}, nil, nil))
		})
	}
	if e := send(); e == awaitUnreached || e == awaitUnusable {
		// Such as a proxy that takes no body of this size: the short answer.
		ans = integration.LocalAnswer{Status: ans.Status, Bytes: ans.Bytes, Failed: integration.LocalNotDelivered}
		send()
	}
}
