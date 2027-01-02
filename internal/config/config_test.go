package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeYAML(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "banyan.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDefaultsWhenNoArgs(t *testing.T) {
	cfg, err := Load([]string{"-dev"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":8080" || cfg.Root != "./data" || cfg.MetaBackend != "mem" {
		t.Fatalf("defaults = %+v", cfg)
	}
}

func TestYAMLOverridesDefaults(t *testing.T) {
	path := writeYAML(t, "dev: true\nlisten: 127.0.0.1:9000\nroot: /srv/shards\nmeta: sqlite\ndb: /srv/meta.db\ninit_repo: demo\n")
	cfg, err := Load([]string{"-config", path})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:9000" || cfg.Root != "/srv/shards" ||
		cfg.MetaBackend != "sqlite" || cfg.DBPath != "/srv/meta.db" || cfg.InitRepo != "demo" {
		t.Fatalf("yaml config = %+v", cfg)
	}
}

func TestExplicitFlagBeatsYAML(t *testing.T) {
	path := writeYAML(t, "dev: true\nlisten: 127.0.0.1:9000\nmeta: sqlite\ndb: /srv/meta.db\n")
	cfg, err := Load([]string{"-config", path, "-listen", ":9999", "-meta", "mem"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != ":9999" || cfg.MetaBackend != "mem" {
		t.Fatalf("flag precedence = %+v", cfg)
	}
	// -meta flipped to mem: the file's db value stays inert but is kept as-is.
	if cfg.DBPath != "/srv/meta.db" {
		t.Fatalf("untouched file values must persist: %+v", cfg)
	}
}

func TestUnsetFlagKeepsYAMLValue(t *testing.T) {
	path := writeYAML(t, "dev: true\nlisten: 127.0.0.1:9000\n")
	cfg, err := Load([]string{"-config", path, "-root", "/x"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:9000" || cfg.Root != "/x" {
		t.Fatalf("mixed precedence = %+v", cfg)
	}
}

func TestSQLiteDBDefaultsUnderRoot(t *testing.T) {
	cfg, err := Load([]string{"-dev", "-meta", "sqlite", "-root", "/srv/data"})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join("/srv/data", "banyan.db"); cfg.DBPath != want {
		t.Fatalf("db default = %q, want %q", cfg.DBPath, want)
	}
}

func TestStrictUnknownKeyFails(t *testing.T) {
	path := writeYAML(t, "dev: true\nlisten: :9000\nlisen: :1\n") // typo must not pass silently
	if _, err := Load([]string{"-config", path}); err == nil || !strings.Contains(err.Error(), "lisen") {
		t.Fatalf("unknown key = %v, want a loud error naming it", err)
	}
}

// TestRetiredProtectedBranches (T169, docs/design/branch-protection.md §7):
// the deployment-level list protects nothing any more. A config that still
// lists branches is refused with the rule command named; an empty list and
// an absent key both load.
func TestRetiredProtectedBranches(t *testing.T) {
	users := "dev: true\nauth:\n  users:\n    alice: demo\n"
	_, err := Load([]string{"-config", writeYAML(t, users+"  protected_branches: [main]\n")})
	if err == nil || !strings.Contains(err.Error(), "auth.protected_branches is retired") || !strings.Contains(err.Error(), "banyan branch rule set") {
		t.Fatalf("a listed branch must be refused with the rule command named, got %v", err)
	}
	if _, err := Load([]string{"-config", writeYAML(t, users+"  protected_branches: []\n")}); err != nil {
		t.Fatalf("an empty list loads: %v", err)
	}
	cfg, err := Load([]string{"-config", writeYAML(t, users)})
	if err != nil || len(cfg.Auth.ProtectedBranches) != 0 {
		t.Fatalf("an absent key loads: %v", err)
	}
}

func TestMissingConfigFileFails(t *testing.T) {
	if _, err := Load([]string{"-config", filepath.Join(t.TempDir(), "nope.yaml")}); err == nil {
		t.Fatal("missing config file must fail")
	}
}

func TestInvalidMetaFails(t *testing.T) {
	if _, err := Load([]string{"-meta", "bolt"}); err == nil {
		t.Fatal("invalid meta backend must fail")
	}
	path := writeYAML(t, "dev: true\nmeta: rocks\n")
	if _, err := Load([]string{"-config", path}); err == nil {
		t.Fatal("invalid meta in file must fail")
	}
}

// The fleet sweep's interval (docs/storage/ha.md §8.7): hourly by default,
// off with 0, and refused when negative or under a minute — each pass lists
// every node's keys and packs, so a wrong unit must not pass silently.
func TestSweepInterval(t *testing.T) {
	cfg, err := Load([]string{"-dev"})
	if err != nil || cfg.SweepSec != 3600 {
		t.Fatalf("default sweep interval = %d (%v), want 3600", cfg.SweepSec, err)
	}
	path := writeYAML(t, "dev: true\nsweep_interval_sec: 0\n")
	if cfg, err = Load([]string{"-config", path}); err != nil || cfg.SweepSec != 0 {
		t.Fatalf("0 keeps the sweep manual: %d %v", cfg.SweepSec, err)
	}
	if cfg, err = Load([]string{"-config", path, "-sweep-interval-sec", "600"}); err != nil || cfg.SweepSec != 600 {
		t.Fatalf("flag beats the file: %d %v", cfg.SweepSec, err)
	}
	for _, bad := range []string{"-1", "30"} {
		if _, err = Load([]string{"-dev", "-sweep-interval-sec", bad}); err == nil || !strings.Contains(err.Error(), "sweep_interval_sec") {
			t.Fatalf("sweep interval %s must be refused by name, got %v", bad, err)
		}
	}
	path = writeYAML(t, "dev: true\nsweep_interval_sec: 45\n")
	if _, err = Load([]string{"-config", path}); err == nil || !strings.Contains(err.Error(), "sweep_interval_sec") {
		t.Fatalf("a too-short interval in the file must be refused by name, got %v", err)
	}
}

func TestDebugSection(t *testing.T) {
	path := writeYAML(t, "dev: true\ndebug:\n  pprof_addr: 127.0.0.1:6060\n  mutex_profile_fraction: 1\n  block_profile_rate_ns: 10000\n")
	cfg, err := Load([]string{"-config", path})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Debug.PprofAddr != "127.0.0.1:6060" || cfg.Debug.MutexProfileFraction != 1 || cfg.Debug.BlockProfileRateNs != 10000 {
		t.Fatalf("debug section = %+v", cfg.Debug)
	}
	if !strings.Contains(cfg.Describe(), "debug_pprof=\"127.0.0.1:6060\"") {
		t.Fatalf("Describe must surface the ops plane: %s", cfg.Describe())
	}
}

func TestDebugRatesRequireAddr(t *testing.T) {
	path := writeYAML(t, "dev: true\ndebug:\n  mutex_profile_fraction: 1\n")
	if _, err := Load([]string{"-config", path}); err == nil || !strings.Contains(err.Error(), "require debug.pprof_addr") {
		t.Fatalf("rates without pprof_addr = %v, want a loud error", err)
	}
}

// TestProductionRequiresAuth pins the secure-by-default posture: the
// client-facing roles refuse to start unauthenticated, the gitaly frontend
// refuses an empty token, the cluster roles refuse to start without the
// token their /internal/* surfaces are asked for (T221), dev mode is the
// explicit opt-out, and the cluster-internal roles (refs/storage) are not
// client-facing. Since the account table (docs/gateway/authorization.md
// §2a), a DURABLE meta (sqlite/mysql/postgres — what production defaults
// all-in-one to) counts as the user source: the process boots
// authenticated on the bootstrapped administrator. mem never does — its
// accounts would vanish with the process.
func TestProductionRequiresAuth(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{"plain-allin-one", "listen: 127.0.0.1:8100\n", ""},
		{"mem-allin-one", "listen: 127.0.0.1:8100\nmeta: mem\n", "dev-only"},
		{"gateway-no-auth", "role: gateway\nrefs_addr: 127.0.0.1:8200\n", "requires authentication"},
		{"gitaly-no-token", "gitaly:\n  listen: 127.0.0.1:8300\nauth:\n  users:\n    ops: pw\n", "gitaly.token"},
		{"dev-optout", "dev: true\n", ""},
		{"dev-gitaly-no-token", "dev: true\ngitaly:\n  listen: 127.0.0.1:8300\n", ""},
		{"auth-users-ok", "auth:\n  users:\n    ops: pw\n", ""},
		// The cluster roles serve or dial the /internal/* surfaces: each
		// needs the shared token, and each boots with one. The all-in-one
		// holds no such surface and, like every cluster key, ignores it.
		{"refs-no-token", "role: refs\n", "internal_token"},
		{"storage-no-token", "role: storage\nrefs_addr: 127.0.0.1:8200\nnode_id: s1\n", "internal_token"},
		{"refs-with-token-ok", "role: refs\ninternal_token: cluster-secret\n", ""},
		{"storage-with-token-ok", "role: storage\nrefs_addr: 127.0.0.1:8200\nnode_id: s1\ninternal_token: cluster-secret\n", ""},
		{"dev-refs-no-token-ok", "dev: true\nrole: refs\n", ""},
		{"token-on-allinone-ok", "auth:\n  users:\n    ops: pw\ninternal_token: cluster-secret\n", ""},
		{"token-padded-refused", "role: refs\ninternal_token: \" cluster-secret\"\n", "whitespace"},
		// The gateway's remote policy is an authentication source of its
		// own (T211): the documented cluster gateway — auth.remote and
		// nothing else — boots in the production posture. The check used to
		// leave it out, so that gateway was refused and the way around was
		// -dev, an unauthenticated frontend.
		{"gateway-remote-ok", "role: gateway\nrefs_addr: 127.0.0.1:8200\nauth:\n  remote: true\ninternal_token: cluster-secret\n", ""},
		{"gateway-remote-no-token", "role: gateway\nrefs_addr: 127.0.0.1:8200\nauth:\n  remote: true\n", "internal_token"},
		// Only the gateway wires auth.remote; elsewhere the key is refused
		// rather than ignored, in dev mode too.
		{"remote-on-allin-one-refused", "auth:\n  remote: true\n", "auth.remote is the gateway role's mode"},
		{"remote-on-refs-refused", "role: refs\nmeta: sqlite\nauth:\n  remote: true\n", "auth.remote is the gateway role's mode"},
		{"dev-remote-refused", "dev: true\nauth:\n  remote: true\n", "auth.remote is the gateway role's mode"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load([]string{"-config", writeYAML(t, tc.yaml), "-root", t.TempDir(), "-db", filepath.Join(t.TempDir(), "b.db")})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("want ok, got %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("want error containing %q, got config %+v", tc.wantErr, cfg)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not contain %q", err, tc.wantErr)
			}
		})
	}
}

// TestMetaPostureDefaults pins the metadata-backend posture: production
// defaults the metadata-owning roles (all-in-one, refs) to postgres and
// rejects in-memory mem; dev keeps mem; gateway/storage never own metadata
// and stay on mem regardless; explicit sqlite survives in production as
// the single-node choice; a missing DSN for the database backends is an
// error that teaches the DSN shape.
func TestMetaPostureDefaults(t *testing.T) {
	cases := []struct {
		name    string
		yaml    string
		args    []string
		want    string
		wantErr string
	}{
		{name: "dev-defaults-mem", yaml: "dev: true\n", want: "mem"},
		{name: "prod-allin-one-defaults-postgres", yaml: "auth:\n  users:\n    ops: pw\n",
			args: []string{"-db", "postgres://u:p@h:5432/b?sslmode=disable"}, want: "postgres"},
		{name: "prod-refs-defaults-postgres", yaml: "role: refs\ninternal_token: cluster-secret\n",
			args: []string{"-db", "postgres://u:p@h:5432/b?sslmode=disable"}, want: "postgres"},
		{name: "prod-storage-stays-mem", yaml: "role: storage\nrefs_addr: 127.0.0.1:8200\nnode_id: s1\ninternal_token: cluster-secret\n", want: "mem"},
		{name: "prod-gateway-stays-mem", yaml: "role: gateway\nrefs_addr: 127.0.0.1:8200\nauth:\n  users:\n    ops: pw\ninternal_token: cluster-secret\n", want: "mem"},
		{name: "prod-explicit-sqlite-ok", yaml: "auth:\n  users:\n    ops: pw\nmeta: sqlite\n", want: "sqlite"},
		{name: "prod-explicit-mysql-ok", yaml: "auth:\n  users:\n    ops: pw\nmeta: mysql\n",
			args: []string{"-db", "u:p@tcp(h:3306)/b"}, want: "mysql"},
		{name: "prod-mem-rejected", yaml: "auth:\n  users:\n    ops: pw\nmeta: mem\n", wantErr: "dev-only"},
		{name: "prod-postgres-no-dsn", yaml: "auth:\n  users:\n    ops: pw\n", wantErr: `e.g. "postgres://`},
		{name: "prod-mysql-no-dsn", yaml: "auth:\n  users:\n    ops: pw\nmeta: mysql\n", wantErr: `e.g. "user:pass@tcp`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"-config", writeYAML(t, tc.yaml), "-root", t.TempDir()}, tc.args...)
			cfg, err := Load(args)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("want error containing %q, got config %+v", tc.wantErr, cfg)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %q does not contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("want ok, got %v", err)
			}
			if cfg.MetaBackend != tc.want {
				t.Fatalf("meta backend = %q, want %q", cfg.MetaBackend, tc.want)
			}
		})
	}
}

