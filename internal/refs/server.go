package refs

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/clusterauth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/metrics"
)

// The refs role's own telemetry — reconciler and sweep progress, part of
// what /metrics reports on every role. The daemon's root handlers serve
// that endpoint, so Register leaves it to them: a pattern registered twice
// on one ServeMux is a panic at startup. CAS contention is counted at the
// CAS implementations themselves (internal/storage), so every topology
// reports it.
var (
	mReconUnder   = metrics.GetGauge("banyan_reconciler_under_replicated", "packs below replica target at the last pass")
	mReconFailed  = metrics.GetGauge("banyan_reconciler_failed", "packs that could not converge at the last pass")
	mReconCopied  = metrics.GetCounter("banyan_reconciler_copied_total", "packs re-replicated by the reconciler")
	mReconTrimmed = metrics.GetCounter("banyan_reconciler_trimmed_total", "over-replicated packs trimmed")
	mSweepKeys    = metrics.GetCounter("banyan_sweep_keys_reclaimed_total", "storage keys reclaimed by fleet sweeps")
	mSweepPacks   = metrics.GetCounter("banyan_sweep_packs_reclaimed_total", "packs reclaimed by fleet sweeps")
	mSweepStaged  = metrics.GetCounter("banyan_sweep_staged_reclaimed_total", "staged pack registrations taken back by fleet sweeps")
	mSweepIdx     = metrics.GetCounter("banyan_sweep_idx_built_total", "idx files the fleet sweep wrote for live copies that had none")
	mSweepFailed  = metrics.GetGauge("banyan_sweep_failed", "errors in the last fleet sweep pass, automatic or manual")
)

// observeSweep records one sweep pass: whether it finished clean, and —
// unless it was a dry run — what it reclaimed and repaired.
func observeSweep(res SweepResult, dry bool) {
	mSweepFailed.With().Set(int64(res.Failed))
	if dry {
		return
	}
	mSweepKeys.With().Add(int64(res.KeysDropped))
	mSweepPacks.With().Add(int64(res.PacksDropped))
	mSweepStaged.With().Add(int64(res.StagedDropped))
	mSweepIdx.With().Add(int64(res.IdxBuilt))
}

// observeRecon records one convergence pass's outcome.
func observeRecon(res ReconResult) {
	mReconUnder.With().Set(int64(res.UnderReplicated))
	mReconFailed.With().Set(int64(res.Failed))
	mReconCopied.With().Add(int64(res.Copied))
	mReconTrimmed.With().Add(int64(res.Trimmed))
}

// Options configures the refs service (docs/storage/ha.md §8.1 thresholds).
type Options struct {
	DefaultReplicas  int
	WriteAcks        string // advisory (gateway enforces); kept for Describe
	SuspectAfter     time.Duration
	DeadAfter        time.Duration
	ReconInterval    time.Duration
	ReconConcurrency int
	// SweepInterval is how often the fleet sweep runs on its own
	// (docs/storage/ha.md §8.7): orphan bytes, and the staged
	// registrations a push that died leaves behind — nothing else
	// reclaims either. Zero keeps the sweep manual (POST /internal/sweep).
	SweepInterval time.Duration
	// AddressingMode selects the storage addressing mode (docs/storage/storage.md §6):
	// "named" (default) or "hashed" — the reconciler must copy/trim packs
	// under the same key the gateways write them.
	AddressingMode string
	// InternalToken is the credential the role asks of every caller on its
	// /internal/* surface and carries to the storage nodes it repairs and
	// trims (internal/clusterauth). Empty leaves the surface open — dev
	// mode; the production posture refuses to start without it.
	InternalToken string
}

func (o *Options) fill() {
	if o.DefaultReplicas <= 0 {
		o.DefaultReplicas = 3
	}
	if o.SuspectAfter <= 0 {
		o.SuspectAfter = 30 * time.Second
	}
	if o.DeadAfter <= o.SuspectAfter {
		o.DeadAfter = o.SuspectAfter + 10*time.Minute
	}
	if o.ReconInterval <= 0 {
		o.ReconInterval = 15 * time.Second
	}
	if o.ReconConcurrency <= 0 {
		o.ReconConcurrency = 4
	}
}

