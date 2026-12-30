package integration

// An integration with a local server: one whose MCP endpoint is http on
// loopback, such as a browser the person installed on the machine where the
// turn runs. Control never calls it: loopback there is another machine's.
// Control decides the call and records it, as every call, and hands it to the
// runner of the turn that asked (Edge.Local, jobs/localcall.go), which makes it
// here (RunLocal), on its own loopback, and sends the answer back.
//
// The runner decides nothing. It calls the one address control names, checks
// again that it is http on loopback, dials the loopback address itself, looks no
// name up, uses no proxy, and follows no redirect. A turn chooses a tool and its
// arguments, never the address: that is the package's.
//
// A local server takes no secret (Check): none is ever sent to a runner.

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/staysup/agentbus/redact"
)

// LocalCall is one call of a local server, as control hands it to a runner.
type LocalCall struct {
	Integration string            `json:"integration" doc:"The integration's name, for the runner's log."`
	Endpoint    string            `json:"endpoint" doc:"The server's address, from the integration's package: http on loopback. The runner refuses any other."`
	Headers     map[string]string `json:"headers,omitempty" doc:"The package's fixed headers. Never a credential."`
	Tool        string            `json:"tool,omitempty" doc:"The tool to call, by its name at the server. Absent: read the server's tools."`
	Args        map[string]any    `json:"args,omitempty" doc:"The tool's arguments."`
	// Live is asked at each read of the call from control, and the runner reads it
	// again before each request (RunLocal).
	Live Live `json:"-"`
}

// LocalAnswer is what came of a LocalCall, as the runner sends it back.
type LocalAnswer struct {
	Text    string          `json:"text,omitempty" doc:"The tool's answer, as text."`
	IsError bool            `json:"is_error,omitempty" doc:"The tool answered with an error."`
	Tools   json.RawMessage `json:"tools,omitempty" doc:"For a read of its tools: the tools the server listed, as MCP writes them, each with its name, description, input schema and hints."`
	Refused []string        `json:"refused,omitempty" doc:"The names of the tools whose description or input schema holds a credential the runner knows. Its entry in tools has neither."`
	Status  int             `json:"status,omitempty" doc:"The HTTP status of the server's last answer."`
	Bytes   int64           `json:"bytes,omitempty" doc:"The bytes the server sent."`
	Failed  string          `json:"failed,omitempty" doc:"Why there is no answer: no_answer, refused, too_large, unreadable, ended, not_local or not_delivered. Control words it."`
}

// Why a local call has no answer (LocalAnswer.Failed). A runner sends one of
// these words, never text of its own: control says it in fixed words.
const (
	LocalNoAnswer     = "no_answer"     // nothing answered at the address
	LocalRefused      = "refused"       // the server answered 401 or 403
	LocalTooLarge     = "too_large"     // the answer is over MaxMCPAnswer
	LocalUnreadable   = "unreadable"    // not an MCP server's answer, a redirect too
	LocalEnded        = "ended"         // the call was given up before an answer
	LocalNotLocal     = "not_local"     // the address is not http on loopback
	LocalNotDelivered = "not_delivered" // the call or its answer did not get through between the runner and control
)

// localWhy is failed as the turn and the record read it: where the call went,
// and on which runner.
func localWhy(failed, endpoint, runner string) string {
	at := endpoint + " on the runner " + runner
	switch failed {
	case LocalNoAnswer:
		return "nothing answered at " + at + ", where this turn runs: start the service there, or run the agent on a machine that has it"
	case LocalRefused:
		return "the service at " + at + " refused the call"
	case LocalTooLarge:
		return "the answer of " + at + " is larger than AgentBus takes (4 MiB)"
	case LocalEnded:
		return "the call to " + at + " was ended before it answered"
	case LocalNotLocal:
		return "the runner " + runner + " did not call " + endpoint + ": it is not an address of its own machine"
	case LocalNotDelivered:
		return "the call to " + at + " did not get through between the runner and AgentBus; it may have been made"
	}
	return "the service at " + at + " answered in a way AgentBus does not read"
}

