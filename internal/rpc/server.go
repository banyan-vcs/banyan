// Package rpc provides the server-side RPC for the banyan CLI (docs/client/cli.md,
// docs/gateway/service-api.md): HTTPS + JSON over the protocol-agnostic service layer; read
// responses carry an ETag (projection head OID) for immutable caching.
// Handlers stay thin — parse, delegate to internal/service, serialize.
package rpc

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/notify"
	"github.com/banyan-vcs/banyan/internal/service"
	"github.com/banyan-vcs/banyan/internal/sso"
	"github.com/banyan-vcs/banyan/internal/storage"
	"github.com/banyan-vcs/banyan/internal/view"
)

// Server mounts the /api/v1/* endpoints (the httpd frontend of docs/gateway/service-api.md §1).
type Server struct {
	Meta    meta.MetaStore
	Objects *storage.ObjectService
	Algo    model.HashAlgo
	Views   *view.Service // derived-view engine (docs/design/data-model.md sec.13)
	Svc     *service.Service
	// Auth, when set, requires an authenticated identity on every /api/v1
	// request (docs/gateway/authorization.md §5) and answers the gates the
	// handlers ask: push and fetch permission at the repository and its
	// anchor, who owns it, who administers — the same questions the git wire
	// asks (readgate.go, authz.go).
	Auth auth.Service

	// SSO, when set, signs people in through an identity provider
	// (docs/gateway/authorization.md §8g). Unwired, the provider listing
	// answers empty and the other calls 501 NO_SSO.
	SSO *sso.Service

	// Notify, when set, queues what the merge-request handlers do for the
	// chat sinks (docs/gateway/service-api.md §3.4). Unwired, nothing is
	// queued and the test message answers 501 NO_NOTIFY.
	Notify *notify.Emitter

	// SSHAddr/WebURL feed the CLI capability broadcast (/api/v1/proto):
	// where a client can SSH-authenticate (the `banyan-auth` exec mints
	// session credentials, docs/gateway/authorization.md §6a) and where the
	// web console lives (its /cli-auth page approves CLI handshakes). Either
	// may be empty — the CLI then knows that login path is unavailable.
	SSHAddr string
	WebURL  string

	// DiffBlame renders /api/v1/diff and /api/v1/blame. Injected at composition
	// time so internal/rpc does not import internal/gitaly.
	DiffBlame DiffBlameEngine

	// tips holds each repository's root tips for the reads by commit id
	// (readgate.go). The zero value is ready.
	tips tipsCache
}

func NewServer(meta meta.MetaStore, objects *storage.ObjectService, algo model.HashAlgo) *Server {
	svc := service.New(meta, objects, algo)
	return &Server{Meta: meta, Objects: objects, Algo: algo, Views: svc.Views, Svc: svc}
}

