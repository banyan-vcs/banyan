package auth

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/banyan-vcs/banyan/internal/clusterauth"
)

// RemotePolicy serves the gateway role (docs/gateway/authorization.md §4): decisions run against
// a policy snapshot synced from the refs service — the cluster's policy
// source of truth — and cached briefly. The gateway never hand-rolls rules;
// it runs the same abstraction with synced state, so demo and cluster
// enforce identically. On sync failure the last snapshot stays in effect;
// with no snapshot every decision fails CLOSED (anonymous/denied).
type RemotePolicy struct {
	RefsURL string // refs service base URL (http://host:port)
	// Token is the credential the refs service asks of every caller on
	// that surface (internal/clusterauth); it rides both questions.
	Token clusterauth.Token
	HTTP  *http.Client

	mu   sync.Mutex
	snap *StaticPolicy
	at   time.Time
}

const policySyncTTL = 10 * time.Second

func NewRemotePolicy(refsURL string) *RemotePolicy {
	return &RemotePolicy{RefsURL: refsURL, HTTP: &http.Client{Timeout: 5 * time.Second}}
}

func (p *RemotePolicy) snapshot() *StaticPolicy {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.HTTP == nil {
		return p.snap // nothing to ask: the last known policy, or none
	}
	if p.snap != nil && time.Since(p.at) < policySyncTTL {
		return p.snap
	}
	req, err := http.NewRequest(http.MethodGet, p.RefsURL+"/internal/authz/policy", nil)
	if err != nil {
		return p.snap
	}
	p.Token.Sign(req)
	resp, err := p.HTTP.Do(req)
	if err != nil {
		return p.snap // keep the last known policy; nil = fail closed
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return p.snap
	}
	var snap StaticPolicy
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		return p.snap
	}
	if p.snap != nil {
		// Credentials verified against the previous snapshot stay verified.
		snap.verified.take(&p.snap.verified)
	}
	p.snap, p.at = &snap, time.Now()
	return p.snap
}

func (p *RemotePolicy) Identify(h *http.Request) Identity {
	if snap := p.snapshot(); snap != nil {
		return snap.Identify(h)
	}
	return Identity{} // no policy synced: anonymous (callers challenge)
}

func (p *RemotePolicy) IdentifyKey(user string, keyBlob []byte) Identity {
	if snap := p.snapshot(); snap != nil {
		return snap.IdentifyKey(user, keyBlob)
	}
	return Identity{} // no snapshot: fail closed
}

func (p *RemotePolicy) VisibleRefs(id Identity, repo string, refs []Ref) []Ref {
	if snap := p.snapshot(); snap != nil {
		return snap.VisibleRefs(id, repo, refs)
	}
	return nil
}

func (p *RemotePolicy) CanFetch(id Identity, repo, sub string) bool {
	snap := p.snapshot()
	return snap != nil && snap.CanFetch(id, repo, sub)
}

func (p *RemotePolicy) CanPush(id Identity, repo, sub, branch string) bool {
	snap := p.snapshot()
	return snap != nil && snap.CanPush(id, repo, sub, branch)
}

// CanAdmin (auth.AdminChecker): the snapshot's administrators. The snapshot
// is the whole static policy — the config table's admins ride it from the
// refs service — so the gateway answers the management question the way the
// all-in-one does, and the administrator's gates (repo management, the
// owner's tables, the first owner of a repository) hold there as they do
// everywhere. A gateway that has synced nothing admits no administrator:
// with no snapshot every decision fails closed. Until this answered, the
// gates saw a policy with no administrator question and let every
// authenticated writer through (docs/gateway/authorization.md §8e).
func (p *RemotePolicy) CanAdmin(id Identity, repo string) bool {
	snap := p.snapshot()
	return snap != nil && snap.CanAdmin(id, repo)
}
