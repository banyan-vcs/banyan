// user.go — the user family over the JSON API (docs/client/cli.md §5b):
// the caller's own password, and the administrator's reset of another
// account's. No repository is involved; the server comes from --server,
// BANYAN_SERVER, the workspace or the default host, and the credential is
// whatever the client already holds.
package cli

import (
	"fmt"
	"io"
	"net/http"
	"os"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/banyan-vcs/banyan/internal/apitypes"
)

func newUserCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	parent := &cobra.Command{
		Use:   "user",
		Short: "accounts: your own password, or an admin's reset",
		RunE: familyRun(stderr,
			"user: want password | reset-password <name>",
			"user: unknown subcommand %q (want password, reset-password)"),
	}
	parent.AddCommand(newUserPasswordCmd(wsRoot, stdout, stderr), newUserResetCmd(wsRoot, stdout, stderr))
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
			return apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, _ []string) error {
				if _, done, err := r.call(out, http.MethodPost, "/api/v1/auth/password",
					apitypes.ChangePasswordRequest{Current: cur, Next: nxt}, nil); err != nil || done {
					return err
				}
				fmt.Fprintln(out.stdout, "password changed")
				return nil
			})(nil, nil)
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
			res, done, err := r.call(out, http.MethodPost, "/api/v1/auth/reset-password", apitypes.ResetPasswordRequest{User: args[0]}, nil)
			if err != nil || done {
				return err
			}
			var reset apitypes.ResetPasswordResponse
			if err := res.decode(&reset); err != nil {
				return err
			}
			fmt.Fprintf(out.stdout, "%s's new password (shown once): %s\n", reset.User, reset.Password)
			fmt.Fprintln(out.stdout, "the account must choose its own password at the next login")
			return nil
		}),
	}
}