func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("/api/v1/objects", s.authn(s.handleObjects))
	mux.HandleFunc("/api/v1/objects/content", s.authn(s.handleObjectsContent))
	mux.HandleFunc("/api/v1/objects/batch", s.authn(s.handleObjectsBatch))  // blob backfill downlink (docs/operations/performance.md §9 D)
	mux.HandleFunc("/api/v1/proto", s.handleProto)                          // CLI capability broadcast — anonymous by design (login itself needs it)
	mux.HandleFunc("/api/v1/auth/cli-session", s.authn(s.handleCLISession)) // short-lived session mint (docs/gateway/authorization.md §6a)
	mux.HandleFunc("/api/v1/timelines", s.authn(s.handleTimelines))
	mux.HandleFunc("/api/v1/subtrees", s.authn(s.handleSubtrees)) // subtree listing (docs/gateway/authorization.md §8)
	mux.HandleFunc("/api/v1/log", s.authn(s.handleLog))
	mux.HandleFunc("/api/v1/tree", s.authn(s.handleTree)) // structured tree listing (web code browser)
	mux.HandleFunc("/api/v1/repack", s.authn(s.handleRepack))
	mux.HandleFunc("/api/v1/fetch-trees", s.authn(s.handleFetchTrees))
	mux.HandleFunc("/api/v1/commit", s.authn(s.handleCommit))
	mux.HandleFunc("/api/v1/sync", s.authn(s.handleSync)) // subtree→root alignment (docs/design/data-model.md §12)
	mux.HandleFunc("/api/v1/refs", s.authn(s.handleRefs))
	mux.HandleFunc("/api/v1/repos", s.authn(s.handleRepos))
	mux.HandleFunc("/api/v1/merge-requests", s.authn(s.handleMergeRequestsAll)) // workspace-wide merge request list
	mux.HandleFunc("/api/v1/groups", s.authn(s.handleGroups))                   // repo groups (docs/design/data-model.md §15)
	mux.HandleFunc("/api/v1/groups/", s.authn(s.handleGroupSub))                // /api/v1/groups/<name>
	mux.HandleFunc("/api/v1/imports", s.authn(s.handleImports))                 // server-side repo import (docs/web/web-layer.md §4)
	mux.HandleFunc("/api/v1/repos/", s.authn(s.handleRepoSub))                  // /api/v1/repos/<repo>/placement
	mux.HandleFunc("/api/v1/cluster/nodes", s.authn(s.handleClusterNodes))
	mux.HandleFunc("/api/v1/meta/backup", s.authn(s.handleMetaBackup))
	mux.HandleFunc("/api/v1/resolve", s.authn(s.handleResolve))
	mux.HandleFunc("/api/v1/auth/login", s.handleLogin)
	mux.HandleFunc("/api/v1/auth/tokens", s.authn(s.handleTokens))                 // PAT mint/list (docs/gateway/authorization.md §6)
	mux.HandleFunc("/api/v1/auth/tokens/", s.authn(s.handleTokens))                // DELETE /<hash> revoke
	mux.HandleFunc("/api/v1/auth/ssh-keys", s.authn(s.handleSSHKeys))              // user ssh keys (docs/gateway/authorization.md §7a)
	mux.HandleFunc("/api/v1/auth/password", s.authn(s.handlePassword))             // password self-service (docs/gateway/authorization.md §2a)
	mux.HandleFunc("/api/v1/auth/reset-password", s.authn(s.handleResetPassword))  // admin reset → random password + must-change (§2a)
	mux.HandleFunc("/api/v1/auth/whoami", s.authn(s.handleWhoami))                 // identity + must-change bit (the web tier's session face)
	mux.HandleFunc("/api/v1/auth/sso/providers", s.handleSsoProviders)             // the identity providers (anonymous; the login page asks)
	mux.HandleFunc("/api/v1/auth/sso/session", s.handleSsoSession)                 // sign-in through a provider (anonymous; §8g)
	mux.HandleFunc("/api/v1/auth/sso/identities", s.handleSsoIdentities)           // bind a ticket's person to an account (password proves it)
	mux.HandleFunc("/api/v1/auth/sso/identities/", s.authn(s.handleSsoIdentities)) // DELETE /<provider> unbinds
	mux.HandleFunc("/api/v1/notify", s.authn(s.handleNotifyList))                  // the notification queue's recent rows (administrators)
	mux.HandleFunc("/api/v1/notify/test", s.authn(s.handleNotifyTest))             // queue a test message to the caller
	mux.HandleFunc("/api/v1/notify/requeue", s.authn(s.handleNotifyRequeue))       // dead rows back to the queue (administrators)
	mux.HandleFunc("/api/v1/me/avatar", s.authn(s.handleMyAvatar))                 // self-service avatar (the profile page's upload)
	mux.HandleFunc("/api/v1/users/", s.authn(s.handleUserAvatar))                  // GET /api/v1/users/<name>/avatar (the console's per-name lookup)
	mux.HandleFunc("/api/v1/diff", s.authn(s.handleDiff))                          // path diff (docs/project/roadmap.md M2)
	mux.HandleFunc("/api/v1/blame", s.authn(s.handleBlame))                        // recursive blame (docs/project/roadmap.md M3)
	s.registerContract(mux)                                                        // /api/v1/openapi.json — the contract, anonymous (api/README.md)
	// A path under /api/v1 that no operation owns answers the envelope's
	// NOT_FOUND. Without this the mux fell through to whatever serves "/":
	// in banyand the root banner, a 200 that `banyan api` took for an answer.
	mux.HandleFunc("/api/v1/", notFound)
}

