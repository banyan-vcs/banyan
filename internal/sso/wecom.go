package sso

import (
	"context"
	"strconv"

	"github.com/banyan-vcs/banyan/internal/wecom"
)

// WeCom wraps a WeCom app's client as the service's connector.
func WeCom(c *wecom.Client) Connector { return wecomConnector{c} }

type wecomConnector struct{ c *wecom.Client }

// identity ignores the redirect and the verifier: the provider's sign-in
// takes neither.
func (w wecomConnector) identity(ctx context.Context, code, _, _ string) (Identity, error) {
	m, err := w.c.Identity(ctx, code)
	if err != nil {
		return Identity{}, classified(err, wecom.Platform)
	}
	return wecomIdentity(m), nil
}

// wecomIdentity is a member's profile in the service's terms. The account
// name is the binding key and, at once, the address an app message reaches
// the member at: the provider has one id for both.
func wecomIdentity(m wecom.Member) Identity {
	return Identity{
		Key: m.UserID, Address: m.UserID, Name: m.Name,
		Sources: []Source{{"userid", m.UserID}, {"alias", m.Alias}, {"name", m.Name}},
	}
}

func (w wecomConnector) authorizeURL() string { return wecom.LoginEndpoint }
func (w wecomConnector) clientID() string     { return w.c.CorpID }
func (w wecomConnector) agentID() string      { return strconv.FormatInt(w.c.AgentID, 10) }
func (w wecomConnector) secret() string       { return w.c.CorpSecret }
