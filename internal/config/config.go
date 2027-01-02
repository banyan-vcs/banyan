// Package config resolves banyand's runtime configuration with one rule:
// defaults < YAML config file < explicitly-set command-line flags.
// Strict YAML decoding (unknown keys are errors) plus cross-field validation
// keep the effective configuration consistent and observable.
//
// Roles (docs/storage/ha.md §2): all-in-one (default) runs everything in one process;
// cluster deployments split into gateway / refs / storage processes.
package config

import (
	"bytes"
	"crypto/sha256"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// OAuthProvider is one trusted token issuer under auth.oauth.
// kind: gitlab requires url; kind: github without url means github.com
// (API at api.github.com), with url a GitHub Enterprise host (API at
// <url>/api/v3).
type OAuthProvider struct {
	ID     string   `yaml:"id"`
	Kind   string   `yaml:"kind"` // gitlab | github
	URL    string   `yaml:"url"`
	Admins []string `yaml:"admins"`
}

// SSOProvider is one identity provider under auth.sso
// (docs/gateway/authorization.md §8g): a Feishu or a WeCom app whose
// sign-in binds people to banyan accounts.
type SSOProvider struct {
	ID        string `yaml:"id"`         // defaults to the kind
	Kind      string `yaml:"kind"`       // feishu | wecom
	AppID     string `yaml:"app_id"`     // feishu: the app's id
	AppSecret string `yaml:"app_secret"` // feishu: the app's secret
	// CorpID is the enterprise and CorpSecret the app's secret — the two
	// the app's calls are credited to; AgentID is the app (wecom).
	CorpID     string `yaml:"corp_id"`
	CorpSecret string `yaml:"corp_secret"`
	AgentID    int64  `yaml:"agent_id"`
	// BaseURL is the provider's API origin; empty is the public
	// deployment, and Lark tenants name their own.
	BaseURL string `yaml:"base_url"`
	Label   string `yaml:"label"`
	// Scopes is what the authorization request asks for beyond the
	// provider's minimum, such as the right to read a user id or an
	// address — each must be approved for the app on the provider's side
	// (feishu; wecom's sign-in takes no scopes).
	Scopes []string `yaml:"scopes"`
	// AutoRegister makes a first login an account at once; without it the
	// person links an account or names a new one on a page first.
	AutoRegister bool `yaml:"auto_register"`
	// UsernameFrom is the profile field a new account takes its name from
	// first: user_id (default), name or email for feishu; userid, alias
	// or name for wecom.
	UsernameFrom string `yaml:"username_from"`
}

// The kinds of chat destination a notify sink can be: an app's bot, which
// reaches people by the identity they bound, or a group's custom bot, which
// takes one webhook. The platform is the prefix; the shape is the suffix.
const (
	SinkFeishuApp     = "feishu_app"
	SinkFeishuWebhook = "feishu_webhook"
	SinkWeComApp      = "wecom_app"
	SinkWeComWebhook  = "wecom_webhook"
)

// NotifySink is one chat destination under notify.sinks. An app posts as
// the application and reaches people by the identity they bound; a
// group's bot takes one webhook — plain text on Feishu, markdown on WeCom.
type NotifySink struct {
	Kind string `yaml:"kind"` // feishu_app | feishu_webhook | wecom_app | wecom_webhook
	// Provider names an auth.sso provider: the app the bot is, whose bound
	// identities are where direct messages go (feishu_app, wecom_app).
	Provider string `yaml:"provider"`
	// ChatID is the group the new-request and merged cards go to; empty
	// leaves the sink with direct messages only (an app sink).
	ChatID string `yaml:"chat_id"`
	// URL is the group bot's webhook; Secret, when set, signs the post the
	// way the bot is configured to demand (feishu_webhook).
	URL    string `yaml:"url"`
	Secret string `yaml:"secret"`
}

// Config is the effective banyand configuration.
type Config struct {
	Listen      string `yaml:"listen"`    // HTTP listen address (external for gateway/all-in-one, internal for refs/storage)
	Root        string `yaml:"root"`      // local shard storage root
	InitRepo    string `yaml:"init_repo"` // repo created at startup (optional)
	MetaBackend string `yaml:"meta"`      // "mem" | "sqlite" | "mysql" | "postgres"
	DBPath      string `yaml:"db"`        // sqlite path; defaults to <root>/banyan.db
	// Demo turns on one-command demonstration seeding at boot: known demo
	// accounts, a playground repository with subtrees, merge requests and
	// protection rules, and the guide markdown (internal/demoseed).
	// Production deployments never set it — they get the first-boot
	// administrator instead.
	Demo bool `yaml:"demo"`

	Role          string `yaml:"role"`             // all-in-one (default) | gateway | refs | storage
	NodeID        string `yaml:"node_id"`          // storage role: cluster identity
	Advertise     string `yaml:"advertise"`        // storage role: address other roles dial (host:port)
	RefsAddr      string `yaml:"refs_addr"`        // gateway/storage: refs service address
	DefaultR      int    `yaml:"default_replicas"` // cluster default replica target
	WriteAcks     string `yaml:"write_acks"`       // quorum (default) | all | one
	SuspectSec    int    `yaml:"health_suspect_sec"`
	DeadSec       int    `yaml:"health_dead_sec"`
	ReconSec      int    `yaml:"recon_interval_sec"`
	ReconCurrency int    `yaml:"recon_concurrency"`
	// SweepSec is how often the refs role runs the fleet sweep on its own
	// (docs/storage/ha.md §8.7); 0 keeps it manual. The all-in-one role
	// has no reconciler and ignores it.
	SweepSec     int `yaml:"sweep_interval_sec"`
	HeartbeatSec int `yaml:"heartbeat_sec"`
	// InternalToken is the credential the cluster roles (gateway, refs,
	// storage) share on their /internal/* surfaces (docs/storage/ha.md §9):
	// refs and the storage nodes ask it of every caller, and every role
	// that dials them carries it. Empty leaves the surfaces open — dev
	// mode; the production posture refuses to start a cluster role
	// without it. Like every cluster key, the all-in-one ignores it.
	InternalToken string `yaml:"internal_token"`

	// SpoolDir is where the receiving pipeline parks the bytes of a pack
	// before they are the repository's (docs/storage/distribution.md §4.3):
	// a pushed pack, an import's download, and a whole-pack read on a
	// gateway without a disk cache. Empty leaves them in the system
	// temporary directory — which, in a container, may be a memory disk or
	// a small one. The directory is created at startup when it is given.
	SpoolDir string `yaml:"spool_dir"`

	// ChunkThresholdBytes is the pack size above which a received pack is
	// cut into self-contained blocks at ingest, and ChunkBudgetBytes the
	// size a block is laid out to (docs/storage/distribution.md §4.2). A
	// block grows past its budget by the bases copied in to keep it
	// self-contained. Zero keeps the defaults (2 GiB and 32 MiB); a
	// negative threshold stores every pack whole.
	ChunkThresholdBytes int64 `yaml:"chunk_threshold_bytes"`
	ChunkBudgetBytes    int64 `yaml:"chunk_budget_bytes"`

	Auth struct {
		// Remote selects cluster mode on the gateway role: decisions run
		// against the policy snapshot synced from the refs service
		// (docs/gateway/authorization.md §4).
		Remote bool
		// Upstream selects console-fronted mode (docs/web/console.md): the banyans
		// control plane authenticates clients and vouches for them via the
		// signed identity header; rules arrive as policy snapshot v2. The
		// user table and credentials never reach this process.
		Upstream       string `yaml:"upstream"`        // console base URL
		UpstreamSecret string `yaml:"upstream_secret"` // shared HMAC key
		// GitLabSSO selects GitLab token authentication (docs/integration/gitlab-integration.md): the base
		// URL of the GitLab instance whose OAuth2/PAT tokens gate this
		// server's HTTP face — identity and instance-admin status come from
		// GET <url>/api/v4/user (fail-closed). Mutually exclusive with the
		// user table and the console.
		GitLabSSO string `yaml:"gitlab_sso"`
		// OAuth lists several trusted token issuers at once (docs/gateway/authorization.md §8d):
		// GitLab instances, github.com or a GitHub Enterprise host. A
		// presented token is validated against the providers in order —
		// the multi-provider generalisation of gitlab_sso, which folds
		// into this list as {id: gitlab}. Mutually exclusive with the user
		// table, the console and remote mode.
		OAuth []OAuthProvider `yaml:"oauth"`
		// SSO lists the identity providers people sign in through
		// (docs/gateway/authorization.md §8g): the provider's word binds a
		// person to a banyan account and the gateway mints the session.
		// All-in-one alone — it is the role that keeps the account table —
		// and mutually exclusive with the token-fronted and console-fronted
		// modes, which own the credential end to end.
		SSO []SSOProvider `yaml:"sso"`
		// Users enables the demo authorization policy (docs/gateway/authorization.md): HTTP Basic
		// against this static table; absent = authorization off.
		Users  map[string]string `yaml:"users"`
		Admins []string          `yaml:"admins"`
		// ProtectedBranches is retired (docs/design/branch-protection.md §7):
		// a branch is protected by its repository's rule, never by a
		// deployment list. The key stays known so the strict decoder can
		// name it — a deployment that still lists branches is refused at
		// startup and pointed at `banyan branch rule set`.
		ProtectedBranches []string `yaml:"protected_branches"`
		// SubtreeAccess restricts subtree virtual repos to the listed users
		// (directory granularity) — their fetch and, with it, their push.
		SubtreeAccess map[string][]string `yaml:"subtree_access"`
		// Keys are per-user SSH authorized keys (authorized_keys-style lines)
		// for the git-over-SSH transport (docs/gateway/authorization.md §7).
		Keys map[string][]string `yaml:"keys"`
	} `yaml:"auth"`

	// SSH configures the git-over-SSH transport (docs/gateway/git-compat.md §7b): absent listen
	// keeps the transport off.
	SSH struct {
		Listen  string `yaml:"listen"`   // e.g. "0.0.0.0:8022"
		HostKey string `yaml:"host_key"` // PEM private key; default: <root>/ssh_host_ed25519_key (generated on first boot)
		// Advertise is the host:port clients should SSH to (the `banyan-auth`
		// login path, docs/gateway/authorization.md §6a) — published on
		// /api/v1/proto. Empty = the SSH login path is not advertised.
		Advertise string `yaml:"advertise"`
	} `yaml:"ssh"`

	// WebURL is the web console's externally reachable base URL — published
	// on /api/v1/proto so `banyan login` can point the user at its /cli-auth
	// approval page (the no-SSH login path). Empty = not advertised.
	WebURL string `yaml:"web_url"`

	// Storage configures storage addressing (docs/storage/storage.md §6).
	Storage struct {
		// Mode selects how a repo name maps onto storage: "named" (default,
		// readable directories; renames move data) or "hashed" (opaque
		// @hashed/… keys derived from the immutable storage id; renames are
		// registry-only). Must match across the gateway/refs roles.
		Mode string `yaml:"mode"`
	} `yaml:"storage"`

	// Notify is where merge-request events are told
	// (docs/gateway/service-api.md §3.4): chat sinks, reached through the
	// metadata plane's outbox. Empty = nobody is told.
	Notify struct {
		// Sinks are the chat destinations, in the order an event reaches
		// them.
		Sinks []NotifySink `yaml:"sinks"`
		// CardActions puts an approve button on the group's new-request
		// cards and starts the long link that carries the click back
		// (docs/gateway/service-api.md §3.5): the server dials out to the
		// provider and nothing listens. Needs an app sink.
		CardActions bool `yaml:"card_actions"`
		// PollIntervalSec is how often the worker looks for due messages
		// (default 2).
		PollIntervalSec int `yaml:"poll_interval_sec"`
	} `yaml:"notify"`

	// Workflow configures the M4 directory-level collaboration semantics
	// (docs/design/workflow.md).
	Workflow struct {
		// Convergence: "auto" (default — divergent same-directory pushes
		// converge server-side, pure-Go merge-ort subset; conflicts reject
		// that push in isolation) or "reject" (pre-M4 semantics: non-FF
		// rejection, client pull --rebase).
		Convergence string `yaml:"convergence"`
	} `yaml:"workflow"`

	// Gitaly configures the gitaly-protocol gRPC frontend (docs/integration/gitaly-compat.md): a
	// GitLab Rails/workhorse stack pointed at this node instead of a stock
	// gitaly. Absent listen keeps the frontend off; the token is the shared
	// bearer credential frontends authenticate with.
	Gitaly struct {
		Listen          string `yaml:"listen"`           // "host:port" or "unix:<path>"; empty = off
		Token           string `yaml:"token"`            // Bearer token; empty = unauthenticated (dev mode only — production startup refuses)
		StorageName     string `yaml:"storage_name"`     // virtual storage this node answers as; default "default"
		ReportedVersion string `yaml:"reported_version"` // ServerInfo server_version; default the vendored protocol (19.5.2)
		// GitLab roots the post-receive adapter: pushes carrying a platform
		// identity notify Rails' internal API (events/pipelines/cache expiry,
		// docs/integration/gitlab-integration.md §2). Absent url keeps the adapter off.
		GitLab struct {
			URL        string `yaml:"url"`         // GitLab base URL (Rails behind nginx) as reachable from banyan
			SecretPath string `yaml:"secret_path"` // GitLab's gitlab_shell_secret file (shared trust)
		} `yaml:"gitlab"`
	} `yaml:"gitaly"`

	// Dev opts this deployment into development mode: unauthenticated git
	// traffic, push auto-create, an unauthenticated gitaly frontend, and
	// cluster roles whose /internal/* surfaces answer without the token.
	// The production default (false) refuses to start in these shapes — an
	// unauthenticated server is a decision, never an accident.
	Dev bool `yaml:"dev"`

	Cache struct {
		// PackDir enables the gateway's on-disk pack cache (docs/operations/performance.md P2-1):
		// packs fetched from storage nodes persist across gateway restarts.
		PackDir   string `yaml:"pack_dir"`
		PackMaxMB int    `yaml:"pack_max_mb"` // default 1024
	} `yaml:"cache"`

	// Debug configures the ops plane (docs/gateway/service-api.md §6): an auxiliary listener
	// with the pprof family, a runtime snapshot (/debug/stats) and the
	// expvar serve-path counters (/debug/vars). Absent pprof_addr keeps
	// the whole plane off — it must never ride the public git/API port.
	Debug struct {
		PprofAddr            string `yaml:"pprof_addr"`             // e.g. "127.0.0.1:6060"; empty = off
		MutexProfileFraction int    `yaml:"mutex_profile_fraction"` // runtime.SetMutexProfileFraction; 0 = off
		BlockProfileRateNs   int    `yaml:"block_profile_rate_ns"`  // runtime.SetBlockProfileRate (ns); 0 = off — rates below ~10µs cost real throughput
	} `yaml:"debug"`

	// FullCloneMaxBytes is the repo-scale budget for full clones (docs/operations/performance.md
	// §6): at or above it the gateway rejects clone-shaped fetches and
	// points the client at partial/shallow clones. Default 100 GiB;
	// -1 disables. Repo size is served at /api/v1/repos/<repo>/size.
	//
	// Receive hooks (docs/gateway/git-compat.md §7) need no config here: registrations live in
	// the metadata plane via /api/v1/repos/<repo>/hooks.
	FullCloneMaxBytes int64 `yaml:"full_clone_max_bytes"`

	// FetchMemBudget bounds the serving memory of ONE download (clone/
	// fetch) request on this node (docs/operations/performance.md §8.2) —
	// per request, not per process; concurrent requests each get their own
	// window. The serve ladder routes so a request's working set (closure
	// bytes, response buffers, memoized packs) stays inside it: repos
	// whose pack bytes exceed a quarter of the budget always stream,
	// response-cache entries cap at half, and the whole-pack memoize
	// ladder tightens to the same quarter. Default 200 MiB; 100 MiB is
	// the validated extreme; -1 keeps the fixed thresholds.
	FetchMemBudget int64 `yaml:"fetch_mem_budget"`

	// AdvertiseProjections lists refs/banyan/tree/* in the plain-HTTP
	// advertisement (docs/integration/gitlab-integration.md §7). The gitaly
	// face always does (GitLab's fsck and projection-fetch recipe read
	// them); standalone defaults OFF because a plain clone never names a
	// subtree by ref, and every advertised tip must be fetchable — the
	// projection chains ride in every clone (~135MiB of 445 at git.git
	// scale, docs/operations/performance.md §3b 发现⑤ ②). Turn on only if
	// tooling fetches subtree refs over plain HTTP.
	AdvertiseProjections bool `yaml:"advertise_projections"`
}

// Default returns the built-in defaults. MetaBackend stays empty: the
// resolved default follows the posture (normalize) — mem in dev, postgres
// in production for the metadata-owning roles.
func Default() Config {
	return Config{
		Listen:        ":8080",
		Root:          "./data",
		Role:          "all-in-one",
		DefaultR:      3,
		WriteAcks:     "quorum",
		SuspectSec:    30,
		DeadSec:       600,
		ReconSec:      15,
		ReconCurrency: 4,
		SweepSec:      3600,
		HeartbeatSec:  3,
	}
}

// ServeFlag describes one serve flag: name, kind, default, usage. Load's
// stdlib set and the cobra serve command's pflag set both register from
// this table, so the two spellings cannot drift.
type ServeFlag struct {
	Name  string
	Kind  string // "string" | "int" | "bool"
	Def   any
	Usage string
}

// ServeFlags is the full serve surface: everything else (auth, ssh,
// gitaly, cache, debug, workflow, storage.mode, budgets) is YAML-only.
func ServeFlagTable() []ServeFlag {
	d := Default()
	return []ServeFlag{
		{Name: "config", Kind: "string", Def: "", Usage: "YAML config file (flag values override file values)"},
		{Name: "listen", Kind: "string", Def: d.Listen, Usage: "HTTP listen address"},
		{Name: "root", Kind: "string", Def: d.Root, Usage: "local shard storage root"},
		{Name: "init-repo", Kind: "string", Def: d.InitRepo, Usage: "repo name to create at startup (optional)"},
		{Name: "meta", Kind: "string", Def: d.MetaBackend, Usage: "metadata backend: postgres (production default for all-in-one/refs) | mysql | sqlite (file) | mem (dev default; -dev)"},
		{Name: "db", Kind: "string", Def: d.DBPath, Usage: "sqlite database path for -meta sqlite (default <root>/banyan.db)"},
		{Name: "role", Kind: "string", Def: d.Role, Usage: "deployment role: all-in-one (default) | gateway | refs | storage (docs/storage/ha.md)"},
		{Name: "node-id", Kind: "string", Def: d.NodeID, Usage: "storage role: cluster node identity"},
		{Name: "advertise", Kind: "string", Def: d.Advertise, Usage: "storage role: address other roles dial (host:port; default 127.0.0.1:<listen port>)"},
		{Name: "refs-addr", Kind: "string", Def: d.RefsAddr, Usage: "refs service address (gateway/storage roles)"},
		{Name: "default-replicas", Kind: "int", Def: d.DefaultR, Usage: "cluster default replica target per repo"},
		{Name: "write-acks", Kind: "string", Def: d.WriteAcks, Usage: "write acknowledgements: quorum (default) | all | one"},
		{Name: "health-suspect-sec", Kind: "int", Def: d.SuspectSec, Usage: "node suspect threshold in seconds (docs/storage/ha.md §8.1)"},
		{Name: "health-dead-sec", Kind: "int", Def: d.DeadSec, Usage: "node dead threshold in seconds"},
		{Name: "recon-interval-sec", Kind: "int", Def: d.ReconSec, Usage: "reconciler interval in seconds"},
		{Name: "recon-concurrency", Kind: "int", Def: d.ReconCurrency, Usage: "reconciler parallel pack copies"},
		{Name: "sweep-interval-sec", Kind: "int", Def: d.SweepSec, Usage: "fleet sweep interval in seconds (docs/storage/ha.md §8.7); 0 keeps it manual"},
		{Name: "heartbeat-sec", Kind: "int", Def: d.HeartbeatSec, Usage: "storage node heartbeat interval in seconds"},
		{Name: "dev", Kind: "bool", Def: d.Dev, Usage: "development mode: unauthenticated git traffic, push auto-create, open gitaly frontend, open cluster-internal surfaces (production refuses these)"},
	}
}

// FlagSource reads one parsed serve-flag set: a flag's value and whether
// it was explicitly given (the precedence key). *pflag.FlagSet adapts in
// one small wrapper in cmd/banyand.
type FlagSource interface {
	Changed(name string) bool
	String(name string) string
	Int(name string) int
	Bool(name string) bool
}

// stdFlagSource adapts the stdlib set Load parses (Changed comes from
// Visit — stdlib keeps no was-it-set bit).
type stdFlagSource struct {
	fs  *flag.FlagSet
	set map[string]bool
}

func newStdFlagSource(fs *flag.FlagSet) *stdFlagSource {
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	return &stdFlagSource{fs, set}
}

func (s *stdFlagSource) Changed(name string) bool { return s.set[name] }

// value reads through flag.Getter (every stdlib value type implements it).
func (s *stdFlagSource) value(name string) any {
	f := s.fs.Lookup(name)
	if f == nil {
		return nil
	}
	if g, ok := f.Value.(flag.Getter); ok {
		return g.Get()
	}
	return nil
}

func (s *stdFlagSource) String(name string) string {
	str, _ := s.value(name).(string)
	return str
}

func (s *stdFlagSource) Int(name string) int {
	n, _ := s.value(name).(int)
	return n
}

func (s *stdFlagSource) Bool(name string) bool {
	b, _ := s.value(name).(bool)
	return b
}

// Load parses args, applies the -config YAML file when given, and lets
// explicitly-set flags win over the file (unset flags keep the file value,
// which itself overrides the defaults). The result is validated and
// normalized (meta default, db path resolution).
func Load(args []string) (*Config, error) {
	fs := flag.NewFlagSet("banyand", flag.ContinueOnError)
	fs.SetOutput(&bytes.Buffer{})
	for _, f := range ServeFlagTable() {
		switch f.Kind {
		case "int":
			fs.Int(f.Name, f.Def.(int), f.Usage)
		case "bool":
			fs.Bool(f.Name, f.Def.(bool), f.Usage)
		default:
			fs.String(f.Name, f.Def.(string), f.Usage)
		}
	}
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	return LoadFromFlags(newStdFlagSource(fs))
}

// LoadFromFlags is Load's core over any parsed FlagSource: defaults, then
// the -config YAML file, then explicitly-set flags, then normalize.
func LoadFromFlags(src FlagSource) (*Config, error) {
	cfg := Default()
	if path := src.String("config"); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("config file: %w", err)
		}
		// Strict decoding: a typo'd or stale key must fail loudly, not be
		// silently ignored — that is the consistency this package promises.
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		dec.KnownFields(true)
		if err := dec.Decode(&cfg); err != nil {
			return nil, fmt.Errorf("config file %s: %w", path, err)
		}
	}

	// Explicitly-set flags override the file.
	apply := func(name string, dst any, val any) {
		if src.Changed(name) {
			switch p := dst.(type) {
			case *string:
				*p = val.(string)
			case *int:
				*p = val.(int)
			}
		}
	}
	apply("listen", &cfg.Listen, src.String("listen"))
	apply("root", &cfg.Root, src.String("root"))
	apply("init-repo", &cfg.InitRepo, src.String("init-repo"))
	apply("meta", &cfg.MetaBackend, src.String("meta"))
	apply("db", &cfg.DBPath, src.String("db"))
	apply("role", &cfg.Role, src.String("role"))
	apply("node-id", &cfg.NodeID, src.String("node-id"))
	apply("advertise", &cfg.Advertise, src.String("advertise"))
	apply("refs-addr", &cfg.RefsAddr, src.String("refs-addr"))
	apply("default-replicas", &cfg.DefaultR, src.Int("default-replicas"))
	apply("write-acks", &cfg.WriteAcks, src.String("write-acks"))
	apply("health-suspect-sec", &cfg.SuspectSec, src.Int("health-suspect-sec"))
	apply("health-dead-sec", &cfg.DeadSec, src.Int("health-dead-sec"))
	apply("recon-interval-sec", &cfg.ReconSec, src.Int("recon-interval-sec"))
	apply("recon-concurrency", &cfg.ReconCurrency, src.Int("recon-concurrency"))
	apply("sweep-interval-sec", &cfg.SweepSec, src.Int("sweep-interval-sec"))
	apply("heartbeat-sec", &cfg.HeartbeatSec, src.Int("heartbeat-sec"))
	if src.Changed("dev") {
		cfg.Dev = src.Bool("dev")
	}
	return &cfg, cfg.normalize()
}

