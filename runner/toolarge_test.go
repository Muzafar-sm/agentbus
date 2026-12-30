package runner

import (
	"context"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
)

// bodyLimit is a proxy before control with a body limit, as nginx's
// client_max_body_size: a body over limit bytes is answered 413 in the
// proxy's own words (no mark of control's), for good. refused counts those.
type bodyLimit struct {
	limit   int64
	next    http.Handler
	refused atomic.Int32
}

func (p *bodyLimit) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength > p.limit {
		p.refused.Add(1)
		io.Copy(io.Discard, r.Body)
		http.Error(w, "413 Request Entity Too Large", http.StatusRequestEntityTooLarge)
		return
	}
	p.next.ServeHTTP(w, r)
}

// A record too big for a proxy's body limit in one batch goes in batches
// half the size, down to what the proxy lets through, and control gets every
// event of it. The size that went through is kept: the next batches go at
// it, with no more refusals. (Before: the proxy's 413 was no answer for
// good, and the record never left the outbox.)
func TestRecordBatchesHalveUnderAProxysLimit(t *testing.T) {
	control := &fakeControl{events: map[string]bool{}}
	proxy := &bodyLimit{limit: 64 << 10, next: control}
	r, at := endWorld(t, proxy)
	fill := strings.Repeat("x", 20<<10)
	for i := range 20 { // 400 KiB, in one batch of MaxRecordBatch
		recordOf(t, r, "n"+strconv.Itoa(i), fill)
	}
	if took, _ := at.forward(context.Background(), "s1", false); !took {
		t.Fatal("control did not take the record")
	}
	control.mu.Lock()
	n := len(control.events)
	control.mu.Unlock()
	if n != 22 { // the run's start and end, and the 20
		t.Fatalf("control holds %d events of the turn, want 22", n)
	}
	if c := r.batchCap(); c > 64<<10 {
		t.Fatalf("batches hold up to %d bytes after the proxy's 413s, want at most 64 KiB", c)
	}
	refused := proxy.refused.Load()
	for i := range 20 {
		recordOf(t, r, "again"+strconv.Itoa(i), fill)
	}
	if took, _ := at.forward(context.Background(), "s1", false); !took {
		t.Fatal("control did not take the rest of the record")
	}
	if n := proxy.refused.Load(); n != refused {
		t.Fatalf("the proxy refused %d more batches once the size was known", n-refused)
	}
}

// An event whose one part is too big for the proxy (a limit under one part
// of jobs.PartSize, in base64) is not sent for ever in a loop, and not given
// up: the forward ends without control's answer, the event stays in the
// runner's store and its attempt in the outbox. A part is the smallest
// thing a record batch holds; every event bigger than the proxy's limit and
// at least one part goes in parts (TestAnEventTooBigForTheProxyGoesInParts).
func TestAPartTooBigForTheProxyStays(t *testing.T) {
	control := newPieceControl()
	proxy := &bodyLimit{limit: 64 << 10, next: control}
	r, at := endWorld(t, proxy)
	recordOf(t, r, "big", strings.Repeat("x", 300<<10))
	took, answered := at.forward(context.Background(), "s1", false)
	if took || answered {
		t.Fatalf("the forward said took=%v answered=%v, want neither", took, answered)
	}
	if n := proxy.refused.Load(); n > 32 {
		t.Fatalf("the proxy refused %d batches: the halving does not end", n)
	}
	if d, _ := os.ReadDir(r.cfg.Outbox); len(d) != 1 {
		t.Fatalf("%d attempts in the outbox, want the turn's", len(d))
	}
}

// recordOf adds an event of turn t_1 to r's record, with fill in it.
func recordOf(t *testing.T, r *Runner, id, fill string) {
	t.Helper()
	e := event.Event{ID: id, Kind: event.ModelResponded, Time: time.Now().UTC(), Session: "s1", Turn: "t_1", Error: fill}
	if _, _, err := r.cfg.Store.Append(e); err != nil {
		t.Fatal(err)
	}
}
