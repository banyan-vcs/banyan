// Package clusterauth is how the roles of one cluster recognize each other
// on the surfaces no client is meant to reach: the refs service's meta RPC,
// health and policy surfaces, and a storage node's pack warehouse
// (docs/storage/ha.md §2). The roles share one credential (docs/storage/ha.md
// §9): a call carries it, and the role that serves the surface admits
// nothing without it.
package clusterauth

import (
	"crypto/subtle"
	"net/http"
	"strings"
)

// Token is the shared credential. An empty token stands aside on both ends
// — nothing is asked, nothing is carried — which is dev mode's explicit
// opt-out: the production posture refuses to start a cluster role without
// one (internal/config).
type Token string

const bearer = "Bearer "

// Sign stamps req with the token. An empty token stamps nothing.
func (t Token) Sign(req *http.Request) {
	if t != "" {
		req.Header.Set("Authorization", bearer+string(t))
	}
}

// presented reports whether req carries exactly the token.
func (t Token) presented(r *http.Request) bool {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), bearer)
	return ok && subtle.ConstantTimeCompare([]byte(got), []byte(t)) == 1
}

// Guard admits to next only a request that carries the token; every other
// caller is refused before the role sees the request. An empty token guards
// nothing.
func (t Token) Guard(next http.Handler) http.Handler {
	if t == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !t.presented(r) {
			w.Header().Set("WWW-Authenticate", bearer+`realm="banyan"`)
			http.Error(w, "cluster token required (internal_token)", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Transport is what a cluster client sends through: base (the default
// transport when nil), every request signed. The token is read as each
// request leaves, so a client may be built before its token is set.
func Transport(tok *Token, base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return &signingTransport{tok: tok, base: base}
}

type signingTransport struct {
	tok  *Token
	base http.RoundTripper
}

// RoundTrip signs a copy of the request: the caller's request stays as it
// built it, as a round tripper promises.
func (s *signingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if *s.tok == "" {
		return s.base.RoundTrip(req)
	}
	signed := req.Clone(req.Context())
	(*s.tok).Sign(signed)
	return s.base.RoundTrip(signed)
}
