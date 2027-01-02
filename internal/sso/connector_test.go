package sso

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/banyan-vcs/banyan/internal/config"
	"github.com/banyan-vcs/banyan/internal/feishu"
	"github.com/banyan-vcs/banyan/internal/wecom"
)

// TestConfiguredSourcesAreOffered pins the configuration's username_from
// values to the connectors: every value a kind's configuration takes is a
// tag its connector puts on a full profile. A value nothing offered would
// be named in the config and quietly never used. The reverse is not
// required — a connector may offer a last resort the configuration does
// not let come first.
func TestConfiguredSourcesAreOffered(t *testing.T) {
	profiles := map[string]Identity{
		KindFeishu: feishuIdentity(feishu.User{UserID: "u", Email: "e@example.com", EnterpriseEmail: "e2@example.com", Name: "n", EnName: "n2", OpenID: "o", UnionID: "un"}),
		KindWeCom:  wecomIdentity(wecom.Member{UserID: "u", Name: "n", Alias: "a"}),
	}
	for kind, who := range profiles {
		offered := map[string]bool{}
		for _, s := range who.Sources {
			offered[s.From] = true
		}
		for _, name := range config.UsernameSources(kind) {
			assert.True(t, offered[name], "username_from %s: the %s connector offers no such source", name, kind)
		}
	}
}
