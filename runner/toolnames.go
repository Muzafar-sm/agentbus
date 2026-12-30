package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/staysup/agentbus/run"
)

// errToolNames is every failure to read a turn's tool list, in fixed wording.
var errToolNames = errors.New("runner: control did not list the turn's tools")

// toolNames asks control's tool server for the names of the tools it lists for
// the attempt's turn, with the turn's own key, as the turn's agent will: the
// server is stateless, so tools/list needs nothing before it. It waits for
// control by the rule of a turn's setup (await, forSetup). An answer with no
// list in it is a failure, never an empty list.
func (at *attempt) toolNames(ctx context.Context) ([]string, error) {
	var v struct {
		Result *struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
		Error json.RawMessage `json:"error"`
	}
	ask := json.RawMessage(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)
	status := 0
	end := at.await(ctx, forSetup, func(try context.Context) verdict {
		var err error
		v.Result, v.Error = nil, nil
		status, err = callErr(try, at.r.client(), at.r.cfg.Queue+run.ToolPath, at.token, ask, &v, nil)
		return verdictOf(status, err)
	})
	if end != awaitHeard || status != http.StatusOK || v.Error != nil || v.Result == nil || v.Result.Tools == nil {
		return nil, errToolNames
	}
	names := make([]string, 0, len(v.Result.Tools))
	for _, t := range v.Result.Tools {
		names = append(names, t.Name)
	}
	return names, nil
}