func TestOAuthProviderList(t *testing.T) {
	path := writeYAML(t, `dev: true
auth:
  oauth:
    - id: github
      kind: github
    - kind: gitlab
      url: "https://gitlab.example.com/"
      admins: [ops]
`)
	cfg, err := Load([]string{"-config", path})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Auth.OAuth) != 2 {
		t.Fatalf("providers = %+v", cfg.Auth.OAuth)
	}
	if cfg.Auth.OAuth[0].ID != "github" || cfg.Auth.OAuth[0].Kind != "github" || cfg.Auth.OAuth[0].URL != "" {
		t.Fatalf("github provider = %+v", cfg.Auth.OAuth[0])
	}
	// Missing id defaults to the kind; the trailing slash is trimmed.
	if cfg.Auth.OAuth[1].ID != "gitlab" || cfg.Auth.OAuth[1].URL != "https://gitlab.example.com" {
		t.Fatalf("gitlab provider = %+v", cfg.Auth.OAuth[1])
	}
}

func TestOAuthValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"bad kind", "dev: true\nauth:\n  oauth:\n    - kind: gitea\n", "want gitlab|github"},
		{"gitlab without url", "dev: true\nauth:\n  oauth:\n    - kind: gitlab\n", "requires url"},
		{"duplicate id", "dev: true\nauth:\n  oauth:\n    - id: a\n      kind: github\n    - id: a\n      kind: github\n", "duplicate provider id"},
		{"users conflict", "dev: true\nauth:\n  oauth:\n    - kind: github\n    - kind: gitlab\n      url: http://gl\n  users:\n    alice: demo\n", "mutually exclusive"},
	}
	for _, c := range cases {
		path := writeYAML(t, c.body)
		_, err := Load([]string{"-config", path})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
}

