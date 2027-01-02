// banyand is banyan's server daemon (docs/storage/ha.md §2): one binary, four serving
// roles plus the control-plane subcommands — every server-side job ships in
// this one process.
//
//	banyand [serve]    the storage-plane roles (below); bare flags are the
//	                    historical spelling and stay accepted
//	    all-in-one (default)  git smart HTTP + JSON API + local shards + local meta
//	    gateway               the stateless frontend: gitwire + rpc over the
//	                          refs service (meta.RemoteMeta) and the scattered store
//	    refs                  the serialization point: meta.MetaStore RPC, node health
//	                          table, replica reconciler
//	    storage               a pack warehouse: PUT/GET/DELETE by (repo, packOID),
//	                          heartbeating its address to refs
//	banyand console    the product-side control plane (formerly the banyans
//	                    binary, docs/web/console.md): users, tokens, the logical repository
//	                    tree, the git front door
//	banyand bench      the performance harness (docs/operations/performance.md §3, formerly banyan-bench)
//	banyand web        the web tier (internal/webapp): sessions, OAuth login,
//	                    repo import, the SPA — the standalone control plane
//
// Configuration resolves as defaults < YAML (-config) < explicit flags
// (internal/config).
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/clusterauth"
	"github.com/banyan-vcs/banyan/internal/config"
	"github.com/banyan-vcs/banyan/internal/debug"
	"github.com/banyan-vcs/banyan/internal/demoseed"
	"github.com/banyan-vcs/banyan/internal/gitaly"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/legacyflag"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/metrics"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/refs"
	"github.com/banyan-vcs/banyan/internal/rpc"
	"github.com/banyan-vcs/banyan/internal/storage"
	"github.com/banyan-vcs/banyan/internal/storenode"
)

func main() {
	root := &cobra.Command{
		Use:   "banyand",
		Short: "banyan's server daemon (docs/storage/ha.md §2)",
		Long: `One binary, four serving roles plus the control-plane subcommands —
every server-side job ships in this one process.

  serve    the storage-plane roles (the default: bare flags are the
           historical spelling and stay accepted)
             all-in-one (default)  git smart HTTP + JSON API + local
                                   shards + local meta
             gateway               the stateless frontend over the refs
                                   service and the scattered store
             refs                  the serialization point: meta RPC,
                                   node health, replica reconciler
             storage               a pack warehouse, heartbeating to refs
  console  the product-side control plane (users, tokens, the logical
           repository tree, the git front door)
  bench    the performance harness (docs/operations/performance.md §3)
  web      the web tier (internal/webapp): sessions, OAuth login, repo
           import, the SPA

Configuration resolves as defaults < YAML (-config) < explicit flags
(internal/config).`,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(newServeCmd(), newWebCmd(), newConsoleCmd(), newBenchCmd())

	argv := prependServe(os.Args[1:])
	root.SetArgs(legacyflag.Normalize(argv))
	ctx, stop := signalContext()
	defer stop()
	if err := root.ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// prependServe keeps the historical bare-flag spelling alive: an empty
// argv or a leading flag is `banyand serve …` — the Dockerfile CMD, the
// compose files and every documented command line ride on it. A help flag
// is the exception: it must reach the ROOT command, not serve's help.
func prependServe(argv []string) []string {
	if len(argv) == 0 {
		return []string{"serve"}
	}
	switch argv[0] {
	case "-h", "-help", "--help":
		return argv
	}
	if strings.HasPrefix(argv[0], "-") {
		return append([]string{"serve"}, argv...)
	}
	return argv
}

// newServeCmd builds the serving command: the 18-flag surface registers
// from config.ServeFlagTable into pflag, then LoadFromFlags resolves
// defaults < YAML < explicitly-set flags through the pflagSource adapter —
// the exact precedence config.Load applies to the stdlib set.
func newServeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "the storage-plane roles (all-in-one | gateway | refs | storage)",
		RunE: func(c *cobra.Command, _ []string) error {
			runServe(c)
			return nil
		},
	}
	registerServeFlags(cmd.Flags())
	return cmd
}

