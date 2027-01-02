// sso.go — the user family's identity-provider commands over the JSON API
// (docs/client/cli.md §5b, docs/gateway/authorization.md §8g): what is
// configured and what the caller's account has bound, the console page
// that binds one, and the unbind. Binding is a browser round trip — the
// provider's word is the credential — so `link` names where to go instead
// of going there.
package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	"github.com/banyan-vcs/banyan/internal/apitypes"
)

func newUserSSOCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	parent := &cobra.Command{
		Use:   "sso",
		Short: "identity providers: what your account has bound, where to bind one, unbind",
		RunE: familyRun(stderr,
			"user sso: want ls | link <provider> | unlink <provider>",
			"user sso: unknown subcommand %q (want ls, link, unlink)"),
	}
	parent.AddCommand(
		newUserSSOLsCmd(wsRoot, stdout, stderr),
		newUserSSOLinkCmd(wsRoot, stdout, stderr),
		newUserSSOUnlinkCmd(wsRoot, stdout, stderr),
	)
	return parent
}

// newUserSSOLsCmd is `user sso ls`: one line per provider the gateway
// fronts, and — read from whoami, so the caller sees their own state —
// the name the provider has for them there, or a dash when unbound; a
// whoami that fails is the command's error, not a column of dashes. Under
// --json the listing is the one answer, as the server sent it.
func newUserSSOLsCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "ls",
		Short: "the identity providers, and which of them your account has bound",
		Args:  cobra.NoArgs,
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, _ []string) error {
			bound := map[string]string{}
			if !out.machine() {
				var me apitypes.WhoamiResponse
				if _, err := r.client.call(http.MethodGet, "/api/v1/auth/whoami", nil, &me); err != nil {
					return err
				}
				for _, id := range me.Identities {
					bound[id.Provider] = id.Name
				}
			}
			var list apitypes.ListSsoProvidersResponse
			return r.callJSON(out, http.MethodGet, "/api/v1/auth/sso/providers", nil, &list, func() {
				if len(list.Providers) == 0 {
					fmt.Fprintln(out.stdout, "no identity provider is configured")
					return
				}
				for _, p := range list.Providers {
					who := bound[p.Id]
					if who == "" {
						who = "-"
					}
					fmt.Fprintf(out.stdout, "%s\t%s\t%s\t%s\n", p.Id, p.Kind, p.Label, who)
				}
			})
		}),
	}
}

// newUserSSOLinkCmd is `user sso link <provider>`: the console page that
// binds the provider identity to the caller's account. The browser has to
// be signed in there, so the command prints where to go — the advertised
// web console (web_url on /api/v1/proto), or the server itself where none
// is advertised and the console sits on the same origin. Under --json the
// answer is {provider, url}.
func newUserSSOLinkCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "link <provider>",
		Short: "bind an identity to your account: the page to open, signed in",
		Args:  cobra.ExactArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			var list apitypes.ListSsoProvidersResponse
			if _, err := r.client.call(http.MethodGet, "/api/v1/auth/sso/providers", nil, &list); err != nil {
				return err
			}
			ids := make([]string, 0, len(list.Providers))
			for _, p := range list.Providers {
				if p.Id == args[0] {
					return ssoLinkAnswer(r, out, p)
				}
				ids = append(ids, p.Id)
			}
			return &usageError{fmt.Sprintf("user sso link: no identity provider %q (configured: %s)", args[0], strings.Join(ids, ", "))}
		}),
	}
}

// ssoLinkAnswer words the link answer for one provider.
func ssoLinkAnswer(r *remote, out output, p apitypes.SsoProvider) error {
	base := r.server
	var proto apitypes.ProtoResponse
	if _, err := r.client.call(http.MethodGet, "/api/v1/proto", nil, &proto); err == nil && proto.Web != nil {
		if web := strings.TrimSpace(*proto.Web); web != "" {
			base = web
		}
	}
	target := strings.TrimSuffix(base, "/") + "/api/auth/" + url.PathEscape(p.Id) + "/link"
	if out.machine() {
		return emitJSON(out, map[string]string{"provider": p.Id, "url": target})
	}
	var me apitypes.WhoamiResponse
	if _, err := r.client.call(http.MethodGet, "/api/v1/auth/whoami", nil, &me); err != nil {
		return err
	}
	name := p.Label
	if name == "" {
		name = p.Id
	}
	fmt.Fprintf(out.stdout, "open in a browser signed in as %s — it binds %s to that account:\n  %s\n", me.User, name, target)
	return nil
}

// newUserSSOUnlinkCmd is `user sso unlink <provider>`: drops the caller's
// bindings to the provider at the gateway.
func newUserSSOUnlinkCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "unlink <provider>",
		Short: "drop your account's binding to an identity provider",
		Args:  cobra.ExactArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			var res apitypes.UnlinkSsoIdentityResponse
			return r.callJSON(out, http.MethodDelete, "/api/v1/auth/sso/identities/"+url.PathEscape(args[0]), nil, &res, func() {
				fmt.Fprintf(out.stdout, "unlinked %s\n", args[0])
			})
		}),
	}
}
