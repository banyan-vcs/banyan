package main

// The identity-provider sign-in's wiring
// (docs/gateway/authorization.md §8g): the providers from the config over
// the three tables of the metadata plane they stand on — and nothing when
// a table is missing, in which case the API answers 501 there, as it does
// without the token registry.

import (
	"log"
	"strings"

	"github.com/banyan-vcs/banyan/internal/config"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/sso"
)

// wireSSO builds the sign-in service over the providers' clients (the
// ones the app sinks share, providers.go). The log line names the
// providers and nothing of their secrets.
func wireSSO(cfg *config.Config, ms meta.MetaStore, clients *providerClients) *sso.Service {
	identities, hasIdentities := ms.(meta.IdentityStore)
	users, hasUsers := ms.(meta.UserStore)
	tokens, hasTokens := ms.(meta.TokenRegistry)
	var missing []string
	for _, table := range []struct {
		name string
		ok   bool
	}{
		{"identity table", hasIdentities},
		{"account table", hasUsers},
		{"token registry", hasTokens},
	} {
		if !table.ok {
			missing = append(missing, table.name)
		}
	}
	if len(missing) > 0 {
		log.Printf("auth: sso not wired: the metadata plane has no %s", strings.Join(missing, ", "))
		return nil
	}
	providers := make([]sso.Provider, 0, len(cfg.Auth.SSO))
	ids := make([]string, 0, len(cfg.Auth.SSO))
	for _, p := range cfg.Auth.SSO {
		ids = append(ids, p.ID)
		providers = append(providers, sso.Provider{
			ID: p.ID, Kind: p.Kind, Label: p.Label, AutoRegister: p.AutoRegister,
			UsernameFrom: p.UsernameFrom, Scopes: p.Scopes,
			Client: clients.feishu[p.ID],
		})
	}
	log.Printf("auth: sso providers %s (the provider's word → an account → a banyan session)", strings.Join(ids, ", "))
	// A new account never takes the name of one that lives in the config
	// file: it would shadow it.
	configUsers := map[string]bool{}
	for name := range cfg.Auth.Users {
		configUsers[name] = true
	}
	// The config's administrators keep their rank when they sign in this
	// way, as over a password.
	configAdmins := map[string]bool{}
	for _, name := range cfg.Auth.Admins {
		configUsers[name] = true
		configAdmins[name] = true
	}
	return &sso.Service{
		Providers: providers, Identities: identities, Users: users, Tokens: tokens,
		ConfigUsers: configUsers, ConfigAdmins: configAdmins,
	}
}