// registerServeFlags mirrors config.ServeFlagTable into pflag — the same
// table config.Load's stdlib set builds from, so the surfaces cannot drift.
func registerServeFlags(fl *pflag.FlagSet) {
	for _, f := range config.ServeFlagTable() {
		switch f.Kind {
		case "int":
			fl.Int(f.Name, f.Def.(int), f.Usage)
		case "bool":
			fl.Bool(f.Name, f.Def.(bool), f.Usage)
		default:
			fl.String(f.Name, f.Def.(string), f.Usage)
		}
	}
}

// pflagSource adapts *pflag.FlagSet to config.FlagSource (Changed is
// native; the typed getters cannot fail — every name registers from the
// same table with the matching kind).
type pflagSource struct{ fl *pflag.FlagSet }

func (s pflagSource) Changed(name string) bool { return s.fl.Changed(name) }

func (s pflagSource) String(name string) string { v, _ := s.fl.GetString(name); return v }

func (s pflagSource) Int(name string) int { v, _ := s.fl.GetInt(name); return v }

func (s pflagSource) Bool(name string) bool { v, _ := s.fl.GetBool(name); return v }

func runServe(cmd *cobra.Command) {
	cfg, err := config.LoadFromFlags(pflagSource{cmd.Flags()})
	if err != nil {
		log.Fatalf("%v\nusage: banyand [serve] [-config banyan.yaml] [-role all-in-one|gateway|refs|storage] [-listen addr] [-root dir] [-meta mem|sqlite] [-db path] [-refs-addr host:port] [-node-id id] [-init-repo name] [-dev]", err)
	}
	fmt.Fprintf(os.Stderr, "banyand config: %s\n", cfg.Describe())
	// The receiving pipeline's spool directory, before any role builds.
	storage.SetSpoolDir(cfg.SpoolDir)
	// Ops plane (docs/gateway/service-api.md §6): pprof family + runtime snapshot + expvar
	// counters on an auxiliary listener, off unless debug.pprof_addr is set.
	// Started here so every role gets it.
	debug.Start(debug.Options{
		Addr:                 cfg.Debug.PprofAddr,
		MutexProfileFraction: cfg.Debug.MutexProfileFraction,
		BlockProfileRateNs:   cfg.Debug.BlockProfileRateNs,
	})

	// One termination context for the whole process: SIGINT/SIGTERM cancels
	// it (main installs it around Execute), every role drains (in-flight
	// pack streams finish) instead of dying mid-transfer — the posture a
	// rolling restart needs.
	ctx := cmd.Context()

	switch cfg.Role {
	case "storage":
		runStorage(ctx, cfg)
	case "refs":
		runRefs(ctx, cfg)
	case "gateway":
		runGateway(ctx, cfg)
	default:
		runAllInOne(ctx, cfg)
	}
}

// openMeta builds the process-local metadata backend (all-in-one / refs).
func openMeta(cfg *config.Config) meta.MetaStore {
	switch cfg.MetaBackend {
	case "sqlite":
		ms, err := meta.NewSQLiteMetaStore(cfg.DBPath)
		if err != nil {
			log.Fatalf("open sqlite meta store %s: %v", cfg.DBPath, err)
		}
		return ms
	case "mysql", "postgres":
		ms, err := meta.NewSQLMetaStore(cfg.MetaBackend, cfg.DBPath)
		if err != nil {
			log.Fatalf("open %s meta store: %v", cfg.MetaBackend, err)
		}
		return ms
	default:
		return meta.NewMemoryMetaStore()
	}
}