// Local says r's server runs on a runner's machine: its endpoint is http on
// loopback.
func (r Record) Local() bool { return r.MCP != nil && localAddress(r.MCP.Endpoint) }

// localAddress says endpoint is http on loopback.
func localAddress(endpoint string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && u.Scheme == "http" && loopback(u.Hostname())
}

// noTurn is a call of a local server that no turn makes.
const noTurn = "its server is on a runner's machine, and only a turn runs on one"

// callLocal hands call to the runner of the turn (Edge.Local).
func (e *Edge) callLocal(ctx context.Context, rec Record, tool string, args map[string]any) (LocalAnswer, error) {
	if e.Local == nil {
		return LocalAnswer{}, &Refused{Why: noTurn, NotSent: true}
	}
	if why := e.Live.Refusal(false); why != "" {
		return LocalAnswer{}, &Refused{Why: why, NotSent: true, Ended: true}
	}
	ans, runner, err := e.Local(ctx, LocalCall{Integration: rec.Name, Endpoint: rec.MCP.Endpoint, Headers: rec.MCP.Headers, Tool: tool, Args: args, Live: e.Live})
	if err != nil {
		return LocalAnswer{}, err
	}
	// The limit is control's own too, whatever the runner sent.
	size := len(ans.Text) + len(ans.Tools)
	for _, name := range ans.Refused {
		size += len(name) + len(`"",`) // as JSON holds it, so an empty one counts
	}
	if ans.Failed == "" && size > MaxMCPAnswer {
		ans.Failed = LocalTooLarge
	}
	if ans.Failed != "" {
		return LocalAnswer{Status: ans.Status, Bytes: ans.Bytes}, &Refused{Why: localWhy(ans.Failed, rec.MCP.Endpoint, runner)}
	}
	return ans, nil
}

// localTools reads the tools of rec's local server through the turn's runner.
func (e *Edge) localTools(ctx context.Context, rec Record) (Listed, error) {
	ans, err := e.callLocal(ctx, rec, "", nil)
	l := Listed{Status: ans.Status, Bytes: ans.Bytes}
	if err != nil {
		return l, err
	}
	var tools []*mcp.Tool
	if json.Unmarshal(ans.Tools, &tools) != nil {
		return l, &Refused{Why: unreadable}
	}
	listed := map[string]*mcp.Tool{}
	for _, t := range tools {
		if t != nil {
			listed[t.Name] = t
		}
	}
	return fill(rec, listed, ans.Refused, l), nil
}

// localList is what a runner sends control of the tools its local server
// listed: of each, only what control reads (fill). Control does not know this
// machine's credentials, so the check a remote server's tools get on control
// (heldIn) is made here: a tool that holds one goes with its name and hints
// alone, and refused names it. One whose name holds one, or looks like one, is
// left out, as control leaves it out of the record (unoffered).
func localList(listed []*mcp.Tool) (tools []*mcp.Tool, refused []string) {
	tools = []*mcp.Tool{}
	for _, t := range listed {
		if redact.String(t.Name) != t.Name { // Known too
			continue
		}
		out := &mcp.Tool{Name: t.Name}
		if a := t.Annotations; a != nil {
			out.Annotations = &mcp.ToolAnnotations{ReadOnlyHint: a.ReadOnlyHint, DestructiveHint: a.DestructiveHint, IdempotentHint: a.IdempotentHint, OpenWorldHint: a.OpenWorldHint}
		}
		if schema, held := heldIn(t); held {
			refused = append(refused, t.Name)
		} else {
			out.Description, out.InputSchema = redact.String(t.Description), json.RawMessage(schema)
		}
		tools = append(tools, out)
	}
	return tools, refused
}