// notFound is what an unknown API path answers, whatever plane embeds the
// server: a failure a client can branch on.
func notFound(w http.ResponseWriter, _ *http.Request) {
	writeErr(w, http.StatusNotFound, "NOT_FOUND", "no such endpoint")
}

// authn wraps a handler with the authentication requirement (no-op without
// an Auth service).
func (s *Server) authn(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.Auth != nil && s.Auth.Identify(r).Anonymous() {
			w.Header().Set("WWW-Authenticate", `Basic realm="banyan"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// handleLogin verifies credentials for the web service (docs/gateway/authorization.md §5): the
// single-source check against the wired policy — the session layer lives in
// the web tier, the password table never leaves the server.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if s.Auth == nil {
		writeErr(w, http.StatusNotImplemented, "AUTH_DISABLED", "authorization is off")
		return
	}
	check := r.Clone(r.Context())
	check.Header.Set("Authorization",
		"Basic "+base64.StdEncoding.EncodeToString([]byte(req.User+":"+req.Password)))
	if s.Auth.Identify(check).Anonymous() {
		writeErr(w, http.StatusUnauthorized, "INVALID_CREDENTIALS", "wrong user or password")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": req.User, "mustChange": s.mustChangeOf(r, req.User)})
}

// predates the endpoint answers 404 = proto 1 (JSON + v1 frames only);
// this server advertises proto 2 and its feature set so clients cache the
// negotiation and never pay version trial round trips. Features are
// additive strings; clients must treat unknown ones as ignorable.
// Anonymous BY DESIGN: login itself needs the broadcast (which SSH address,
// which web console) before any credential exists.
func (s *Server) handleProto(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{
		"proto":    2,
		"server":   "banyand",
		"features": []string{"fetch-trees-bin2", "objects-frame", "objects-batch"},
	}
	if s.SSHAddr != "" {
		out["ssh"] = s.SSHAddr
	}
	if s.WebURL != "" {
		out["web"] = s.WebURL
	}
	writeJSON(w, http.StatusOK, out)
}

// handleCLISession: POST /api/v1/auth/cli-session — mints a short-lived
// session credential for the CALLER's identity (docs/gateway/authorization.md
// §6a). The web console's /cli-auth approval calls this with the logged-in
// user's injected credentials; the SSH path mints server-side instead
// (gitwire's banyan-auth exec). Scope is write — sessions never administer,
// and minting one is a write-rank act: a read-scoped credential must not be
// able to upgrade itself here (credentials only ever narrow).
func (s *Server) handleCLISession(w http.ResponseWriter, r *http.Request) {
	if s.Auth == nil {
		writeErr(w, http.StatusNotImplemented, "AUTH_DISABLED", "authorization is off")
		return
	}
	id := s.Auth.Identify(r)
	if id.Anonymous() {
		w.Header().Set("WWW-Authenticate", `Basic realm="banyan"`)
		writeErr(w, http.StatusUnauthorized, "UNAUTHENTICATED", "login first")
		return
	}
	if !s.requireWriteRank(w, r) {
		return
	}
	reg, ok := s.Meta.(meta.TokenRegistry)
	if !ok {
		writeErr(w, http.StatusNotImplemented, "NO_TOKEN_REGISTRY", "this deployment owns no token registry")
		return
	}
	var req struct {
		Label string `json:"label"` // optional device name — revocable per machine
	}
	if r.Body != nil { // decodeBody would 400 an empty body; unlabeled stays legal
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req)
	}
	plain, info, err := auth.MintSession(r.Context(), reg, id.User, auth.SessionTTL, time.Now(), req.Label)
	if err != nil {
		writeServiceErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"token": plain, "user": info.User, "expires": info.Expires})
}