func runAllInOne(ctx context.Context, cfg *config.Config) {
	ms := openMeta(cfg)
	local := storage.NewLocalShardStore(cfg.Root)
	nodes := []storage.Node{{ID: "local-1", Local: true}}
	objects := storage.NewObjectService(ms, local, nodes, model.SHA1)
	objects.AutoConsolidate = true // post-materialization pack consolidation (docs/operations/performance.md §3b 合笼)

	if cfg.InitRepo != "" {
		if err := ms.CreateRepo(context.Background(), cfg.InitRepo, model.SHA1); err != nil {
			log.Fatalf("create repo: %v", err)
		}
		fmt.Fprintf(os.Stderr, "created repo %q (object-format=sha1)\n", cfg.InitRepo)
	}

	mux := http.NewServeMux()
	gw, api := newFrontends(cfg, ms, objects)
	switch {
	case cfg.Auth.Upstream != "":
		// Console-fronted mode (docs/web/console.md §5): the console (banyand console) control plane
		// authenticates and vouches for callers; rules sync as snapshot v2.
		up := auth.NewUpstreamPolicy(cfg.Auth.Upstream, []byte(cfg.Auth.UpstreamSecret))
		gw.Auth, api.Auth = up, up
		log.Printf("auth: upstream console %s (snapshot v2 + signed identity)", cfg.Auth.Upstream)
	case cfg.Auth.GitLabSSO != "" || len(cfg.Auth.OAuth) > 0:
		// Token-fronted mode (docs/integration/gitlab-integration.md, docs/gateway/authorization.md §8d): tokens minted by the
		// configured identity provider(s) — GitLab instances (OAuth2/PAT),
		// github.com or a GitHub Enterprise host — authenticate the HTTP
		// face. A single GitLab instance rides the original GitLabSSO
		// policy; anything more uses the multi-provider policy.
		providers := make([]auth.SSOProvider, 0, len(cfg.Auth.OAuth)+1)
		if cfg.Auth.GitLabSSO != "" {
			providers = append(providers, auth.SSOProvider{ID: "gitlab", Kind: auth.SSOKindGitLab, URL: cfg.Auth.GitLabSSO})
		}
		providers = append(providers, toSSOProviders(cfg)...)
		var svc auth.Service
		if len(providers) == 1 && providers[0].Kind == auth.SSOKindGitLab {
			svc = auth.NewGitLabSSO(providers[0].URL)
			log.Printf("auth: gitlab sso %s (token → /api/v4/user)", providers[0].URL)
		} else {
			svc = &auth.MultiSSO{Providers: providers, Admins: cfg.Auth.Admins}
			ids := make([]string, len(providers))
			for i, p := range providers {
				ids[i] = p.ID + "(" + p.Kind + ")"
			}
			log.Printf("auth: oauth providers %s (token → each provider's /user, in order)", strings.Join(ids, ", "))
		}
		svc = decorateAuth(svc, ms)
		gw.Auth = svc
		api.Auth = svc
	case staticPolicy(cfg) != nil || (!cfg.Dev && metaUserStore(ms)) || len(cfg.Auth.SSO) > 0:
		// The static branch now also serves deployments with NO config
		// users: the metadata-plane account table is the user source, and a
		// fresh one bootstraps its administrator (generated password, once,
		// on the terminal). Dev mode keeps its nil-means-open semantics —
		// a durable meta store alone must not turn -dev into an
		// authenticated deployment. The identity-provider sign-in lands
		// here too: it binds people to the account table's accounts.
		policy := staticPolicy(cfg)
		if policy == nil {
			policy = &auth.StaticPolicy{}
		}
		if us, ok := ms.(meta.UserStore); ok {
			policy.UserSource = us
			log.Printf("auth: account table on (server-managed passwords, bcrypt, docs/gateway/authorization.md §2a)")
			if len(cfg.Auth.Users) == 0 && !cfg.Demo {
				bootstrapAdminAccount(ctx, ms)
			}
		}
		// The repository state answers the owner question a branch rule asks
		// (docs/design/branch-protection.md §1): the owner recorded on the
		// repository. Unwired, no identity is an owner by the record.
		if rs, ok := ms.(meta.RepoStateReader); ok {
			policy.RepoState = rs
		}
		if cfg.Demo {
			// One-command demonstration seeding (internal/demoseed): the
			// populated world a fresh demo boots into. Rides the service
			// APIs only — a no-op on an already-seeded deployment.
			if err := demoseed.Seed(ctx, api.Svc, cfg.Root); err != nil {
				log.Printf("demo: seeding failed: %v", err)
			}
		}
		var svc auth.Service = policy
		// Metadata-plane PATs ride on top of the static policy (docs/gateway/authorization.md
		// §6): passwords and SSH keys keep working, tokens add scoped
		// credentials (read/write/admin) — the decorator composes at the
		// same Service seam the wire layers already enforce through.
		if tr, ok := ms.(meta.TokenRegistry); ok {
			svc = &auth.TokenPolicy{Inner: policy, Tokens: tr}
			log.Printf("auth: token layer on (personal access tokens, scopes read/write/admin)")
		}
		svc = decorateAuth(svc, ms)
		gw.Auth = svc
		api.Auth = svc
		log.Printf("auth: enabled (%d users, %d admins)",
			len(policy.Users), len(policy.Admins))
	}
	stopProviders := wireProviders(ctx, cfg, ms, api)
	gw.Register(mux)
	api.Register(mux)
	root(mux)
	// The fleet sweep, as on refs (docs/storage/ha.md §8.7): the packs a
	// merge drops, the staged registrations of a push that died, the tmp
	// files of crashed landings — nothing else reclaims them here either.
	// The warehouse is this process's own, so the sweep asks it in-process.
	// The manual endpoint would ride the public listener: it is mounted only
	// behind a token.
	sweeper := localSweep(cfg, ms, local, nodes[0].ID)
	sweeper.RunSweep(ctx)
	if cfg.SweepSec > 0 {
		log.Printf("all-in-one: sweep every %s", time.Duration(cfg.SweepSec)*time.Second)
	}
	if cfg.InternalToken != "" {
		sweeper.MountSweep(mux)
	}
	gs := startGitaly(cfg, ms, objects)
	stopSSH, err := startSSH(cfg.SSH.Listen, sshHostKeyPath(cfg.SSH.HostKey, cfg.Root), gw)
	if err != nil {
		log.Fatalf("ssh: %v", err)
	}
	if err := serveHTTP(ctx, cfg.Listen, mux); err != nil {
		log.Fatalf("http: %v", err)
	}
	stopProviders() // the card links close once the HTTP face is down
	stopSSH()
	if gs != nil {
		gs.GracefulStop() // in-flight gRPC streams drain after the HTTP face
	}
}