// RunLocal makes call on this machine's loopback: a runner's part. version names
// AgentBus in the User-Agent. ctx's end is the end of all of the call, its
// session's end with it (carrier.ends): nothing is sent after it. call.Live is how
// the runner asks control before each request.
func RunLocal(ctx context.Context, version string, call LocalCall) LocalAnswer {
	u, err := url.Parse(call.Endpoint)
	if err != nil || !localAddress(call.Endpoint) {
		return LocalAnswer{Failed: LocalNotLocal}
	}
	via := &localVia{url: *u, t: &http.Transport{DialContext: dialLoopback}}
	defer via.t.CloseIdleConnections()
	c := &carrier{edge: &Edge{Version: version, Live: call.Live}, open: true, local: via, host: u.Host, headers: call.Headers, limit: MaxMCPAnswer, ends: ctx}
	ended := func(a LocalAnswer, err error) LocalAnswer {
		c.mu.Lock()
		defer c.mu.Unlock()
		a.Status, a.Bytes = c.status, c.bytes
		if err != nil {
			a.Failed = c.localFailure(ctx, err)
		}
		return a
	}
	s, err := c.edge.session(ctx, Record{MCP: &MCP{Endpoint: call.Endpoint}}, c)
	if err != nil {
		return ended(LocalAnswer{}, err)
	}
	defer s.Close()
	if call.Tool == "" {
		var listed []*mcp.Tool
		for t, err := range s.Tools(ctx, nil) {
			if err != nil {
				return ended(LocalAnswer{}, err)
			}
			listed = append(listed, t)
		}
		tools, refused := localList(listed)
		b, err := json.Marshal(tools)
		if err != nil {
			return ended(LocalAnswer{Failed: LocalUnreadable}, nil)
		}
		return ended(LocalAnswer{Tools: b, Refused: refused}, nil)
	}
	args := call.Args
	if args == nil {
		args = map[string]any{}
	}
	res, err := s.CallTool(ctx, &mcp.CallToolParams{Name: call.Tool, Arguments: args})
	if err != nil {
		return ended(LocalAnswer{}, err)
	}
	return ended(LocalAnswer{Text: redact.Text(resultText(res)), IsError: res.IsError}, nil)
}

// localFailure is why a local call failed, from what the carrier saw. c.mu is held.
func (c *carrier) localFailure(ctx context.Context, err error) string {
	switch {
	case c.why != "":
		return LocalNotDelivered // control did not say that it may go on
	case refusedBy(c.answered) != "":
		return LocalRefused
	case errors.Is(err, errTooLarge) || c.bytes > c.limit:
		return LocalTooLarge
	case ctx.Err() != nil:
		return LocalEnded
	case c.answered == 0:
		return LocalNoAnswer
	}
	return LocalUnreadable
}

// errElsewhere refuses a request to any address but the call's own.
var errElsewhere = errors.New("integration: not the local server's address, nothing sent")

// localVia sends requests to one address, url, and no other: not another port,
// and not another path.
type localVia struct {
	url url.URL
	t   *http.Transport // no Proxy: loopback is reached directly
}

func (v *localVia) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Scheme != v.url.Scheme || r.URL.Host != v.url.Host || r.URL.Path != v.url.Path || r.URL.RawQuery != "" {
		return nil, errElsewhere
	}
	return v.t.RoundTrip(r)
}

// dialLoopback connects to a port of this machine's loopback. It looks no name
// up: localhost is 127.0.0.1, then ::1, whatever this machine's resolver says.
func dialLoopback(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || !loopback(host) {
		return nil, errElsewhere
	}
	hosts := []string{host}
	if host == "localhost" {
		hosts = []string{"127.0.0.1", "::1"}
	}
	var d net.Dialer
	for _, h := range hosts {
		var c net.Conn
		if c, err = d.DialContext(ctx, network, net.JoinHostPort(h, port)); err == nil {
			return c, nil
		}
	}
	return nil, err
}
