package main

// One client per identity provider (docs/gateway/authorization.md §8g,
// docs/gateway/service-api.md §3.4). The sign-in and the app sinks talk to
// the same application — the bot is the app people bound their identity
// through — so they share its client: the app credential is fetched and
// cached once, whoever asks.

import (
	"context"

	"github.com/banyan-vcs/banyan/internal/config"
	"github.com/banyan-vcs/banyan/internal/feishu"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/rpc"
	"github.com/banyan-vcs/banyan/internal/sso"
	"github.com/banyan-vcs/banyan/internal/wecom"
)

// providerClients holds the auth.sso providers' clients, by provider id.
type providerClients struct {
	feishu map[string]*feishu.Client
	wecom  map[string]*wecom.Client
}

// newProviderClients builds a client for every configured provider, of the
// kind the provider is, pointed at the configured origin. The config's
// validation refuses any other kind before this runs.
func newProviderClients(cfg *config.Config) *providerClients {
	c := &providerClients{feishu: map[string]*feishu.Client{}, wecom: map[string]*wecom.Client{}}
	for _, p := range cfg.Auth.SSO {
		switch p.Kind {
		case sso.KindFeishu:
			c.feishu[p.ID] = feishu.New(p.AppID, p.AppSecret, p.BaseURL)
		case sso.KindWeCom:
			c.wecom[p.ID] = wecom.New(p.CorpID, p.CorpSecret, p.AgentID, p.BaseURL)
		}
	}
	return c
}

// wireProviders stands the sign-in and the chat sinks on the providers'
// clients, whatever auth mode the gateway runs: a chat sink asks for no
// mode — a webhook reaches a group from a deployment that signs in through
// an upstream console, or does not sign in at all. The worker drains until
// the context ends; the card links close when the returned stop is called —
// a no-op when none were dialed.
func wireProviders(ctx context.Context, cfg *config.Config, ms meta.MetaStore, api *rpc.Server) func() {
	clients := newProviderClients(cfg)
	if len(cfg.Auth.SSO) > 0 {
		api.SSO = wireSSO(cfg, ms, clients)
	}
	stop := func() {}
	if len(cfg.Notify.Sinks) > 0 {
		// The handlers queue; the worker drains until the process ends.
		if emitter, worker := wireNotify(cfg, ms, clients); emitter != nil {
			api.Notify = emitter
			go func() { _ = worker.Run(ctx) }()
			// The long link dials out and listens for nothing; the cards'
			// buttons answer over it until stop is called.
			stop = startCardLinks(ctx, cfg, ms, api).close
		}
	}
	return stop
}

// connector is a provider's client as the sign-in's connector. The
// config's validation refuses any other kind before this runs.
func (c *providerClients) connector(p config.SSOProvider) sso.Connector {
	switch p.Kind {
	case sso.KindFeishu:
		return sso.Feishu(c.feishu[p.ID])
	case sso.KindWeCom:
		return sso.WeCom(c.wecom[p.ID])
	}
	return nil
}