// localSweep is the all-in-one role's fleet sweep, taking the interval, the
// addressing and the token from the config the way the refs role does.
func localSweep(cfg *config.Config, ms meta.MetaStore, local *storage.LocalShardStore, nodeID string) *refs.Server {
	return refs.NewLocalSweeper(ms, local, nodeID, refs.Options{
		SweepInterval:  time.Duration(cfg.SweepSec) * time.Second,
		AddressingMode: cfg.Storage.Mode,
		InternalToken:  cfg.InternalToken,
	})
}

// newFrontends constructs and configures the gitwire and JSON RPC frontends
// shared by all-in-one and gateway roles.
func newFrontends(cfg *config.Config, ms meta.MetaStore, objects *storage.ObjectService) (*gitwire.Server, *rpc.Server) {
	gw := gitwire.NewServer(ms, objects, model.SHA1)
	api := rpc.NewServer(ms, objects, model.SHA1)
	api.DiffBlame = gitaly.Engines(ms, objects, model.SHA1, api.Svc)
	api.SSHAddr, api.WebURL = cfg.SSH.Advertise, cfg.WebURL
	objects.Addressing = meta.NewAddressing(cfg.Storage.Mode, ms)
	gw.Convergence = cfg.Workflow.Convergence == "auto"
	gw.FullCloneMaxBytes = cfg.FullCloneMaxBytes
	gw.FetchMemBudget = cfg.FetchMemBudget
	objects.FetchMemBudget = cfg.FetchMemBudget
	objects.ChunkThreshold = cfg.ChunkThresholdBytes
	objects.ChunkBudget = cfg.ChunkBudgetBytes
	gw.AdvertiseProjections = cfg.AdvertiseProjections
	return gw, api
}

// decorateAuth wraps an auth.Service with the metadata-plane policy layers in
// fixed order: SubtreeRule -> Member -> Key.
func decorateAuth(svc auth.Service, ms meta.MetaStore) auth.Service {
	if rs, ok := ms.(meta.SubtreeRuleStore); ok {
		svc = &auth.SubtreeRulePolicy{Inner: svc, Rules: rs}
		log.Printf("auth: subtree rules on (runtime directory access rules, docs/gateway/authorization.md §8)")
	}
	// The member ledger (docs/design/data-model.md §16): repositories
	// with members (direct or inherited via their group) admit only
	// those ranks; ungoverned repositories pass through unchanged.
	if mm, ok := ms.(meta.MemberStore); ok {
		svc = &auth.MemberPolicy{Inner: svc, Members: mm}
		log.Printf("auth: member ledger on (group/repo member governance, docs/design/data-model.md §16)")
	}
	// User-managed SSH keys, outermost (docs/gateway/authorization.md
	// §7a): the console's key table answers the handshake.
	if sk, ok := ms.(meta.SSHKeyStore); ok {
		svc = &auth.KeyPolicy{Inner: svc, Keys: sk}
		log.Printf("auth: user ssh keys on (console-managed key table, docs/gateway/authorization.md §7a)")
	}
	return svc
}

