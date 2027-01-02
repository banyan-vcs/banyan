package sso

import (
	"context"
	"strings"

	"github.com/banyan-vcs/banyan/internal/feishu"
)

// Feishu wraps a Feishu app's client as the service's connector.
func Feishu(c *feishu.Client) Connector { return feishuConnector{c} }

type feishuConnector struct{ c *feishu.Client }

func (f feishuConnector) identity(ctx context.Context, code, redirectURI, verifier string) (Identity, error) {
	tok, err := f.c.ExchangeCode(ctx, code, redirectURI, verifier)
	if err != nil {
		return Identity{}, classified(err, feishu.Platform)
	}
	u, err := f.c.UserInfo(ctx, tok.AccessToken)
	if err != nil {
		return Identity{}, classified(err, feishu.Platform)
	}
	return feishuIdentity(u), nil
}

func (f feishuConnector) authorizeURL() string { return f.c.AuthorizeURL() }
func (f feishuConnector) clientID() string     { return f.c.AppID }
func (f feishuConnector) agentID() string      { return "" }
func (f feishuConnector) secret() string       { return f.c.AppSecret }

// feishuIdentity is a Feishu profile in the service's terms. The binding
// key is the union_id — the id that is the same across one developer's
// apps — with the app's own open_id as the fallback; the address is the
// open_id, which is what the app's bot writes to.
func feishuIdentity(u feishu.User) Identity {
	key := u.UnionID
	if key == "" {
		key = u.OpenID
	}
	return Identity{
		Key: key, Address: u.OpenID, Name: u.Name,
		Sources: []Source{
			{"user_id", u.UserID},
			{"email", addressLocal(u.Email)},
			{"email", addressLocal(u.EnterpriseEmail)},
			{"name", u.Name},
			{"name", u.EnName},
			{"open_id", u.OpenID},
		},
	}
}

// addressLocal is the part of a mail address before the @.
func addressLocal(addr string) string {
	local, _, _ := strings.Cut(addr, "@")
	return local
}
