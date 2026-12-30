package api

import (
	"net/http/httptest"
	"testing"

	"github.com/staysup/agentbus/jobs"
)

// Each runner protocol route takes the body it needs: a finish with a long reply is more than the API's own 64 KiB. A client
// route keeps the API's own limit.
func TestBodyLimits(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		method, path string
		want         int64
	}{
		{"POST", "/api/v0/runner/register", jobs.MaxBody},
		{"POST", "/api/v0/runner/attempts/t_1/finish", jobs.MaxBody},
		{"POST", "/api/v0/runner/attempts/t_1/record", jobs.MaxBody},
		{"POST", "/api/v0/turns", MaxRunBody},
		{"POST", "/api/v0/ons", MaxRunBody}, // a timer carries a prompt
		{"PATCH", "/api/v0/sessions/s1", MaxBody},
	} {
		if got := bodyLimit(httptest.NewRequest(c.method, c.path, nil)); got != c.want {
			t.Errorf("%s %s: %d, want %d", c.method, c.path, got, c.want)
		}
	}
	if jobs.MaxBody <= MaxBody {
		t.Fatal("the runner protocol's body is no bigger than the API's")
	}
}
