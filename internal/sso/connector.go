package sso

// The providers' common face. A connector talks to one kind of provider
// and hands over what it vouched for in the service's own terms; the rest
// of the sign-in never hears of a provider again. Two connectors exist:
// feishu.go and wecom.go.

import (
	"context"
	"fmt"

	"github.com/banyan-vcs/banyan/internal/imclient"
)

// classified sorts a provider's failure: what may come out differently on
// a retry — no answer, a 5xx, a rate limit — is unreachability; everything
// else, a refused code or somebody the provider would not name, is a
// refusal. The platform is the client package's own reading of its errors.
func classified(err error, p imclient.Platform) error {
	if p.Transient(err) {
		return fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	return fmt.Errorf("%w: %v", ErrDenied, err)
}

// The kinds of provider the service knows; each names a connector.
const (
	KindFeishu = "feishu"
	KindWeCom  = "wecom"
)

// Identity is who a provider vouched for, in the service's terms.
type Identity struct {
	// Key is the provider's stable id for the person: what the binding is
	// keyed by.
	Key string
	// Address is where the provider's app reaches them with a message;
	// empty when the provider offers none.
	Address string
	// Name is what the provider shows for them.
	Name string
	// Sources are the profile fields a new account may take its name from,
	// best first, each tagged by its origin — user_id, email, name, alias,
	// open_id. username_from hoists one by its tag; the tags a kind's
	// configuration takes are among what its connector offers first
	// (config.UsernameSources, pinned by connector_test.go).
	Sources []Source
}

// Source is one profile field a user name may come from.
type Source struct {
	From  string `json:"f"`
	Value string `json:"v"`
}

// Connector talks to one provider: it trades a login code for an Identity,
// names the provider's authorize page and client id for the listing, and
// holds the secret that signs the tickets. Its errors are the service's:
// ErrUnreachable for what may come out differently on a retry, ErrDenied
// for everything else.
type Connector interface {
	identity(ctx context.Context, code, redirectURI, verifier string) (Identity, error)
	authorizeURL() string
	clientID() string
	// agentID is the WeCom app's id, "" for the others: the web tier puts
	// it on the sign-in URL of that provider.
	agentID() string
	secret() string
}
