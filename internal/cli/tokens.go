// tokens.go — the token and ssh-key families (docs/client/cli.md §5b): a
// user's own credentials on the server. No repository is involved. The
// server comes from --server, BANYAN_SERVER, the workspace or the default
// host, and the acting credential is whatever the client already holds —
// a stored session, BANYAN_TOKEN, or a clone URL's userinfo.
package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/banyan-vcs/banyan/internal/apitypes"
)

// scopes are the ceilings a token can be minted with, lowest first.
var scopes = []string{"read", "write", "admin"}

func newTokenCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	parent := &cobra.Command{
		Use:   "token",
		Short: "your personal access tokens: ls | create | revoke",
		Long: `Personal access tokens of the account you act as. create prints the
token on stdout exactly once — nothing else goes there, so a shell can
capture it:

    export BANYAN_TOKEN=$(banyan token create ci --expires-days 30)

A scope is a ceiling over what the account may do, never a bypass: read
fetches, write pushes and opens merge requests, admin is the account's
own rank. Minting needs a write credential, and the scope may not exceed
the caller's.`,
		RunE: familyRun(stderr,
			"token: want ls|create|revoke",
			"token: unknown subcommand %q (want ls, create, revoke)"),
	}
	var all bool
	list := &cobra.Command{
		Use:   "ls [--all]",
		Short: "your tokens; with --all, every user's (admin)",
		Args:  cobra.NoArgs,
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, _ []string) error {
			q := url.Values{}
			if all {
				q.Set("all", "1")
			}
			var list apitypes.ListTokensResponse
			_, done, err := r.call(out, http.MethodGet, withQuery("/api/v1/auth/tokens", q), nil, &list)
			if err != nil || done {
				return err
			}
			for _, t := range list.Tokens {
				fmt.Fprintln(out.stdout, tokenLine(t, all))
			}
			return nil
		}),
	}
	list.Flags().BoolVar(&all, "all", false, "every user's tokens (admin)")
	parent.AddCommand(list)

	var scope string
	var expiresDays int
	create := &cobra.Command{
		Use:   "create <name> [--scope read|write|admin] [--expires-days <n>]",
		Short: "mint a token; the plaintext is on stdout, once",
		Args:  cobra.ExactArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			if scope != "" && !among(scope, scopes) {
				return &usageError{fmt.Sprintf("token create: scope %q (want read, write or admin)", scope)}
			}
			if expiresDays < 0 {
				return &usageError{fmt.Sprintf("token create: --expires-days %d (0 is never)", expiresDays)}
			}
			req := apitypes.CreateTokenRequest{Name: args[0]} // omitted: the token never expires
			if expiresDays > 0 {
				days := int32(expiresDays)
				req.ExpiresDays = &days
			}
			if scope != "" {
				s := apitypes.TokenScope(scope)
				req.Scope = &s
			}
			res, done, err := r.call(out, http.MethodPost, "/api/v1/auth/tokens", req, nil)
			if err != nil || done {
				return err
			}
			var minted apitypes.CreateTokenResponse
			if err := res.decode(&minted); err != nil {
				return err
			}
			// stdout is the token and nothing else; the record goes to stderr.
			fmt.Fprintln(out.stdout, minted.Token)
			fmt.Fprintf(stderr, "name\t%s\nscope\t%s\nexpires\t%s\nhash\t%s\n", args[0], minted.Scope, expiry(minted.Expires), minted.Hash)
			fmt.Fprintln(stderr, "shown once: it is not listed again — revoke it by its hash")
			return nil
		}),
	}
	create.Flags().StringVar(&scope, "scope", "", "read, write or admin (default write; never above your own rank)")
	create.Flags().IntVar(&expiresDays, "expires-days", 0, "lifetime in days (default: never expires)")
	parent.AddCommand(create)

	parent.AddCommand(&cobra.Command{
		Use:   "revoke <hash>",
		Short: "revoke one of your tokens (an admin: anyone's), by hash or its unique prefix",
		Args:  cobra.ExactArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			hash, err := resolveTokenHash(r, args[0])
			if err != nil {
				return err
			}
			if _, done, err := r.call(out, http.MethodDelete, "/api/v1/auth/tokens/"+url.PathEscape(hash), nil, nil); err != nil || done {
				return err
			}
			fmt.Fprintf(out.stdout, "revoked %s\n", hash)
			return nil
		}),
	})
	return parent
}

// tokenLine is one token of a listing: name, scope, expiry, and the hash
// to revoke it by; the user first when several are listed.
func tokenLine(t apitypes.TokenInfo, withUser bool) string {
	line := ""
	if withUser {
		line = t.User + "\t"
	}
	line += t.Name + "\t" + string(t.Scope) + "\t" + expiry(t.Expires) + "\t" + t.Hash
	if t.Revoked {
		line += "\trevoked"
	}
	return line
}

// expiry is a Unix time as the listings print it; zero never expires.
func expiry(unix int64) string {
	if unix == 0 {
		return "never"
	}
	return time.Unix(unix, 0).Format("2006-01-02")
}