// toSSOProviders maps the config's auth.oauth list onto auth providers.
func toSSOProviders(cfg *config.Config) []auth.SSOProvider {
	out := make([]auth.SSOProvider, 0, len(cfg.Auth.OAuth))
	for _, p := range cfg.Auth.OAuth {
		out = append(out, auth.SSOProvider{ID: p.ID, Kind: p.Kind, URL: p.URL, Admins: p.Admins})
	}
	return out
}

// startGitaly serves the gitaly-protocol gRPC frontend (docs/integration/gitaly-compat.md) when
// gitaly.listen is configured: a GitLab Rails/workhorse stack can replace
// its stock gitaly node with this process. Returns the server (nil when the
// frontend is off) so the caller can drain it at shutdown.
func startGitaly(cfg *config.Config, ms meta.MetaStore, objects *storage.ObjectService) *gitaly.Server {
	if cfg.Gitaly.Listen == "" {
		return nil
	}
	if cfg.Gitaly.Token == "" {
		log.Printf("gitaly: WARNING no token set — the frontend accepts unauthenticated gRPC (dev mode)")
	}
	gs := gitaly.NewServer(ms, objects, model.SHA1, gitaly.Options{
		Token:            cfg.Gitaly.Token,
		StorageName:      cfg.Gitaly.StorageName,
		ReportedVersion:  cfg.Gitaly.ReportedVersion,
		Convergence:      cfg.Workflow.Convergence == "auto",
		FullCloneMaxByte: cfg.FullCloneMaxBytes,
		FetchMemBudget:   cfg.FetchMemBudget,
		GitLab:           gitLabAdapter(cfg),
	})
	go func() {
		log.Printf("gitaly: serving %s (storage=%s, protocol %s)", cfg.Gitaly.Listen, cfg.Gitaly.StorageName, gitaly.ProtoVersion)
		if err := gs.ListenAndServe(cfg.Gitaly.Listen); err != nil {
			log.Fatalf("gitaly: %v", err)
		}
	}()
	return gs
}

// gitLabAdapter loads the post-receive → internal API adapter config when
// both a GitLab URL and the shared secret are present (docs/integration/gitlab-integration.md §2).
func gitLabAdapter(cfg *config.Config) *gitwire.GitLabConfig {
	if cfg.Gitaly.GitLab.URL == "" || cfg.Gitaly.GitLab.SecretPath == "" {
		return nil
	}
	secret, err := os.ReadFile(cfg.Gitaly.GitLab.SecretPath)
	if err != nil {
		// A configured-but-unreadable secret is a fatal misconfiguration —
		// except in dev, where demo stacks boot before the secret volume
		// is populated (provision arms the adapter with a restart).
		if !cfg.Dev {
			log.Fatalf("gitaly.gitlab: read secret %s: %v", cfg.Gitaly.GitLab.SecretPath, err)
		}
		log.Printf("gitaly.gitlab: secret not readable yet (%v) — adapter off until restart", err)
		return nil
	}
	log.Printf("gitaly.gitlab: post-receive adapter → %s", cfg.Gitaly.GitLab.URL)
	return &gitwire.GitLabConfig{URL: cfg.Gitaly.GitLab.URL, Secret: string(secret)}
}

// metaUserStore answers whether the metadata plane carries the account
// table (the no-config-users deployments build their static policy on it).
func metaUserStore(ms meta.MetaStore) bool {
	_, ok := ms.(meta.UserStore)
	return ok
}

// staticPolicy builds the demo authorization policy from config (docs/gateway/authorization.md
// §2): nil when the auth section is absent — authorization off.
func staticPolicy(cfg *config.Config) *auth.StaticPolicy {
	if len(cfg.Auth.Users) == 0 {
		return nil
	}
	return &auth.StaticPolicy{
		Users:         cfg.Auth.Users,
		Admins:        cfg.Auth.Admins,
		SubtreeAccess: cfg.Auth.SubtreeAccess,
		Keys:          cfg.Auth.Keys,
	}
}