// Server is the refs service: meta RPC over the storage meta.MetaStore, the node
// health table, and the reconciler. One instance per cluster (the single
// writer); tests and the all-in-one mode run the same code over SQLite/mem.
type Server struct {
	Meta   meta.MetaStore
	Opt    Options
	Health *HealthTable
	Recon  *Reconciler
	// Policy is the cluster authorization source of truth (docs/gateway/authorization.md §4):
	// gateways sync their snapshot from /internal/authz/policy. Nil = the
	// cluster runs open (the pre-M5 behavior).
	Policy *auth.StaticPolicy
	// token asks of every caller on the internal surface the role serves
	// (internal/clusterauth).
	token clusterauth.Token
	// sweepMu holds one sweep pass at a time, the manual endpoint's
	// included. The automatic loop takes it or skips its tick; a manual
	// call waits for the pass in front of it.
	sweepMu sync.Mutex
	// policyMu guards the snapshot served to gateways: built once per policy
	// object — a bcrypt per config user — and rebuilt when the Policy field
	// names another one.
	policyMu   sync.Mutex
	policyFor  *auth.StaticPolicy
	policySnap *auth.StaticPolicy
}

func NewServer(ms meta.MetaStore, opt Options) *Server {
	opt.fill()
	health := NewHealthTable(opt.SuspectAfter, opt.DeadAfter)
	token := clusterauth.Token(opt.InternalToken)
	recon := NewReconciler(ms, health, opt.DefaultReplicas, opt.ReconConcurrency)
	recon.Addressing = meta.NewAddressing(opt.AddressingMode, ms)
	recon.Token = token
	return &Server{
		Meta:   ms,
		Opt:    opt,
		Health: health,
		Recon:  recon,
		token:  token,
	}
}

// Register mounts the internal RPC surface (not exposed by the gateway)
// behind the cluster token, whole: an endpoint added below stands behind
// the same gate the day it is added.
func (s *Server) Register(mux *http.ServeMux) {
	inner := http.NewServeMux()
	// The store's methods, served from one table the gateway's client
	// shares (meta/wire.go).
	meta.MountRPC(inner, s.Meta)
	inner.HandleFunc("/internal/heartbeat", s.hHeartbeat)
	inner.HandleFunc("/internal/health/nodes", s.hHealthNodes)
	inner.HandleFunc("/internal/health/maintenance", s.hMaintenance)
	inner.HandleFunc("/internal/reconcile", s.hReconcile)
	inner.HandleFunc("/internal/sweep", s.hSweep)
	inner.HandleFunc("/internal/authz/policy", s.hAuthzPolicy)
	inner.HandleFunc("/internal/authz/repo-owner", s.hRepoOwner)
	mux.Handle("/internal/", s.token.Guard(inner))
}

// hAuthzPolicy serves the cluster's policy snapshot for gateways
// (docs/gateway/authorization.md §4): the refs role is the source of truth, RemotePolicy caches
// this briefly. Cluster-internal surface, like the meta RPC beside it.
// The snapshot carries each config user's verifier, never the password
// (auth.StaticPolicy.Snapshot): what a gateway holds of the table must not
// be enough to log in as anyone.
func (s *Server) hAuthzPolicy(w http.ResponseWriter, _ *http.Request) {
	if s.Policy == nil {
		http.Error(w, "authorization disabled on this cluster", http.StatusNotFound)
		return
	}
	s.policyMu.Lock()
	snap := s.policySnap
	if s.policyFor != s.Policy || snap == nil {
		var err error
		if snap, err = s.Policy.Snapshot(); err != nil {
			s.policyMu.Unlock()
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		s.policySnap, s.policyFor = snap, s.Policy
	}
	s.policyMu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(snap)
}

// hRepoOwner answers whether a user owns a repository
// (docs/design/branch-protection.md §1): the member ledger's owner rank —
// direct, or inherited through the repository's group — or the owner on
// the repository record. A gateway holds no member store of its own, so
// it asks here (RemotePolicy.RepoOwner); the answer is read fresh every
// time, like the rules it guards.
func (s *Server) hRepoOwner(w http.ResponseWriter, r *http.Request) {
	user, repo := r.URL.Query().Get("user"), r.URL.Query().Get("repo")
	owner := false
	if ms, ok := s.Meta.(meta.MemberStore); ok && user != "" {
		if rank, governed, err := ms.MemberRank(r.Context(), user, repo); err == nil && governed && rank == meta.RankOwner {
			owner = true
		}
	}
	if !owner {
		owner = meta.RecordOwner(r.Context(), s.Meta, user, repo)
	}
	writeJSON(w, map[string]bool{"owner": owner})
}

// RunBackground drives the health ticker, the reconciler loop and — when
// SweepInterval is set — the fleet sweep, until ctx is cancelled.
func (s *Server) RunBackground(ctx context.Context) {
	go func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.Health.Tick()
			}
		}
	}()
	go func() {
		t := time.NewTicker(s.Opt.ReconInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				res := s.Recon.RunOnce(ctx)
				observeRecon(res)
				if res.UnderReplicated > 0 || res.Trimmed > 0 || res.Failed > 0 {
					log.Printf("reconciler: under=%d copied=%d trimmed=%d failed=%d",
						res.UnderReplicated, res.Copied, res.Trimmed, res.Failed)
				}
			}
		}
	}()
	s.RunSweep(ctx)
}

