package auth

import (
	"fmt"
	"testing"
)

// P3: the SSO session caches are bounded. Every validation result —
// negatives included — used to be cached forever, so a stream of distinct
// tokens (each a failed probe against a provider that is not there) grew
// the process without end.
func TestSSOSessionCacheBounded(t *testing.T) {
	p := NewGitLabSSO("http://127.0.0.1:1") // nothing listens: every token caches as a negative
	for i := 0; i < ssoCacheCap+500; i++ {
		p.Identify(bearerReq(fmt.Sprintf("token-%d", i)))
	}
	if got := len(p.sessions.byToken); got > ssoCacheCap {
		t.Fatalf("gitlab sso cache grew to %d entries (cap %d)", got, ssoCacheCap)
	}

	m := &MultiSSO{Providers: []SSOProvider{{ID: "gl", Kind: SSOKindGitLab, URL: "http://127.0.0.1:1"}}}
	for i := 0; i < ssoCacheCap+500; i++ {
		m.Identify(bearerReq(fmt.Sprintf("token-%d", i)))
	}
	if got := len(m.sessions.byToken); got > ssoCacheCap {
		t.Fatalf("multi sso cache grew to %d entries (cap %d)", got, ssoCacheCap)
	}

	// The bound must not disturb the answers: a token cached before the
	// reset still validates (or, as here, is re-probed and stays negative).
	if id := p.Identify(bearerReq("token-0")); !id.Anonymous() {
		t.Fatalf("bounded cache corrupted the negative answer: %+v", id)
	}
}

// C6: one cache type serves both SSO policies — GitLabSSO's session store
// is the same ssoCache MultiSSO keys by provider, so TTL and bound
// semantics live in exactly one shape (a compile-time statement).
func TestSSOSharedCacheShape(t *testing.T) {
	var _ = GitLabSSO{sessions: ssoCache{}}
	var _ = MultiSSO{sessions: ssoCache{}}
}
