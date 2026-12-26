package main

// The refs role's mux, assembled the way the process assembles it.
import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/clusterauth"
	"github.com/banyan-vcs/banyan/internal/config"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/refs"
	"github.com/banyan-vcs/banyan/internal/storage"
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

// demoService is what the cluster demo's compose file says about one
// service: the command line it boots with and the probe that watches it.
type demoService struct {
	Command     []string `yaml:"command"`
	Healthcheck struct {
		Test []string `yaml:"test"`
	} `yaml:"healthcheck"`
}

// clusterDemo reads docker-compose.cluster.yml from the repo root.
func clusterDemo(t *testing.T) map[string]demoService {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "docker-compose.cluster.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var compose struct {
		Services map[string]demoService `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &compose); err != nil {
		t.Fatal(err)
	}
	if len(compose.Services) != 6 {
		t.Fatalf("services = %d, want the demo's six", len(compose.Services))
	}
	return compose.Services
}

// TestClusterDemoCommandsLoad: every service's command line in the cluster
// demo's compose file loads as this binary's configuration. The demo's refs
// and storage roles booted in the production posture without -dev; the day
// that posture asks for something they do not carry (T221 asked for the
// cluster token) only a real `docker compose up` would have shown it.
func TestClusterDemoCommandsLoad(t *testing.T) {
	for name, svc := range clusterDemo(t) {
		t.Run(name, func(t *testing.T) {
			if _, err := config.Load(svc.Command); err != nil {
				t.Fatalf("%v: %v", svc.Command, err)
			}
		})
	}
}

// imageProbePort is the port the image's own HEALTHCHECK probes. A compose
// service that listens there needs no override of its own.
func imageProbePort(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)HEALTHCHECK.*?127\.0\.0\.1:(\d+)/`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("Dockerfile: no HEALTHCHECK probing 127.0.0.1:<port>")
	}
	return string(m[1])
}

// TestClusterDemoHealthchecksFollowListen (T223): every service of the
// cluster demo is probed on the port it listens on. The image's probe is
// the all-in-one's 8080; the refs and storage roles listen on 8102 and
// 8103, and a cluster serving every request showed them "unhealthy".
func TestClusterDemoHealthchecksFollowListen(t *testing.T) {
	imagePort := imageProbePort(t)
	for name, svc := range clusterDemo(t) {
		t.Run(name, func(t *testing.T) {
			i := slices.Index(svc.Command, "-listen")
			if i < 0 || i+1 >= len(svc.Command) {
				t.Fatalf("%s: no -listen in %v", name, svc.Command)
			}
			_, listenPort, err := net.SplitHostPort(svc.Command[i+1])
			if err != nil {
				t.Fatalf("%s: -listen %q: %v", name, svc.Command[i+1], err)
			}
			probePort := imagePort
			if test := svc.Healthcheck.Test; len(test) > 0 {
				u, err := url.Parse(test[len(test)-1])
				if err != nil {
					t.Fatalf("%s: healthcheck %v: %v", name, test, err)
				}
				if _, probePort, err = net.SplitHostPort(u.Host); err != nil {
					t.Fatalf("%s: healthcheck %v: %v", name, test, err)
				}
			}
			if probePort != listenPort {
				t.Fatalf("%s listens on %s but is probed on %s: give it a healthcheck, or move -listen",
					name, listenPort, probePort)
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

// TestRoleBannersNameTheirOwnFaces (T224): the banner at / says what the
// role serves. It was one text for every role — the client-facing git and
// JSON faces — so the refs and storage roles advertised endpoints that
// answer 404 on their ports.
func TestRoleBannersNameTheirOwnFaces(t *testing.T) {
	banner := func(mux *http.ServeMux) string {
		hs := httptest.NewServer(mux)
		t.Cleanup(hs.Close)
		resp, err := http.Get(hs.URL + "/")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return string(body)
	}
	node := storenode.New("s1", t.TempDir(), "http://127.0.0.1:1", "127.0.0.1:1")
	for role, got := range map[string]string{
		"refs":    banner(refsMux(refs.NewServer(meta.NewMemoryMetaStore(), refs.Options{}))),
		"storage": banner(storageMux(node)),
	} {
		if want := "banyan " + role + " — endpoints: /internal/*, /metrics\n"; got != want {
			t.Fatalf("%s: banner = %q, want %q", role, got, want)
		}
	}

	// The client-facing roles keep theirs.
	mux := http.NewServeMux()
	root(mux)
	if got, want := banner(mux), "banyan — endpoints: /r/<repo>[/info/refs|/git-upload-pack|/git-receive-pack], /api/v1/*, /metrics\n"; got != want {
		t.Fatalf("client-facing banner = %q, want %q", got, want)
	}
}

// TestTheAllInOneSweepFollowsTheConfig (T243): the sweep the all-in-one
// role starts takes its interval, its addressing and its token from the
// config, the way the refs role's does — and the manual endpoint it mounts
// on the client-facing listener answers the token alone.
func TestTheAllInOneSweepFollowsTheConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "banyan.yaml")
	if err := os.WriteFile(path, []byte("dev: true\ninternal_token: cluster-secret\nstorage:\n  mode: hashed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load([]string{"-config", path, "-sweep-interval-sec", "120"})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	srv := localSweep(cfg, meta.NewMemoryMetaStore(), storage.NewLocalShardStore(t.TempDir()), "local-1")
	if srv.Opt.SweepInterval != 2*time.Minute {
		t.Fatalf("sweep interval = %s, want 2m", srv.Opt.SweepInterval)
	}
	if srv.Opt.AddressingMode != "hashed" {
		t.Fatalf("addressing = %q, want hashed", srv.Opt.AddressingMode)
	}
	if srv.Recon.Local == nil {
		t.Fatal("the sweep would ask a node over the wire: the warehouse is this process's own")
	}
	if got := srv.Health.Healthy(); len(got) != 1 || got[0].ID != "local-1" {
		t.Fatalf("healthy nodes = %+v, want the one local node", got)
	}

	mux := http.NewServeMux()
	srv.MountSweep(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	for _, c := range []struct {
		auth   string
		status int
	}{
		{"", http.StatusUnauthorized},
		{"Bearer wrong", http.StatusUnauthorized},
		{"Bearer cluster-secret", http.StatusOK},
	} {
		req, err := http.NewRequest(http.MethodPost, hs.URL+"/internal/sweep", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		if c.auth != "" {
			req.Header.Set("Authorization", c.auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /internal/sweep (%q): %v", c.auth, err)
		}
		resp.Body.Close()
		if resp.StatusCode != c.status {
			t.Fatalf("POST /internal/sweep (%q) = %d, want %d", c.auth, resp.StatusCode, c.status)
		}
	}
}
