// user.go — the user family over the JSON API (docs/client/cli.md §5b):
// the caller's own password and avatar, the identity providers their
// account may bind (sso.go), and the administrator's reset of another
// account's. No repository is involved; the server comes from --server,
// BANYAN_SERVER, the workspace or the default host, and the credential is
// whatever the client already holds.
package cli

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/banyan-vcs/banyan/internal/apitypes"
)

// maxAvatarURL is the avatar string's bound on the contract (an account's
// avatar_url is sized to it on every backend).
const maxAvatarURL = 4000

func newUserCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	parent := &cobra.Command{
		Use:   "user",
		Short: "accounts: your own password, avatar and identities, or an admin's reset",
		RunE: familyRun(stderr,
			"user: want password | avatar [name] | sso ls|link|unlink | reset-password <name>",
			"user: unknown subcommand %q (want password, avatar, sso, reset-password)"),
	}
	parent.AddCommand(
		newUserPasswordCmd(wsRoot, stdout, stderr),
		newUserAvatarCmd(wsRoot, stdout, stderr),
		newUserSSOCmd(wsRoot, stdout, stderr),
		newUserResetCmd(wsRoot, stdout, stderr),
	)
	return parent
}

// newUserPasswordCmd is `user password`: the caller's own. The current
// password is re-verified by the server, never assumed from the session,
// so it is asked for here too. A flag left out is prompted for on the
// terminal; without a terminal the flags are the only way.
func newUserPasswordCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var current, next string
	cmd := &cobra.Command{
		Use:   "password",
		Short: "change your own password",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			cur, err := readSecret(stderr, "current password: ", current, "--current")
			if err != nil {
				return &exitError{cmdErr(stderr, err)}
			}
			nxt, err := readSecret(stderr, "new password: ", next, "--next")
			if err != nil {
				return &exitError{cmdErr(stderr, err)}
			}
			if len(nxt) < 8 {
				return &exitError{usageErr(stderr, "user password: the new password is %d characters; 8 at least", len(nxt))}
			}
			return execAPI(wsRoot, false, stdout, stderr, nil, func(r *remote, out output, _ []string) error {
				return r.callJSON(out, http.MethodPost, "/api/v1/auth/password",
					apitypes.ChangePasswordRequest{Current: cur, Next: nxt}, nil, func() {
						fmt.Fprintln(out.stdout, "password changed")
					})
			})
		},
	}
	cmd.Flags().StringVar(&current, "current", "", "the current password (default: prompted; a flag is visible in the process list)")
	cmd.Flags().StringVar(&next, "next", "", "the new password, 8 characters at least (default: prompted)")
	return cmd
}

// readSecret is a password from its flag, or from the terminal when the
// flag was left out. Without a terminal there is nothing to read, and
// the flag is required.
func readSecret(stderr io.Writer, prompt, flag, flagName string) (string, error) {
	if flag != "" {
		return flag, nil
	}
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", &usageError{fmt.Sprintf("user password: %s is required without a terminal to prompt on", flagName)}
	}
	fmt.Fprint(stderr, prompt)
	line, err := term.ReadPassword(fd)
	fmt.Fprintln(stderr)
	if err != nil {
		return "", fmt.Errorf("reading the password: %w", err)
	}
	return string(line), nil
}

// newUserAvatarCmd is `user avatar [name]`: an account's avatar as a
// data:image/ or https:// URL, empty when it keeps the name-initial
// default. Without a name it is the caller's own, looked up silently so
// --json stays one answer. `avatar set` is its subcommand, the way
// `repo member` carries `add`: an account named set is not reachable as
// a positional.
func newUserAvatarCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	avatar := &cobra.Command{
		Use:   "avatar [name]",
		Short: "an account's avatar URL; empty is the name-initial default",
		Args:  cobra.MaximumNArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			name := ""
			if len(args) == 1 {
				name = args[0]
			} else {
				var me apitypes.WhoamiResponse
				if _, err := r.client.call(http.MethodGet, "/api/v1/auth/whoami", nil, &me); err != nil {
					return err
				}
				name = me.User
			}
			var res apitypes.AvatarResponse
			return r.callJSON(out, http.MethodGet, "/api/v1/users/"+url.PathEscape(name)+"/avatar", nil, &res, func() {
				fmt.Fprintf(out.stdout, "%s\t%s\n", res.User, res.AvatarUrl)
			})
		}),
	}
	avatar.AddCommand(newUserAvatarSetCmd(wsRoot, stdout, stderr))
	return avatar
}

// newUserAvatarSetCmd is `user avatar set [url]`: the caller's own.
// Without a URL it goes back to the name-initial default; - reads the URL
// from stdin, where a data: URL is easier to hand over than on a command
// line. Only an account with a row in the account table has an avatar: one
// that lives in the deployment's config file answers 404 and keeps the
// default.
func newUserAvatarSetCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "set [url]",
		Short: "set your own avatar; without a URL, back to the default",
		Args:  cobra.MaximumNArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			avatar := ""
			if len(args) == 1 {
				avatar = args[0]
			}
			if avatar == "-" {
				data, err := io.ReadAll(os.Stdin)
				if err != nil {
					return fmt.Errorf("stdin: %w", err)
				}
				avatar = strings.TrimSpace(string(data))
			}
			if err := checkAvatar(avatar); err != nil {
				return &usageError{"user avatar set: " + err.Error()}
			}
			var res apitypes.AvatarResponse
			return r.callJSON(out, http.MethodPut, "/api/v1/me/avatar",
				apitypes.SetMyAvatarRequest{AvatarUrl: &avatar}, &res, func() {
					if res.AvatarUrl == "" {
						fmt.Fprintf(out.stdout, "cleared %s's avatar\n", res.User)
					} else {
						fmt.Fprintf(out.stdout, "%s's avatar set\n", res.User)
					}
				})
		}),
	}
}

// checkAvatar judges an avatar the way the server does, so a wrong shape
// is a usage error here and nothing is sent.
func checkAvatar(avatar string) error {
	if avatar != "" && !strings.HasPrefix(avatar, "data:image/") && !strings.HasPrefix(avatar, "https://") {
		return errors.New("want a data:image/ or https:// URL, or nothing to clear")
	}
	if len(avatar) > maxAvatarURL {
		return fmt.Errorf("%d characters, %d at most: resize the image", len(avatar), maxAvatarURL)
	}
	return nil
}

// newUserResetCmd is `user reset-password`: a server-side admin act. The
// fresh random password prints exactly once; the account then owes a
// self-chosen password at its next web login (docs/gateway/authorization.md
// §2a — the admin hands over a secret neither of you keeps).
func newUserResetCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "reset-password <name>",
		Short: "admin: reset one account (random password, shown once)",
		Args:  cobra.ExactArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			var reset apitypes.ResetPasswordResponse
			return r.callJSON(out, http.MethodPost, "/api/v1/auth/reset-password",
				apitypes.ResetPasswordRequest{User: args[0]}, &reset, func() {
					fmt.Fprintf(out.stdout, "%s's new password (shown once): %s\n", reset.User, reset.Password)
					fmt.Fprintln(out.stdout, "the account must choose its own password at the next login")
				})
		}),
	}
}
