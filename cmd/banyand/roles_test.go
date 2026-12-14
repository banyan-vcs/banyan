package main

// The refs role's mux, assembled the way the process assembles it.
import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/clusterauth"
	"github.com/banyan-vcs/banyan/internal/config"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/refs"
	"github.com/banyan-vcs/banyan/internal/storenode"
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

// TestClusterDemoCommandsLoad: every service's command line in the cluster
// demo's compose file loads as this binary's configuration. The demo's refs
// and storage roles booted in the production posture without -dev; the day
// that posture asks for something they do not carry (T221 asked for the
// cluster token) only a real `docker compose up` would have shown it.
func TestClusterDemoCommandsLoad(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "docker-compose.cluster.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var compose struct {
		Services map[string]struct {
			Command []string `yaml:"command"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &compose); err != nil {
		t.Fatal(err)
	}
	if len(compose.Services) != 6 {
		t.Fatalf("services = %d, want the demo's six", len(compose.Services))
	}
	for name, svc := range compose.Services {
		t.Run(name, func(t *testing.T) {
			if _, err := config.Load(svc.Command); err != nil {
				t.Fatalf("%v: %v", svc.Command, err)
			}
		})
	}
}

// TestClusterRolesAskForTheToken (T221): with a token configured, each
// cluster role's mux — assembled the way the process assembles it —
// answers its internal surface to the token alone and keeps the root
// handlers for everyone. The gate covers the whole prefix: a path the role
// does not have is refused the same way as one it does.
func TestClusterRolesAskForTheToken(t *testing.T) {
	const token = "cluster-secret"
	srv := refs.NewServer(meta.NewMemoryMetaStore(), refs.Options{InternalToken: token})
	node := storenode.New("s1", t.TempDir(), "http://127.0.0.1:1", "127.0.0.1:1")
	node.Token = clusterauth.Token(token)

	get := func(url, auth string) (int, string) {
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", url, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, string(body)
	}

	for _, role := range []struct {
		name string
		mux  *http.ServeMux
		path string // one internal path of this role
	}{
		{"refs", refsMux(srv), "/internal/meta/list-repos"},
		{"storage", storageMux(node), "/internal/status"},
	} {
		t.Run(role.name, func(t *testing.T) {
			hs := httptest.NewServer(role.mux)
			t.Cleanup(hs.Close)
			for _, path := range []string{role.path, "/internal/not-an-endpoint"} {
				for _, auth := range []string{"", "Bearer wrong"} {
					status, body := get(hs.URL+path, auth)
					if status != http.StatusUnauthorized || !strings.Contains(body, "internal_token") {
						t.Fatalf("GET %s with %q: %d %q", path, auth, status, body)
					}
				}
			}
			if status, _ := get(hs.URL+role.path, "Bearer "+token); status != http.StatusOK {
				t.Fatalf("GET %s with the token: %d, want 200", role.path, status)
			}
			// The root handlers are every scraper's, token or not.
			for _, path := range []string{"/metrics", "/"} {
				if status, _ := get(hs.URL+path, ""); status != http.StatusOK {
					t.Fatalf("GET %s without the token: %d, want 200", path, status)
				}
			}
		})
	}
}
