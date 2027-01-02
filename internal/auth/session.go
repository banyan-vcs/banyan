// Session credentials (docs/gateway/authorization.md §6a): short-lived
// tokens minted ONLY programmatically — an SSH public-key authentication
// (the `banyan-auth` exec), an authenticated web-console approval, or the
// external-identity login (§8g). No operator-minted permanent PATs on this
// path: the TTL bounds exposure, the registry keeps revocation, and the
// CLI refreshes by re-authenticating (SSH silently, the web flow on demand).
package auth

import (
	"context"
	"time"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/tokenid"
)

// SessionTTL is the default session credential lifetime. Long enough for a
// working day, short enough that a leaked credential is a bounded incident.
const SessionTTL = 12 * time.Hour

// MintSession issues one short-lived session credential for user. label
// ("" = none) names the device — "cli-session:laptop42" instead of an
// anonymous "cli-session" — so an admin can revoke ONE lost machine, not
// the user's every session. The plaintext exists exactly once at mint (the
// registry stores its sha256); scope is write — sessions fetch, push and
// commit, but never administer. Every mint also sweeps the registry's
// expired rows (sessions mint on every re-auth; without a sweep the table
// grows forever).
func MintSession(ctx context.Context, tokens meta.TokenRegistry, user string, ttl time.Duration, now time.Time, label string) (string, meta.TokenInfo, error) {
	return MintSessionAs(ctx, tokens, user, meta.ScopeWrite, ttl, now, "cli-session", label)
}

// MintSessionAs is MintSession with the scope and the token name spelled
// out: the external-identity login mints "web-session:<provider>" at the
// scope of the account it signed in — an administrator's session
// administers, anyone else's writes.
func MintSessionAs(ctx context.Context, tokens meta.TokenRegistry, user, scope string, ttl time.Duration, now time.Time, name, label string) (string, meta.TokenInfo, error) {
	plain, err := meta.NewTokenPlaintext()
	if err != nil {
		return "", meta.TokenInfo{}, err
	}
	if l := sanitizeLabel(label); l != "" {
		name += ":" + l
	}
	info := meta.TokenInfo{
		Hash:    tokenid.Hash(plain),
		User:    user,
		Name:    name,
		Scope:   scope,
		Expires: now.Add(ttl).Unix(),
		Created: now.Unix(),
	}
	if err := tokens.PutToken(ctx, info); err != nil {
		return "", meta.TokenInfo{}, err
	}
	_, _ = tokens.DeleteExpiredTokens(ctx, now.Unix()) // best-effort hygiene
	return plain, info, nil
}

// sanitizeLabel keeps device labels to the file-name-safe alphabet (they
// surface in token listings and the web console) and caps their length.
func sanitizeLabel(label string) string {
	out := make([]rune, 0, 32)
	for _, r := range label {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			out = append(out, r)
		}
		if len(out) == 32 {
			break
		}
	}
	return string(out)
}