// runGateway is the stateless frontend: every store/metadata call crosses
// the role boundary (docs/storage/ha.md §2), so any gateway instance is expendable.
// An optional on-disk pack cache (cache.pack_dir, docs/operations/performance.md P2-1) carries the
// fetched packs across restarts — the one piece of expendable local state
// that meaningfully cuts cold-start traffic.
func runGateway(ctx context.Context, cfg *config.Config) {
	// One credential for the whole cluster (docs/storage/ha.md §9): every
	// call this role makes to refs or a storage node carries it.
	token := clusterauth.Token(cfg.InternalToken)
	refsClient := meta.NewRefsClient(cfg.RefsAddr)
	refsClient.Token = token
	ms := &meta.RemoteMeta{Refs: refsClient}
	backend := storage.NewScatteredStore(refsClient, cfg.DefaultR, cfg.WriteAcks)
	backend.Token = token
	if cfg.Cache.PackDir != "" {
		cache, err := storage.NewDiskPackCache(cfg.Cache.PackDir, int64(cfg.Cache.PackMaxMB)<<20)
		if err != nil {
			log.Fatalf("pack cache: %v", err)
		}
		backend.DiskCache = cache
		entries, bytes := cache.Stats()
		log.Printf("gateway: pack cache %s (%d entries, %.1f MiB)", cfg.Cache.PackDir, entries, float64(bytes)/(1<<20))
	}
	objects := storage.NewObjectServiceWithBackend(ms, backend, model.SHA1)
	objects.AutoConsolidate = true // post-materialization pack consolidation (docs/operations/performance.md §3b 合笼)

	if cfg.InitRepo != "" {
		if err := ms.CreateRepo(context.Background(), cfg.InitRepo, model.SHA1); err != nil {
			log.Fatalf("create repo: %v", err)
		}
	}

	mux := http.NewServeMux()
	gw, api := newFrontends(cfg, ms, objects)
	switch {
	case cfg.Auth.Upstream != "":
		// Console-fronted mode on the gateway role (docs/web/console.md §5): same
		// upstream policy as all-in-one — the console fronts both git and
		// management traffic; this process only accepts signed identities.
		up := auth.NewUpstreamPolicy(cfg.Auth.Upstream, []byte(cfg.Auth.UpstreamSecret))
		gw.Auth, api.Auth = up, up
		log.Printf("auth: upstream console %s (snapshot v2 + signed identity)", cfg.Auth.Upstream)
	case cfg.Auth.Remote:
		// The gateway decides against a policy snapshot synced from the
		// refs service (docs/gateway/authorization.md §4) — same abstraction, synced state; the
		// concrete rules live on refs, never duplicated here.
		policy := auth.NewRemotePolicy(cfg.RefsAddr)
		policy.Token = token
		gw.Auth = policy
		api.Auth = policy
		log.Printf("auth: remote policy from %s", cfg.RefsAddr)
	}
	gw.Register(mux)
	api.Register(mux)
	root(mux)
	gs := startGitaly(cfg, ms, objects)
	// Same transport wiring as all-in-one: the gateway decides access
	// against the synced policy snapshot (keys ride along, docs/gateway/authorization.md §4/§7).
	stopSSH, err := startSSH(cfg.SSH.Listen, sshHostKeyPath(cfg.SSH.HostKey, cfg.Root), gw)
	if err != nil {
		log.Fatalf("ssh: %v", err)
	}
	if err := serveHTTP(ctx, cfg.Listen, mux); err != nil {
		log.Fatalf("http: %v", err)
	}
	stopSSH()
	if gs != nil {
		gs.GracefulStop()
	}
}