// TestAuthSourcesExcludeEachOther: one source under auth at a time, and
// the error names the two it found. The legacy auth.gitlab_sso and the
// auth.oauth list are one source, and may stand side by side.
func TestAuthSourcesExcludeEachOther(t *testing.T) {
	const (
		upstream = "  upstream: http://console.example\n  upstream_secret: s\n"
		oauth    = "  oauth:\n    - kind: github\n"
	)
	cases := []struct {
		name string
		body string
		want string
	}{
		{"upstream beside oauth", "dev: true\nauth:\n" + upstream + oauth, "auth.upstream and auth.oauth are mutually exclusive"},
		{"upstream beside gitlab_sso", "dev: true\nauth:\n" + upstream + "  gitlab_sso: http://gl\n", "auth.upstream and auth.gitlab_sso are mutually exclusive"},
		{"remote beside upstream", "dev: true\nrole: gateway\nrefs_addr: http://127.0.0.1:9\nauth:\n  remote: true\n" + upstream, "auth.remote and auth.upstream are mutually exclusive"},
		{"oauth beside sso", "dev: true\nauth:\n  sso:\n    - kind: wecom\n      corp_id: ww1\n      corp_secret: s\n      agent_id: 7\n" + oauth, "auth.oauth and auth.sso are mutually exclusive"},
	}
	for _, c := range cases {
		_, err := Load([]string{"-config", writeYAML(t, c.body)})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	// A GitLab instance beside a GitHub host is one source: it loads.
	if _, err := Load([]string{"-config", writeYAML(t, "dev: true\nauth:\n  gitlab_sso: http://gl\n"+oauth)}); err != nil {
		t.Errorf("gitlab_sso beside oauth: %v, want ok", err)
	}
}

func TestSSOProviderList(t *testing.T) {
	path := writeYAML(t, `dev: true
auth:
  sso:
    - kind: feishu
      app_id: cli_1
      app_secret: s-1
      base_url: "https://open.larksuite.com/"
      scopes: [contact:user.email:readonly]
      auto_register: true
      username_from: email
    - id: corp
      kind: feishu
      app_id: cli_2
      app_secret: s-2
    - kind: wecom
      corp_id: ww1
      corp_secret: s-3
      agent_id: 1000002
      username_from: alias
`)
	cfg, err := Load([]string{"-config", path})
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Auth.SSO) != 3 {
		t.Fatalf("providers = %+v", cfg.Auth.SSO)
	}
	p := cfg.Auth.SSO[0]
	// The id defaults to the kind; the base's trailing slash is trimmed.
	if p.ID != "feishu" || p.Kind != "feishu" || p.AppID != "cli_1" || p.BaseURL != "https://open.larksuite.com" ||
		!p.AutoRegister || p.UsernameFrom != "email" || len(p.Scopes) != 1 {
		t.Fatalf("first provider = %+v", p)
	}
	if q := cfg.Auth.SSO[1]; q.ID != "corp" || q.BaseURL != "" || q.AutoRegister || q.UsernameFrom != "" {
		t.Fatalf("second provider = %+v", q)
	}
	if w := cfg.Auth.SSO[2]; w.ID != "wecom" || w.Kind != "wecom" || w.CorpID != "ww1" || w.CorpSecret != "s-3" || w.AgentID != 1000002 || w.UsernameFrom != "alias" {
		t.Fatalf("third provider = %+v", w)
	}
	// The startup line counts the providers and keeps the secrets out.
	if d := cfg.Describe(); !strings.Contains(d, "sso=3") || strings.Contains(d, "s-1") || strings.Contains(d, "s-3") {
		t.Fatalf("Describe() = %s", d)
	}
}

func TestSSOValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"bad kind", "dev: true\nauth:\n  sso:\n    - kind: lark\n", "want feishu or wecom"},
		{"missing secret", "dev: true\nauth:\n  sso:\n    - kind: feishu\n      app_id: cli_1\n", "app_id and app_secret required"},
		{"duplicate id", "dev: true\nauth:\n  sso:\n    - id: feishu\n      kind: feishu\n      app_id: cli_1\n      app_secret: s\n    - kind: feishu\n      app_id: cli_2\n      app_secret: s\n", "duplicate provider id"},
		{"bad base_url", "dev: true\nauth:\n  sso:\n    - kind: feishu\n      app_id: cli_1\n      app_secret: s\n      base_url: open.feishu.cn\n", "http(s) origin"},
		{"bad username_from", "dev: true\nauth:\n  sso:\n    - kind: feishu\n      app_id: cli_1\n      app_secret: s\n      username_from: open_id\n", "want user_id|name|email"},
		{"wecom without secret", "dev: true\nauth:\n  sso:\n    - kind: wecom\n      corp_id: ww1\n", "corp_id and corp_secret required"},
		{"wecom without agent", "dev: true\nauth:\n  sso:\n    - kind: wecom\n      corp_id: ww1\n      corp_secret: s\n", "agent_id required"},
		{"wecom bad username_from", "dev: true\nauth:\n  sso:\n    - kind: wecom\n      corp_id: ww1\n      corp_secret: s\n      agent_id: 7\n      username_from: email\n", "want userid|alias|name"},
		{"feishu with a wecom key", "dev: true\nauth:\n  sso:\n    - kind: feishu\n      app_id: cli_1\n      app_secret: s\n      agent_id: 7\n", "corp_id, corp_secret and agent_id are a wecom provider's"},
		{"wecom with feishu keys", "dev: true\nauth:\n  sso:\n    - kind: wecom\n      corp_id: ww1\n      corp_secret: s\n      agent_id: 7\n      app_id: cli_1\n      scopes: [contact:user.email:readonly]\n", "scopes, app_id and app_secret are a feishu provider's"},
		{"oauth conflict", "dev: true\nauth:\n  sso:\n    - kind: feishu\n      app_id: cli_1\n      app_secret: s\n  oauth:\n    - kind: github\n", "mutually exclusive"},
		{"gitlab_sso conflict", "dev: true\nauth:\n  sso:\n    - kind: feishu\n      app_id: cli_1\n      app_secret: s\n  gitlab_sso: http://gl\n", "mutually exclusive"},
		{"gateway role", "dev: true\nrole: gateway\nrefs_addr: http://127.0.0.1:9\nauth:\n  sso:\n    - kind: feishu\n      app_id: cli_1\n      app_secret: s\n", "all-in-one role's"},
	}
	for _, c := range cases {
		path := writeYAML(t, c.body)
		_, err := Load([]string{"-config", path})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	// Config-file accounts may sit beside the providers: binding one is
	// what the link page offers.
	path := writeYAML(t, "dev: true\nauth:\n  users:\n    alice: demo\n  sso:\n    - kind: feishu\n      app_id: cli_1\n      app_secret: s\n")
	if _, err := Load([]string{"-config", path}); err != nil {
		t.Fatalf("users beside sso: %v", err)
	}
}