// resolveTokenHash is the hash a revoke argument names: a whole one as it
// is, else the one live token of the caller's whose hash starts with it.
func resolveTokenHash(r *remote, arg string) (string, error) {
	if len(arg) == 64 && allHex(arg) {
		return arg, nil
	}
	if arg == "" {
		return "", &usageError{"token revoke: a token's hash, or the start of one"}
	}
	var list apitypes.ListTokensResponse
	if _, err := r.client.call(http.MethodGet, "/api/v1/auth/tokens", nil, &list); err != nil {
		return "", err
	}
	var hits []apitypes.TokenInfo
	for _, t := range list.Tokens {
		if !t.Revoked && strings.HasPrefix(t.Hash, arg) {
			hits = append(hits, t)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0].Hash, nil
	case 0:
		return "", &usageError{fmt.Sprintf("token revoke: none of your live tokens starts with %s", arg)}
	}
	return "", &usageError{fmt.Sprintf("token revoke: %s is ambiguous: %s", arg, strings.Join(tokenNames(hits), ", "))}
}

func tokenNames(tokens []apitypes.TokenInfo) []string {
	names := make([]string, len(tokens))
	for i, t := range tokens {
		names[i] = t.Name
	}
	return names
}

func newSSHKeyCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	parent := &cobra.Command{
		Use:   "ssh-key",
		Short: "your SSH public keys: ls | add | rm",
		Long: `The SSH public keys of the account you act as, for the git SSH
transport. A key carries no scope: it is the account's full rank, so
adding one needs a write credential. The key material itself is never
listed back — a SHA256 fingerprint is the handle.`,
		RunE: familyRun(stderr,
			"ssh-key: want ls|add|rm",
			"ssh-key: unknown subcommand %q (want ls, add, rm)"),
	}
	parent.AddCommand(
		&cobra.Command{
			Use:   "ls",
			Short: "your keys, newest first",
			Args:  cobra.NoArgs,
			RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, _ []string) error {
				var list apitypes.ListSshKeysResponse
				_, done, err := r.call(out, http.MethodGet, "/api/v1/auth/ssh-keys", nil, &list)
				if err != nil || done {
					return err
				}
				for _, k := range list.Keys {
					fmt.Fprintf(out.stdout, "%s\t%s\t%s\t%s\n", k.Fingerprint, k.Type, when(k.AddedAt), k.Comment)
				}
				return nil
			}),
		},
		&cobra.Command{
			Use:   "add [key]",
			Short: "add one public key: an authorized_keys line, as the argument or on stdin (-)",
			Args:  cobra.MaximumNArgs(1),
			RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
				key := ""
				if len(args) == 1 && args[0] != "-" {
					key = args[0]
				} else {
					data, err := io.ReadAll(os.Stdin)
					if err != nil {
						return err
					}
					key = strings.TrimSpace(string(data))
				}
				if key == "" {
					return &usageError{"ssh-key add: one authorized_keys line (algo base64 comment), as the argument or on stdin"}
				}
				if strings.Contains(key, "\n") {
					return &usageError{"ssh-key add: exactly one key — the line has a newline in it"}
				}
				res, done, err := r.call(out, http.MethodPost, "/api/v1/auth/ssh-keys", apitypes.AddSshKeyRequest{Key: key}, nil)
				if err != nil || done {
					return err
				}
				var added apitypes.AddSshKeyResponse
				if err := res.decode(&added); err != nil {
					return err
				}
				fmt.Fprintf(out.stdout, "added %s %s %s\n", added.Fingerprint, added.Type, added.Comment)
				return nil
			}),
		},
		&cobra.Command{
			Use:   "rm <fingerprint>",
			Short: "remove one of your keys, by fingerprint or its unique prefix",
			Args:  cobra.ExactArgs(1),
			RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
				fp, err := resolveFingerprint(r, args[0])
				if err != nil {
					return err
				}
				if _, done, err := r.call(out, http.MethodDelete, withQuery("/api/v1/auth/ssh-keys", url.Values{"fingerprint": {fp}}), nil, nil); err != nil || done {
					return err
				}
				fmt.Fprintf(out.stdout, "removed %s\n", fp)
				return nil
			}),
		},
	)
	return parent
}

// resolveFingerprint is the key an rm argument names: a whole fingerprint
// as it is, else the one of the caller's keys that starts with it.
func resolveFingerprint(r *remote, arg string) (string, error) {
	// SHA256: and 43 base64 characters — the shape ssh.FingerprintSHA256
	// prints, without padding.
	if strings.HasPrefix(arg, "SHA256:") && len(arg) == len("SHA256:")+43 {
		return arg, nil
	}
	var list apitypes.ListSshKeysResponse
	if _, err := r.client.call(http.MethodGet, "/api/v1/auth/ssh-keys", nil, &list); err != nil {
		return "", err
	}
	// The prefix is matched with or without the SHA256: scheme.
	bare := strings.TrimPrefix(arg, "SHA256:")
	var hits []string
	for _, k := range list.Keys {
		if strings.HasPrefix(strings.TrimPrefix(k.Fingerprint, "SHA256:"), bare) {
			hits = append(hits, k.Fingerprint)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return "", &usageError{fmt.Sprintf("ssh-key rm: none of your keys has a fingerprint starting with %s", arg)}
	}
	return "", &usageError{fmt.Sprintf("ssh-key rm: %s is ambiguous", arg)}
}
