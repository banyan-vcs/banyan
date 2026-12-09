package main

// The refs role's mux, assembled the way the process assembles it.
import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/refs"
)

// TestRefsRoleMuxAssembles (T210): the refs role's mux carries the internal
// RPC surface and the root handlers on the one ServeMux, and both sides
// answer. They had each registered /metrics — a panic at startup, and only
// for the real process: every harness builds its own mux, so no test saw
// the refs role fail to boot.
func TestRefsRoleMuxAssembles(t *testing.T) {
	srv := refs.NewServer(meta.NewMemoryMetaStore(), refs.Options{})
	srv.Policy = &auth.StaticPolicy{Admins: []string{"admin"}}

	mux := refsMux(srv) // a pattern registered twice panics here
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)

	get := func(path string) (int, string, string) {
		resp, err := http.Get(hs.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("GET %s: read body: %v", path, err)
		}
		return resp.StatusCode, resp.Header.Get("Content-Type"), string(body)
	}

	// Telemetry: the root handler serves it once, for this role too, and
	// the reconciler's own numbers are in it.
	status, ctype, body := get("/metrics")
	if status != http.StatusOK || !strings.HasPrefix(ctype, "text/plain; version=0.0.4") {
		t.Fatalf("/metrics: %d %q", status, ctype)
	}
	if !strings.Contains(body, "banyan_reconciler_under_replicated") {
		t.Fatalf("/metrics carries no reconciler gauge:\n%s", body)
	}

	// The root banner names the endpoint.
	if status, _, body = get("/"); status != http.StatusOK || !strings.Contains(body, "/metrics") {
		t.Fatalf("/: %d %q", status, body)
	}

	// The internal surface: the health table, the meta RPC, and the policy
	// snapshot a gateway syncs from.
	if status, _, body = get("/internal/health/nodes"); status != http.StatusOK || !strings.HasPrefix(strings.TrimSpace(body), "{") {
		t.Fatalf("/internal/health/nodes: %d %q", status, body)
	}
	_, _, body = get("/internal/meta/list-repos")
	if !strings.Contains(body, `"repos":[]`) {
		t.Fatalf("/internal/meta/list-repos: %q", body)
	}
	if status, _, body = get("/internal/authz/policy"); status != http.StatusOK || !strings.Contains(body, `"Admins":["admin"]`) {
		t.Fatalf("/internal/authz/policy: %d %q", status, body)
	}
}