// runRefs serves the serialization point: meta RPC, the health table and
// the reconciler (single writer; HA story in docs/storage/ha.md §4).
func runRefs(ctx context.Context, cfg *config.Config) {
	ms := openMeta(cfg)
	if cfg.MetaBackend == "mem" {
		log.Printf("refs role with meta=%s: metadata is NOT durable across restarts (use -meta sqlite/mysql/postgres)", cfg.MetaBackend)
	}
	srv := refs.NewServer(ms, refs.Options{
		DefaultReplicas:  cfg.DefaultR,
		WriteAcks:        cfg.WriteAcks,
		SuspectAfter:     time.Duration(cfg.SuspectSec) * time.Second,
		DeadAfter:        time.Duration(cfg.DeadSec) * time.Second,
		ReconInterval:    time.Duration(cfg.ReconSec) * time.Second,
		ReconConcurrency: cfg.ReconCurrency,
		SweepInterval:    time.Duration(cfg.SweepSec) * time.Second,
		AddressingMode:   cfg.Storage.Mode,
		InternalToken:    cfg.InternalToken,
	})
	srv.Policy = staticPolicy(cfg)
	if cfg.InternalToken == "" {
		log.Printf("refs: WARNING no internal token — the internal surface accepts unauthenticated calls (dev mode)")
	}
	mux := refsMux(srv)
	srv.RunBackground(ctx) // health ticker + reconciler stop with the process
	sweepEvery := "manual only"
	if cfg.SweepSec > 0 {
		sweepEvery = (time.Duration(cfg.SweepSec) * time.Second).String()
	}
	log.Printf("refs: serving %s (default_replicas=%d suspect=%s dead=%s recon=%s×%d sweep=%s)",
		cfg.Listen, cfg.DefaultR, time.Duration(cfg.SuspectSec)*time.Second,
		time.Duration(cfg.DeadSec)*time.Second, time.Duration(cfg.ReconSec)*time.Second, cfg.ReconCurrency, sweepEvery)
	if err := serveHTTP(ctx, cfg.Listen, mux); err != nil {
		log.Fatalf("http: %v", err)
	}
}

// runStorage serves the pack warehouse and heartbeats to refs.
func runStorage(ctx context.Context, cfg *config.Config) {
	node := storenode.New(cfg.NodeID, cfg.Root, cfg.RefsAddr, cfg.Advertise)
	node.Token = clusterauth.Token(cfg.InternalToken)
	mux := storageMux(node)
	go node.HeartbeatLoop(ctx, time.Duration(cfg.HeartbeatSec)*time.Second)
	if cfg.InternalToken == "" {
		log.Printf("storage %s: WARNING no internal token — the internal surface accepts unauthenticated calls (dev mode)", cfg.NodeID)
	}
	log.Printf("storage %s: serving %s (advertise=%s → refs %s)", cfg.NodeID, cfg.Listen, cfg.Advertise, cfg.RefsAddr)
	if err := serveHTTP(ctx, cfg.Listen, mux); err != nil {
		log.Fatalf("http: %v", err)
	}
}

// root mounts what every role carries: a banner naming what the process
// serves, and the metrics handler. This is the client-facing spelling, for
// all-in-one and gateway — the git and JSON faces.
func root(mux *http.ServeMux) {
	rootBanner(mux, "banyan — endpoints: /r/<repo>[/info/refs|/git-upload-pack|/git-receive-pack], /api/v1/*, /metrics")
}

// internalRoot is the same root for the roles without client-facing faces:
// the banner names the role and the one surface it has, so a probe landing
// on the port knows what answered.
func internalRoot(mux *http.ServeMux, role string) {
	rootBanner(mux, "banyan "+role+" — endpoints: /internal/*, /metrics")
}

func rootBanner(mux *http.ServeMux, banner string) {
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, banner)
	})
	// Process telemetry (Prometheus text format): scrape target for every
	// role. Internal by convention — front it with the same network
	// boundary as the process's other internal endpoints.
	mux.Handle("/metrics", metrics.Handler())
}

// storageMux is what the storage role serves, assembled the way the process
// assembles it (refsMux's counterpart).
func storageMux(node *storenode.Server) *http.ServeMux {
	mux := http.NewServeMux()
	node.Register(mux)
	internalRoot(mux, "storage")
	return mux
}

// refsMux is what the refs role serves: its internal RPC surface over the
// root handlers every role carries. Both sides register on the one
// ServeMux, where a pattern named twice is a panic at startup, and the
// in-process harnesses build their own muxes — so the role's assembly is a
// function a test can call without a process.
func refsMux(srv *refs.Server) *http.ServeMux {
	mux := http.NewServeMux()
	srv.Register(mux)
	internalRoot(mux, "refs")
	return mux
}