// RunSweep drives the fleet sweep on its own, when SweepInterval is set:
// each tick is one pass, and a pass still running — its own last tick's, or
// a manual call's — means the tick is skipped, not queued. The all-in-one
// role runs this loop and not the reconciler's (NewLocalSweeper).
func (s *Server) RunSweep(ctx context.Context) {
	if s.Opt.SweepInterval <= 0 {
		return
	}
	go func() {
		t := time.NewTicker(s.Opt.SweepInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if !s.sweepMu.TryLock() {
					continue
				}
				s.Health.Tick()
				res := s.Recon.SweepOnce(ctx, SweepOptions{})
				observeSweep(res, false)
				s.sweepMu.Unlock()
				if res.Failed > 0 || res.KeysDropped+res.PacksDropped+res.StagedDropped > 0 {
					log.Printf("sweep: keys=%d packs=%d staged=%d failed=%d",
						res.KeysDropped, res.PacksDropped, res.StagedDropped, res.Failed)
				}
			}
		}
	}()
}

// MountSweep mounts the manual sweep by itself, behind the token — for a
// process whose listener carries client faces too (the all-in-one role),
// where the rest of the internal surface is not served.
func (s *Server) MountSweep(mux *http.ServeMux) {
	inner := http.NewServeMux()
	inner.HandleFunc("/internal/sweep", s.hSweep)
	mux.Handle("/internal/sweep", s.token.Guard(inner))
}

// --- helpers ---

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// decode reads a JSON request for the cluster surface; a body that does not
// decode is answered the way the meta endpoints answer what they cannot
// name.
func decode[T any](w http.ResponseWriter, r *http.Request) (T, bool) {
	var v T
	if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
		meta.WriteError(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return v, false
	}
	return v, true
}

// --- health / cluster surface ---

func (s *Server) hHeartbeat(w http.ResponseWriter, r *http.Request) {
	req, ok := decode[struct {
		NodeID string `json:"node_id"`
		Addr   string `json:"addr"`
	}](w, r)
	if !ok {
		return
	}
	s.Health.Heartbeat(req.NodeID, req.Addr)
	writeJSON(w, map[string]string{"role": "refs"})
}

func (s *Server) hHealthNodes(w http.ResponseWriter, r *http.Request) {
	nodes := s.Health.Snapshot()
	if nodes == nil {
		nodes = []NodeStatus{}
	}
	writeJSON(w, map[string]any{"nodes": nodes})
}

func (s *Server) hMaintenance(w http.ResponseWriter, r *http.Request) {
	req, ok := decode[struct {
		Node string `json:"node"`
		On   bool   `json:"on"`
	}](w, r)
	if !ok {
		return
	}
	if !s.Health.SetMaintenance(req.Node, req.On) {
		meta.WriteError(w, http.StatusNotFound, "NODE_UNKNOWN", "node "+req.Node)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

func (s *Server) hReconcile(w http.ResponseWriter, r *http.Request) {
	s.Health.Tick()
	res := s.Recon.RunOnce(r.Context())
	observeRecon(res)
	writeJSON(w, res)
}

// hSweep drives one fleet-sweep pass (docs/storage/ha.md §8.7): POST with
// {"min_age_sec": n, "dry_run": bool} — orphan keys/packs past the grace
// are reclaimed; a dry run reports the same numbers without deleting.
func (s *Server) hSweep(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	req, ok := decode[struct {
		MinAgeSec int  `json:"min_age_sec"`
		DryRun    bool `json:"dry_run"`
	}](w, r)
	if !ok {
		return
	}
	s.Health.Tick()
	s.sweepMu.Lock()
	defer s.sweepMu.Unlock()
	res := s.Recon.SweepOnce(r.Context(), SweepOptions{
		MinAge: time.Duration(req.MinAgeSec) * time.Second,
		DryRun: req.DryRun,
	})
	observeSweep(res, req.DryRun)
	writeJSON(w, res)
}
