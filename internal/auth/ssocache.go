// The validated-token cache the SSO policies share (docs/gateway/
// authorization.md §8c, §8d): GitLabSSO and MultiSSO used to keep the same
// two maps each — token hash → validation, username → admin until — with
// no bound on either. Entries are TTL'd (negatives included: a token a
// provider rejects costs one probe per TTL, never one per request), and
// the maps are bounded on the credentialCache pattern (passwords.go):
// tokens are attacker-visible credentials, so a stream of distinct values
// must not grow the process without end; a reset only costs re-validation,
// never correctness.
package auth

import (
	"sync"
	"time"
)

// ssoCacheCap bounds each map; a full map resets rather than grows.
const ssoCacheCap = 4096

// ssoCache is the shared session store behind the SSO policies. All
// methods are safe for concurrent use.
type ssoCache struct {
	mu      sync.Mutex
	byToken map[string]ssoEntry  // (provider-qualified) sha256(token) → validation
	admins  map[string]time.Time // username → admin until
}

// ssoEntry is one cached validation, positive or negative.
type ssoEntry struct {
	id      Identity
	admin   bool
	ok      bool
	expires time.Time
}

// get answers the cached validation for key; ok=false when absent or
// expired (an expired entry is dropped here rather than lingering until
// its key is validated again).
func (c *ssoCache) get(key string, now time.Time) (ssoEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.byToken[key]
	if !ok {
		return ssoEntry{}, false
	}
	if !now.Before(e.expires) {
		delete(c.byToken, key)
		return ssoEntry{}, false
	}
	return e, true
}

// put stores a validation and its admin consequence (a validated admin
// holds the flag until the entry expires; a validated non-admin clears a
// lapsed flag eagerly).
func (c *ssoCache) put(key string, e ssoEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.byToken) >= ssoCacheCap {
		c.byToken = make(map[string]ssoEntry)
	}
	if c.byToken == nil {
		c.byToken = make(map[string]ssoEntry)
	}
	c.byToken[key] = e
	if !e.ok {
		return
	}
	if len(c.admins) >= ssoCacheCap {
		c.admins = make(map[string]time.Time)
	}
	if c.admins == nil {
		c.admins = make(map[string]time.Time)
	}
	if e.admin {
		c.admins[e.id.User] = e.expires
	} else {
		delete(c.admins, e.id.User)
	}
}

// adminUntil answers when user's admin flag lapses (the zero time when
// there is none).
func (c *ssoCache) adminUntil(user string) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.admins[user]
}