// normalize validates cross-field consistency and fills derived defaults.
func (c *Config) normalize() error {
	for _, step := range []func() error{
		c.normalizeCore,
		c.normalizeAuth,
		c.normalizeNotify,
		c.normalizeRoleRequirements,
		c.normalizeObservabilityAndGitaly,
	} {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

func (c *Config) normalizeCore() error {
	if c.Role == "" {
		c.Role = "all-in-one"
	}
	switch c.Role {
	case "all-in-one", "gateway", "refs", "storage":
	default:
		return fmt.Errorf("config: role %q: want all-in-one|gateway|refs|storage", c.Role)
	}
	// The metadata default follows the posture. Only all-in-one and refs
	// own metadata (gateway dials refs; storage is stateless bytes):
	// production metadata belongs in a database — postgres by default,
	// mysql equally supported — while mem is a dev convenience that loses
	// everything on restart and sqlite is the embedded single-node choice.
	ownsMeta := c.Role == "all-in-one" || c.Role == "refs"
	if c.MetaBackend == "" {
		c.MetaBackend = "mem"
		if ownsMeta && !c.Dev {
			c.MetaBackend = "postgres"
		}
	}
	switch c.MetaBackend {
	case "mem", "sqlite", "mysql", "postgres":
	default:
		return fmt.Errorf("config: meta %q: want mem|sqlite|mysql|postgres", c.MetaBackend)
	}
	if !c.Dev && c.MetaBackend == "mem" && ownsMeta {
		return fmt.Errorf("config: meta mem is in-memory and dev-only — production metadata defaults to postgres (meta: postgres|mysql with a db DSN; sqlite for a single node)")
	}
	if c.Listen == "" {
		return fmt.Errorf("config: listen must not be empty")
	}
	if c.Root == "" {
		return fmt.Errorf("config: root must not be empty")
	}
	if c.MetaBackend == "sqlite" && c.DBPath == "" {
		c.DBPath = filepath.Join(c.Root, "banyan.db")
	}
	if (c.MetaBackend == "mysql" || c.MetaBackend == "postgres") && c.DBPath == "" {
		example := map[string]string{
			"postgres": `postgres://user:pass@host:5432/banyan?sslmode=disable`,
			"mysql":    `user:pass@tcp(host:3306)/banyan`,
		}[c.MetaBackend]
		return fmt.Errorf("config: meta %s requires db (the driver DSN), e.g. %q", c.MetaBackend, example)
	}
	switch c.WriteAcks {
	case "quorum", "all", "one":
	default:
		return fmt.Errorf("config: write_acks %q: want quorum|all|one", c.WriteAcks)
	}
	if c.Storage.Mode == "" {
		c.Storage.Mode = "named"
	}
	switch c.Storage.Mode {
	case "named", "hashed":
	default:
		return fmt.Errorf("config: storage.mode %q: want named|hashed", c.Storage.Mode)
	}
	if c.Workflow.Convergence == "" {
		c.Workflow.Convergence = "auto"
	}
	switch c.Workflow.Convergence {
	case "auto", "reject":
	default:
		return fmt.Errorf("config: workflow.convergence %q: want auto|reject", c.Workflow.Convergence)
	}
	if c.DefaultR < 1 {
		c.DefaultR = 1
	}
	// Each pass lists every node's keys and packs and reads every
	// repository's pack table. More often than once a minute is a wrong
	// unit in the config file, not a tuning.
	if c.SweepSec < 0 || (c.SweepSec > 0 && c.SweepSec < 60) {
		return fmt.Errorf("config: sweep_interval_sec %d: want 0 (manual only) or at least 60", c.SweepSec)
	}
	if c.SpoolDir != "" {
		// Resolved once here, so every spool of the process lands under the
		// same absolute path however the roles were started.
		abs, err := filepath.Abs(c.SpoolDir)
		if err != nil {
			return fmt.Errorf("config: spool_dir %q: %w", c.SpoolDir, err)
		}
		if err := os.MkdirAll(abs, 0o755); err != nil {
			return fmt.Errorf("config: spool_dir %q: %w", c.SpoolDir, err)
		}
		if st, err := os.Stat(abs); err != nil || !st.IsDir() {
			return fmt.Errorf("config: spool_dir %q: not a directory", c.SpoolDir)
		}
		c.SpoolDir = abs
	}
	// A budget under a mebibyte turns a repository of any size into
	// thousands of blocks, each with metadata of its own; a negative one is
	// a wrong unit in the file, not a tuning.
	if c.ChunkBudgetBytes < 0 || (c.ChunkBudgetBytes > 0 && c.ChunkBudgetBytes < minChunkBudgetBytes) {
		return fmt.Errorf("config: chunk_budget_bytes %d: want 0 (default) or at least %d", c.ChunkBudgetBytes, minChunkBudgetBytes)
	}
	return nil
}

// minChunkBudgetBytes is the smallest chunk budget the configuration takes.
const minChunkBudgetBytes = 1 << 20

func (c *Config) normalizeAuth() error {
	if len(c.Auth.ProtectedBranches) > 0 {
		return fmt.Errorf("config: auth.protected_branches is retired — protect a branch with `banyan branch rule set <branch>`, then remove the key (docs/design/branch-protection.md §7)")
	}
	// auth.remote is the gateway role's mode alone: cmd/banyand wires it
	// there and nowhere else. On another role the key would be silently
	// dead, and the process would come up on whatever else the section says
	// — or on nothing.
	if c.Auth.Remote && c.Role != "gateway" {
		return fmt.Errorf("config: auth.remote is the gateway role's mode (role: %s here); the other roles do not wire it", c.Role)
	}
	// The sources under auth, each the whole of who the caller is: two
	// would leave it unsaid which one answers a request. The legacy
	// auth.gitlab_sso and the auth.oauth list are one source among them —
	// the token-fronted providers, wired together (cmd/banyand) — and may
	// stand side by side.
	var on []string
	for _, s := range []struct {
		key string
		on  bool
	}{
		{"auth.remote", c.Auth.Remote},
		{"auth.upstream", c.Auth.Upstream != ""},
		{"auth.gitlab_sso", c.Auth.GitLabSSO != ""},
		{"auth.oauth", len(c.Auth.OAuth) > 0},
		{"auth.sso", len(c.Auth.SSO) > 0},
	} {
		if s.on {
			on = append(on, s.key)
		}
	}
	if len(on) > 1 && !(len(on) == 2 && on[0] == "auth.gitlab_sso" && on[1] == "auth.oauth") {
		return fmt.Errorf("config: %s and %s are mutually exclusive", on[0], on[1])
	}
	if c.Auth.Upstream != "" {
		if len(c.Auth.Users) > 0 {
			return fmt.Errorf("config: auth.upstream and the demo auth.users table are mutually exclusive")
		}
		if c.Auth.UpstreamSecret == "" {
			return fmt.Errorf("config: auth.upstream requires auth.upstream_secret")
		}
		c.Auth.Upstream = withScheme(c.Auth.Upstream)
	}
	if c.Auth.GitLabSSO != "" {
		if len(c.Auth.Users) > 0 {
			return fmt.Errorf("config: auth.gitlab_sso and the demo auth.users table are mutually exclusive")
		}
		c.Auth.GitLabSSO = withScheme(strings.TrimRight(c.Auth.GitLabSSO, "/"))
	}
	if err := c.normalizeOAuth(); err != nil {
		return err
	}
	if err := c.normalizeSSO(); err != nil {
		return err
	}
	return c.normalizePosture()
}

// normalizeOAuth checks the providers under auth.oauth: the kind, an id
// that defaults to the kind and is the list's alone, and the url a GitLab
// kind needs. The demo auth.users table is refused beside them — the
// accounts are the providers'.
func (c *Config) normalizeOAuth() error {
	if len(c.Auth.OAuth) == 0 {
		return nil
	}
	if len(c.Auth.Users) > 0 {
		return fmt.Errorf("config: auth.oauth and the demo auth.users table are mutually exclusive")
	}
	seen := map[string]bool{}
	for i := range c.Auth.OAuth {
		p := &c.Auth.OAuth[i]
		if p.Kind != "gitlab" && p.Kind != "github" {
			return fmt.Errorf("config: auth.oauth[%d].kind %q: want gitlab|github", i, p.Kind)
		}
		if p.ID == "" {
			p.ID = p.Kind
		}
		if seen[p.ID] {
			return fmt.Errorf("config: auth.oauth: duplicate provider id %q", p.ID)
		}
		seen[p.ID] = true
		if p.URL != "" {
			p.URL = withScheme(strings.TrimRight(p.URL, "/"))
		} else if p.Kind == "gitlab" {
			return fmt.Errorf("config: auth.oauth[%d] (%s): kind gitlab requires url", i, p.ID)
		}
	}
	return nil
}

// normalizePosture is the production posture (secure by default): the
// client-facing roles refuse to start unauthenticated, the gitaly frontend
// refuses an empty token, and the cluster roles refuse to serve their
// /internal/* surfaces without the shared token. Dev mode is the explicit
// opt-out for local/demo deployments — an open server must be a decision,
// never an accident.
//
// The account table counts as a user source when it is durable
// (sqlite/mysql/postgres): a fresh one bootstraps its administrator
// (docs/gateway/authorization.md §2a). mem does not — its accounts would
// vanish with the process. The gateway's remote policy is an
// authentication source of its own: it decides against the snapshot
// synced from the refs service (§4), and comes up closed until one
// arrives.
func (c *Config) normalizePosture() error {
	if c.Dev {
		return nil
	}
	if c.Role == "" || c.Role == "all-in-one" || c.Role == "gateway" {
		durableMeta := c.MetaBackend == "sqlite" || c.MetaBackend == "mysql" || c.MetaBackend == "postgres"
		if !c.Demo && !durableMeta && !c.Auth.Remote && c.Auth.Upstream == "" && c.Auth.GitLabSSO == "" && len(c.Auth.OAuth) == 0 && len(c.Auth.Users) == 0 {
			return fmt.Errorf("config: production mode requires authentication (auth.upstream, auth.gitlab_sso, auth.oauth, auth.users, auth.remote on the gateway role — or a durable meta (sqlite/mysql/postgres)/demo: true, whose account table is the user source)")
		}
	}
	if c.Gitaly.Listen != "" && c.Gitaly.Token == "" {
		return fmt.Errorf("config: gitaly.listen requires gitaly.token in production mode; set dev: true for an unauthenticated frontend")
	}
	// The cluster roles' /internal/* surfaces stand behind the same
	// rule as the gitaly frontend: the shared token (docs/storage/ha.md
	// §9) is asked of every caller, and a role that serves or dials
	// those surfaces without one is a deployment mistake, not a mode.
	if clusterRole(c.Role) && c.InternalToken == "" {
		return fmt.Errorf("config: production mode requires internal_token on the %s role (the credential the roles share on their /internal/* surfaces, docs/storage/ha.md §9); set dev: true to leave them open", c.Role)
	}
	return nil
}

// normalizeSSO checks the identity providers behind the gateway's sign-in
// (docs/gateway/authorization.md §8g): they live on the all-in-one role
// alone, and each kind brings what its own sign-in needs. That no other
// source stands beside them is normalizeAuth's table's to say.
func (c *Config) normalizeSSO() error {
	if len(c.Auth.SSO) == 0 {
		return nil
	}
	if c.Role != "all-in-one" {
		return fmt.Errorf("config: auth.sso is the all-in-one role's (role: %s here); the other roles keep no account table to bind people to", c.Role)
	}
	seen := map[string]bool{}
	for i := range c.Auth.SSO {
		p := &c.Auth.SSO[i]
		if p.ID == "" {
			p.ID = p.Kind
		}
		if seen[p.ID] {
			return fmt.Errorf("config: auth.sso: duplicate provider id %q", p.ID)
		}
		seen[p.ID] = true
		switch p.Kind {
		case "feishu":
			if p.AppID == "" || p.AppSecret == "" {
				return fmt.Errorf("config: auth.sso[%d] (%s): app_id and app_secret required", i, p.ID)
			}
			// A key the kind does not read would be a typo that loads.
			if p.CorpID != "" || p.CorpSecret != "" || p.AgentID != 0 {
				return fmt.Errorf("config: auth.sso[%d] (%s): corp_id, corp_secret and agent_id are a wecom provider's", i, p.ID)
			}
		case "wecom":
			if p.CorpID == "" || p.CorpSecret == "" {
				return fmt.Errorf("config: auth.sso[%d] (%s): corp_id and corp_secret required", i, p.ID)
			}
			if p.AgentID <= 0 {
				return fmt.Errorf("config: auth.sso[%d] (%s): agent_id required — the app's id, a positive integer", i, p.ID)
			}
			// The sign-in takes no scopes, and no app of its own.
			if len(p.Scopes) > 0 || p.AppID != "" || p.AppSecret != "" {
				return fmt.Errorf("config: auth.sso[%d] (%s): scopes, app_id and app_secret are a feishu provider's", i, p.ID)
			}
		default:
			return fmt.Errorf("config: auth.sso[%d].kind %q: want feishu or wecom", i, p.Kind)
		}
		if p.BaseURL != "" {
			p.BaseURL = strings.TrimRight(p.BaseURL, "/")
			if !isHTTPURL(p.BaseURL) {
				return fmt.Errorf("config: auth.sso[%d] (%s): base_url %q: want an http(s) origin", i, p.ID, p.BaseURL)
			}
		}
		if names := usernameSources[p.Kind]; p.UsernameFrom != "" && !slices.Contains(names, p.UsernameFrom) {
			return fmt.Errorf("config: auth.sso[%d] (%s).username_from %q: want %s", i, p.ID, p.UsernameFrom, strings.Join(names, "|"))
		}
	}
	return nil
}

// usernameSources are the profile fields username_from may name, per
// provider kind: the tags the sign-in's connectors put on a profile's
// sources (internal/sso). The sign-in's tests pin the two to each other.
var usernameSources = map[string][]string{
	"feishu": {"user_id", "name", "email"},
	"wecom":  {"userid", "alias", "name"},
}

// UsernameSources lists the values username_from takes for a provider
// kind; nil for a kind the configuration does not know.
func UsernameSources(kind string) []string { return usernameSources[kind] }

// isHTTPURL says whether s names an http or https address with something
// past the scheme — the least an origin or an endpoint can be.
func isHTTPURL(s string) bool {
	rest, ok := strings.CutPrefix(s, "http://")
	if !ok {
		rest, ok = strings.CutPrefix(s, "https://")
	}
	return ok && rest != ""
}

// clusterRole reports whether the role serves or dials the cluster's
// /internal/* surfaces. The all-in-one keeps all of them in-process.
func clusterRole(role string) bool {
	return role == "gateway" || role == "refs" || role == "storage"
}

// normalizeNotify checks the chat sinks: the role (the outbox and the
// handlers that fill it live in one process), each kind's own requirements,
// and a name per sink that no other sink shares — the outbox names its rows
// by it (SinkName is the one home of the rule).
func (c *Config) normalizeNotify() error {
	if c.Notify.PollIntervalSec <= 0 {
		c.Notify.PollIntervalSec = 2
	}
	if c.Notify.CardActions && len(c.Notify.Sinks) == 0 {
		return fmt.Errorf("config: notify.card_actions needs an app sink under notify.sinks")
	}
	if len(c.Notify.Sinks) == 0 {
		return nil
	}
	if c.Role != "all-in-one" {
		return fmt.Errorf("config: notify is the all-in-one role's (role: %s here): the outbox and the handlers that fill it live in one process", c.Role)
	}
	// Each app sink must be the app of a provider of its own kind: the
	// binding was written by that provider, and carries its addresses.
	kinds := map[string]string{}
	for _, p := range c.Auth.SSO {
		kinds[p.ID] = p.Kind
	}
	names := map[string]bool{}
	linkSinks := 0 // the app sinks that carry a card click back
	for i := range c.Notify.Sinks {
		s := &c.Notify.Sinks[i]
		switch s.Kind {
		case SinkFeishuApp, SinkWeComApp:
			kind, listed := kinds[s.Provider]
			if !listed {
				return fmt.Errorf("config: notify.sinks[%d]: provider %q is not an auth.sso provider", i, s.Provider)
			}
			if want := strings.TrimSuffix(s.Kind, "_app"); kind != want {
				return fmt.Errorf("config: notify.sinks[%d] (%s): provider %q is a %s provider", i, s.Kind, s.Provider, kind)
			}
			// A key the kind does not read would be a typo that loads.
			if s.URL != "" || s.Secret != "" {
				return fmt.Errorf("config: notify.sinks[%d] (%s): url and secret are a webhook's — an app sink posts as the application", i, s.Kind)
			}
			if s.Kind == SinkWeComApp && s.ChatID != "" {
				return fmt.Errorf("config: notify.sinks[%d] (wecom_app): chat_id is a feishu app sink's or a webhook's — a WeCom app reaches people alone", i)
			}
			if s.Kind == SinkFeishuApp {
				linkSinks++
			}
		case SinkFeishuWebhook, SinkWeComWebhook:
			// A key the kind does not read would be a typo that loads.
			if s.Provider != "" || s.ChatID != "" {
				return fmt.Errorf("config: notify.sinks[%d] (%s): provider and chat_id are an app sink's — a webhook reaches its group alone", i, s.Kind)
			}
			if s.URL == "" {
				return fmt.Errorf("config: notify.sinks[%d] (%s): url required", i, s.Kind)
			}
			s.URL = strings.TrimRight(s.URL, "/")
			if !isHTTPURL(s.URL) {
				return fmt.Errorf("config: notify.sinks[%d] (%s): url %q: want an http(s) address", i, s.Kind, s.URL)
			}
			if s.Kind == SinkWeComWebhook && s.Secret != "" {
				return fmt.Errorf("config: notify.sinks[%d] (wecom_webhook): a WeCom bot takes no secret — the url is its credential", i)
			}
		case "":
			return fmt.Errorf("config: notify.sinks[%d].kind required: want feishu_app|feishu_webhook|wecom_app|wecom_webhook", i)
		default:
			return fmt.Errorf("config: notify.sinks[%d].kind %q: want feishu_app|feishu_webhook|wecom_app|wecom_webhook", i, s.Kind)
		}
		name := SinkName(s.Kind, s.Provider, s.URL)
		if names[name] {
			return fmt.Errorf("config: notify.sinks: two sinks answer to %q (one app sink per provider, one webhook per url)", name)
		}
		names[name] = true
	}
	if c.Notify.CardActions && linkSinks == 0 {
		return fmt.Errorf("config: notify.card_actions needs an app sink (kind feishu_app): a webhook's text carries no button")
	}
	return nil
}

// SinkName is the name a sink answers to in the outbox and in `banyan
// notify ls`: an app sink by its provider, a webhook by its url (a short
// digest — the url itself carries the bot's token and stays out of logs).
func SinkName(kind, provider, webhookURL string) string {
	if strings.HasSuffix(kind, "_app") {
		return strings.TrimSuffix(kind, "_app") + ":" + provider
	}
	sum := sha256.Sum256([]byte(webhookURL))
	return fmt.Sprintf("webhook:%x", sum[:4])
}

func (c *Config) normalizeRoleRequirements() error {
	switch c.Role {
	case "gateway":
		if c.RefsAddr == "" {
			return fmt.Errorf("config: role gateway requires refs_addr")
		}
	case "storage":
		if c.RefsAddr == "" {
			return fmt.Errorf("config: role storage requires refs_addr")
		}
		if c.NodeID == "" {
			return fmt.Errorf("config: role storage requires node_id")
		}
		if c.Advertise == "" {
			c.Advertise = "127.0.0.1:" + portOf(c.Listen)
		}
	}
	c.RefsAddr = withScheme(c.RefsAddr)
	if strings.TrimSpace(c.InternalToken) != c.InternalToken {
		// The credential rides an HTTP header, which trims its ends: a
		// token with a stray space around it would never match itself.
		return fmt.Errorf("config: internal_token must not carry whitespace around it")
	}
	if c.Cache.PackDir != "" && c.Role != "gateway" {
		// The cache serves the scattered-store read path; other roles either
		// hold packs locally (all-in-one/storage) or never fetch them (refs).
		return fmt.Errorf("config: cache.pack_dir is only meaningful for role gateway")
	}
	if c.SpoolDir != "" && c.Role != "all-in-one" && c.Role != "gateway" {
		// Only the roles that receive packs spool one; the storage role lands
		// into its own root, and refs never sees a pack body.
		return fmt.Errorf("config: spool_dir is only meaningful for role all-in-one|gateway")
	}
	return nil
}

func (c *Config) normalizeObservabilityAndGitaly() error {
	if c.Debug.MutexProfileFraction < 0 || c.Debug.BlockProfileRateNs < 0 {
		return fmt.Errorf("config: debug profile rates must not be negative")
	}
	if c.Debug.PprofAddr == "" && (c.Debug.MutexProfileFraction != 0 || c.Debug.BlockProfileRateNs != 0) {
		// The rates only pay off through the pprof endpoints; setting them
		// with the plane off is a config mistake, not a mode.
		return fmt.Errorf("config: debug.mutex_profile_fraction/block_profile_rate_ns require debug.pprof_addr")
	}
	if c.Gitaly.Listen != "" {
		if c.Role != "all-in-one" && c.Role != "gateway" {
			// The frontend serves git-shaped reads over the local object
			// plane; refs/storage roles never own that surface.
			return fmt.Errorf("config: gitaly.listen is only meaningful for role all-in-one|gateway")
		}
		if c.Gitaly.StorageName == "" {
			c.Gitaly.StorageName = "default"
		}
	}
	return nil
}

func portOf(listen string) string {
	if i := strings.LastIndex(listen, ":"); i >= 0 {
		return listen[i+1:]
	}
	return "8080"
}

func withScheme(addr string) string {
	if addr == "" || strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return addr
	}
	return "http://" + addr
}

// Describe renders the effective configuration for startup logging. The
// provider count is all it says of auth.sso: the app secret stays out, and
// so does the database's.
func (c *Config) Describe() string {
	return fmt.Sprintf("role=%s listen=%s root=%s meta=%s db=%q init_repo=%q refs_addr=%q node_id=%q advertise=%q default_replicas=%d write_acks=%s cache_pack_dir=%q spool_dir=%q debug_pprof=%q gitaly_listen=%q dev=%t sso=%d notify=%d",
		c.Role, c.Listen, c.Root, c.MetaBackend, redactDSN(c.DBPath), c.InitRepo, c.RefsAddr, c.NodeID, c.Advertise, c.DefaultR, c.WriteAcks, c.Cache.PackDir, c.SpoolDir, c.Debug.PprofAddr, c.Gitaly.Listen, c.Dev, len(c.Auth.SSO), len(c.Notify.Sinks))
}

// redactDSN keeps a DSN's shape and drops its secret: the password in a
// URL's userinfo, or in a MySQL DSN's credentials. A path — sqlite's — has
// neither and is itself.
func redactDSN(dsn string) string {
	if u, err := url.Parse(dsn); err == nil && u.User != nil {
		if _, set := u.User.Password(); set {
			u.User = url.UserPassword(u.User.Username(), "xxxx")
		}
		return u.String()
	}
	if creds, rest, ok := strings.Cut(dsn, "@"); ok {
		if user, _, withPassword := strings.Cut(creds, ":"); withPassword {
			return user + ":xxxx@" + rest
		}
	}
	return dsn
}
