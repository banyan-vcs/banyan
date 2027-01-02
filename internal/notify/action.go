// A card's button click, carried back over the long connection
// (docs/gateway/service-api.md §3.5): the person is the account bound to
// the app's open_id, the act is the button's value, and the answer is a
// toast — never an error, so one bad click never takes the link down.
package notify

import (
	"context"
	"errors"
	"fmt"

	"github.com/banyan-vcs/banyan/internal/meta"
)

// Approver is what the approve button asks for: the gate the API's own
// approve endpoint asks, then the approval itself. Its error is worded for
// the person who clicked.
type Approver interface {
	CardApprove(ctx context.Context, user, repo string, iid int64) error
}

// CardActions answers the clicks on one app's cards.
type CardActions struct {
	Provider string
	// Identities resolves the app-scoped open_id to the account bound
	// through this provider.
	Identities meta.IdentityStore
	Approver   Approver
	Log        func(format string, args ...any)
}

// approveValue is what the approve button carries: the act, the request
// it is about, and a version for the day the shape changes.
func approveValue(repo string, iid int64) map[string]any {
	return map[string]any{"v": 1, "a": "approve", "repo": repo, "iid": iid}
}

// approveTarget reads the approve button's value off the wire — which is
// where it always comes from, a number being a float by then.
func approveTarget(value map[string]any) (repo string, iid int64, ok bool) {
	if a, _ := value["a"].(string); a != "approve" {
		return "", 0, false
	}
	if v, _ := value["v"].(float64); v != 1 {
		return "", 0, false
	}
	repo, _ = value["repo"].(string)
	n, _ := value["iid"].(float64)
	iid = int64(n)
	if repo == "" || iid <= 0 {
		return "", 0, false
	}
	return repo, iid, true
}

// Handle answers one click with a toast: success, or an error saying what
// stood in the way — a value banyan does not know, an account not bound
// through this app, or the approval's own refusal.
func (c *CardActions) Handle(ctx context.Context, openID string, value map[string]any) (kind, text string) {
	repo, iid, ok := approveTarget(value)
	if !ok {
		return "error", "这张卡片上的动作 banyan 不认识 / banyan does not know this card's action"
	}
	id, err := c.Identities.IdentityByOpenID(ctx, c.Provider, openID)
	switch {
	case errors.Is(err, meta.ErrIdentityUnknown):
		return "error", fmt.Sprintf("先绑定账号再点 / bind your account first: banyan user sso link %s", c.Provider)
	case err != nil:
		c.logf("notify: a card click by %s: the binding could not be read: %v", openID, err)
		return "error", "查不到绑定 / the binding could not be read"
	}
	if err := c.Approver.CardApprove(ctx, id.User, repo, iid); err != nil {
		c.logf("notify: %s's approve of %s!%d from a card was refused: %v", id.User, repo, iid, err)
		return "error", err.Error()
	}
	c.logf("notify: %s approved %s!%d from a card", id.User, repo, iid)
	return "success", fmt.Sprintf("已批准 %s!%d / approved %s!%d", repo, iid, repo, iid)
}

func (c *CardActions) logf(format string, args ...any) {
	if c.Log != nil {
		c.Log(format, args...)
	}
}