// TestDescribeRedactsTheDSN: the startup log names the database by its
// address, never by its password — whichever dialect spells it.
func TestDescribeRedactsTheDSN(t *testing.T) {
	cases := map[string]string{
		"postgres://banyan:s3cret@db:5432/banyan?sslmode=disable": "postgres://banyan:xxxx@db:5432/banyan?sslmode=disable",
		"banyan:s3cret@tcp(db:3306)/banyan?charset=utf8mb4":       "banyan:xxxx@tcp(db:3306)/banyan?charset=utf8mb4",
		"banyan@tcp(db:3306)/banyan":                              "banyan@tcp(db:3306)/banyan", // no password to begin with
		"postgres://banyan@db:5432/banyan":                        "postgres://banyan@db:5432/banyan",
		"./data/banyan.db":                                        "./data/banyan.db", // a path is itself
	}
	for dsn, want := range cases {
		if got := redactDSN(dsn); got != want {
			t.Errorf("redactDSN(%q) = %q, want %q", dsn, got, want)
		}
	}
	// And through the whole line: the address is there, the secret is not.
	var cfg Config
	cfg.MetaBackend, cfg.DBPath = "postgres", "postgres://banyan:s3cret@db:5432/banyan?sslmode=disable"
	if d := cfg.Describe(); !strings.Contains(d, `db="postgres://banyan:xxxx@db:5432/banyan?sslmode=disable"`) || strings.Contains(d, "s3cret") {
		t.Fatalf("Describe() = %s", d)
	}
}

func TestNotifyConfig(t *testing.T) {
	sso := "  sso:\n    - id: feishu\n      kind: feishu\n      app_id: cli_1\n      app_secret: s\n"
	wecomSSO := "  sso:\n    - kind: wecom\n      corp_id: ww1\n      corp_secret: s\n      agent_id: 7\n"
	cases := []struct {
		name string
		body string
		want string
	}{
		{"bad kind", "dev: true\nnotify:\n  sinks:\n    - kind: email\n", "want feishu_app|feishu_webhook"},
		{"no kind", "dev: true\nnotify:\n  sinks:\n    - provider: feishu\n", "kind required"},
		{"unknown provider", "dev: true\nnotify:\n  sinks:\n    - kind: feishu_app\n      provider: feishu\n", "is not an auth.sso provider"},
		{"webhook without url", "dev: true\nnotify:\n  sinks:\n    - kind: feishu_webhook\n", "url required"},
		{"app sink with a webhook's key", "dev: true\nauth:\n" + sso + "notify:\n  sinks:\n    - kind: feishu_app\n      provider: feishu\n      url: http://hook/\n", "url and secret are a webhook's"},
		{"webhook with an app sink's key", "dev: true\nnotify:\n  sinks:\n    - kind: feishu_webhook\n      url: http://hook/\n      chat_id: oc_1\n", "provider and chat_id are an app sink's"},
		{"bad webhook url", "dev: true\nnotify:\n  sinks:\n    - kind: feishu_webhook\n      url: open.feishu.cn/hook/x\n", "http(s) address"},
		{"two app sinks, one provider", "dev: true\nauth:\n" + sso + "notify:\n  sinks:\n    - kind: feishu_app\n      provider: feishu\n    - kind: feishu_app\n      provider: feishu\n      chat_id: oc_1\n", "two sinks answer to \"feishu:feishu\""},
		{"two webhooks, one url", "dev: true\nnotify:\n  sinks:\n    - kind: feishu_webhook\n      url: http://hook/\n    - kind: feishu_webhook\n      url: http://hook\n", "two sinks answer to \"webhook:"},
		{"refs role", "dev: true\nrole: refs\nnotify:\n  sinks:\n    - kind: feishu_webhook\n      url: http://hook/\n", "all-in-one role's"},
		{"card actions without sinks", "dev: true\nnotify:\n  card_actions: true\n", "needs an app sink under notify.sinks"},
		{"card actions with a webhook alone", "dev: true\nnotify:\n  card_actions: true\n  sinks:\n    - kind: feishu_webhook\n      url: http://hook/\n", "needs an app sink (kind feishu_app)"},
		{"wecom app on a feishu provider", "dev: true\nauth:\n" + sso + "notify:\n  sinks:\n    - kind: wecom_app\n      provider: feishu\n", `provider "feishu" is a feishu provider`},
		{"wecom webhook without url", "dev: true\nnotify:\n  sinks:\n    - kind: wecom_webhook\n", "url required"},
		{"wecom webhook with a secret", "dev: true\nnotify:\n  sinks:\n    - kind: wecom_webhook\n      url: https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=1\n      secret: s\n", "takes no secret"},
		{"wecom app sink with a webhook's key", "dev: true\nauth:\n" + wecomSSO + "notify:\n  sinks:\n    - kind: wecom_app\n      provider: wecom\n      url: http://hook/\n", "url and secret are a webhook's"},
		{"wecom app sink with a chat_id", "dev: true\nauth:\n" + wecomSSO + "notify:\n  sinks:\n    - kind: wecom_app\n      provider: wecom\n      chat_id: wrchat\n", "chat_id is a feishu app sink's or a webhook's"},
		{"wecom webhook with an app sink's key", "dev: true\nnotify:\n  sinks:\n    - kind: wecom_webhook\n      url: https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=1\n      chat_id: wrchat\n", "provider and chat_id are an app sink's"},
		{"card actions with a wecom app alone", "dev: true\nauth:\n  sso:\n    - kind: wecom\n      corp_id: ww1\n      corp_secret: s\n      agent_id: 7\nnotify:\n  card_actions: true\n  sinks:\n    - kind: wecom_app\n      provider: wecom\n", "needs an app sink (kind feishu_app)"},
	}
	for _, c := range cases {
		path := writeYAML(t, c.body)
		_, err := Load([]string{"-config", path})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	// The WeCom pair over a WeCom provider: the app sink is named by its
	// provider the same way, and its buttons need no long link.
	wecom, err := Load([]string{"-config", writeYAML(t, "dev: true\nauth:\n  sso:\n    - kind: wecom\n      corp_id: ww1\n      corp_secret: s\n      agent_id: 7\nnotify:\n  sinks:\n    - kind: wecom_app\n      provider: wecom\n    - kind: wecom_webhook\n      url: https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=1\n")})
	if err != nil {
		t.Fatalf("wecom pair: %v", err)
	}
	if name := SinkName(wecom.Notify.Sinks[0].Kind, wecom.Notify.Sinks[0].Provider, ""); name != "wecom:wecom" {
		t.Fatalf("wecom app sink name = %q", name)
	}
	if name := SinkName(wecom.Notify.Sinks[1].Kind, "", wecom.Notify.Sinks[1].URL); !strings.HasPrefix(name, "webhook:") {
		t.Fatalf("wecom webhook sink name = %q", name)
	}
	if d := wecom.Describe(); !strings.Contains(d, "notify=2") || strings.Contains(d, "key=1") {
		t.Fatalf("Describe = %s", d)
	}
	// Both kinds together: names derive from the provider and from a digest
	// of the url (the url carries the bot's token and stays out of every
	// log), the poll interval takes its default, and Describe counts the
	// sinks and says nothing more of them.
	path := writeYAML(t, "dev: true\nauth:\n"+sso+"notify:\n  card_actions: true\n  sinks:\n    - kind: feishu_app\n      provider: feishu\n      chat_id: oc_1\n    - kind: feishu_webhook\n      url: https://open.feishu.cn/open-apis/bot/v2/hook/secret-token\n      secret: s3\n")
	cfg, err := Load([]string{"-config", path})
	if err != nil {
		t.Fatalf("both kinds: %v", err)
	}
	if len(cfg.Notify.Sinks) != 2 || cfg.Notify.PollIntervalSec != 2 || !cfg.Notify.CardActions {
		t.Fatalf("sinks = %+v, poll = %d, card actions = %t", cfg.Notify.Sinks, cfg.Notify.PollIntervalSec, cfg.Notify.CardActions)
	}
	if name := SinkName(cfg.Notify.Sinks[0].Kind, cfg.Notify.Sinks[0].Provider, ""); name != "feishu:feishu" {
		t.Fatalf("app sink name = %q", name)
	}
	if name := SinkName(cfg.Notify.Sinks[1].Kind, "", cfg.Notify.Sinks[1].URL); !strings.HasPrefix(name, "webhook:") || len(name) != len("webhook:")+8 {
		t.Fatalf("webhook sink name = %q", name)
	}
	if d := cfg.Describe(); !strings.Contains(d, "notify=2") || strings.Contains(d, "secret-token") {
		t.Fatalf("Describe = %s", d)
	}
}

func TestSpoolDir(t *testing.T) {
	if cfg, err := Load([]string{"-dev"}); err != nil || cfg.SpoolDir != "" {
		t.Fatalf("default spool dir = %q (%v), want the system temporary directory", cfg.SpoolDir, err)
	}
	// A directory that does not exist yet is created: the setting is the
	// operator naming a place, not a prerequisite they must also provision.
	want := filepath.Join(t.TempDir(), "spool", "pushes")
	path := writeYAML(t, "dev: true\nspool_dir: "+filepath.ToSlash(want)+"\n")
	cfg, err := Load([]string{"-config", path})
	if err != nil {
		t.Fatalf("spool_dir: %v", err)
	}
	if cfg.SpoolDir != want {
		t.Fatalf("spool dir = %q, want %q", cfg.SpoolDir, want)
	}
	if st, err := os.Stat(want); err != nil || !st.IsDir() {
		t.Fatalf("spool dir was not created: %v", err)
	}
	if !strings.Contains(cfg.Describe(), fmt.Sprintf("spool_dir=%q", want)) {
		t.Fatalf("Describe must surface the spool directory: %s", cfg.Describe())
	}

	// A path that is a file is refused by name: every spool of the process
	// would fail on its first push otherwise.
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	path = writeYAML(t, "dev: true\nspool_dir: "+filepath.ToSlash(file)+"\n")
	if _, err = Load([]string{"-config", path}); err == nil || !strings.Contains(err.Error(), "spool_dir") {
		t.Fatalf("a file for spool_dir must be refused by name, got %v", err)
	}
	// The roles that never receive a pack refuse it: a spool directory set
	// on refs or storage would be dead configuration.
	path = writeYAML(t, "dev: true\nrole: refs\nspool_dir: "+filepath.ToSlash(want)+"\n")
	if _, err = Load([]string{"-config", path}); err == nil || !strings.Contains(err.Error(), "spool_dir") {
		t.Fatalf("spool_dir on the refs role must be refused by name, got %v", err)
	}
}

// The two chunk settings (docs/storage/distribution.md §4.2): unset keeps
// the built-in defaults, a negative threshold turns cutting off, and a
// budget too small to be a budget is refused by name.
func TestChunkSettings(t *testing.T) {
	cfg, err := Load([]string{"-dev"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ChunkThresholdBytes != 0 || cfg.ChunkBudgetBytes != 0 {
		t.Fatalf("defaults = %d / %d, want unset (the built-in defaults)", cfg.ChunkThresholdBytes, cfg.ChunkBudgetBytes)
	}
	path := writeYAML(t, "dev: true\nchunk_threshold_bytes: -1\nchunk_budget_bytes: 67108864\n")
	cfg, err = Load([]string{"-config", path})
	if err != nil {
		t.Fatalf("chunk settings: %v", err)
	}
	if cfg.ChunkThresholdBytes != -1 || cfg.ChunkBudgetBytes != 64<<20 {
		t.Fatalf("chunk settings = %d / %d", cfg.ChunkThresholdBytes, cfg.ChunkBudgetBytes)
	}
	for _, bad := range []string{"512", "-5"} {
		path = writeYAML(t, "dev: true\nchunk_budget_bytes: "+bad+"\n")
		if _, err = Load([]string{"-config", path}); err == nil || !strings.Contains(err.Error(), "chunk_budget_bytes") {
			t.Fatalf("chunk_budget_bytes %s must be refused by name, got %v", bad, err)
		}
	}
}

// TestIsHTTPURL: an origin or an endpoint is an http(s) address with
// something past the scheme — one character of host is something, the
// bare scheme is nothing.
func TestIsHTTPURL(t *testing.T) {
	for _, s := range []string{"http://x", "https://open.feishu.cn", "https://x.y/hook?k=1"} {
		if !isHTTPURL(s) {
			t.Errorf("isHTTPURL(%q) = false, want true", s)
		}
	}
	for _, s := range []string{"", "http://", "https://", "open.feishu.cn", "ftp://x"} {
		if isHTTPURL(s) {
			t.Errorf("isHTTPURL(%q) = true, want false", s)
		}
	}
}
