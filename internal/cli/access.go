// access.go — `access ls | set | delete`: the directory access rules of one
// repository (docs/gateway/authorization.md §8). A rule restricts fetching
// and pushing one directory — and everything below it — to the users it
// lists. Reading is any member's; setting and removing are the repository
// owner's or a service administrator's, which the server checks.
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

func newAccessCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	parent := &cobra.Command{
		Use:   "access",
		Short: "directory access rules: ls | set | delete",
		Long: `An access rule restricts one directory of a repository — and everything
below it — to the users it lists: only they fetch or push there
(docs/gateway/authorization.md §8). The path is an anchor: / for the
whole repository, /lib for a directory. A directory with no rule is open
to everyone who may use the repository; delete a rule to open it again.

Setting and removing a rule take the repository owner or a service
administrator. The repository is the positional, or -R's, or the
enclosing workspace's.`,
		RunE: familyRun(stderr,
			"access: want ls|set|delete",
			"access: unknown subcommand %q"),
	}
	parent.AddCommand(
		newAccessListCmd(wsRoot, stdout, stderr),
		newAccessSetCmd(wsRoot, stdout, stderr),
		newAccessDeleteCmd(wsRoot, stdout, stderr),
	)
	return parent
}

// accessPath is an anchor path as the API takes it: / or /a/b. A bare
// directory name is accepted and anchored; a path a Git Bash terminal
// rewrote is refused as what it is.
func accessPath(verb, p string) (string, error) {
	p = strings.TrimSpace(p)
	if msysRewrote(p) {
		return "", msysRefusal("access "+verb+": path", p)
	}
	if p == "" || p == "." {
		return "", &usageError{fmt.Sprintf("access %s: path %q (an anchor: / for the whole repository, /lib for a directory)", verb, p)}
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	for strings.Trim(p, "/") != "" && strings.HasSuffix(p, "/") {
		p = strings.TrimSuffix(p, "/")
	}
	for _, seg := range strings.Split(strings.Trim(p, "/"), "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", &usageError{fmt.Sprintf("access %s: path %q (a clean anchor: / or /a/b)", verb, p)}
		}
	}
	return p, nil
}

func accessLine(path string, users []string) string {
	return path + "\t" + strings.Join(users, ",")
}

func newAccessListCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "ls [repo]",
		Short: "the repository's directory access rules, one line each",
		Args:  cobra.MaximumNArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			r, err := r.scoped(args)
			if err != nil {
				return err
			}
			var res apitypes.ListSubtreeRulesResponse
			return r.callJSON(out, http.MethodGet, r.repoPath("/subtree-access"), nil, &res, func() {
				for _, rule := range res.Rules {
					fmt.Fprintln(out.stdout, accessLine(rule.Path, rule.Users))
				}
			})
		}),
	}
}

func newAccessSetCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "set [repo] <path> <user> [<user>...]",
		Short: "let only these users fetch and push one directory",
		Long: `Writes the rule of one anchor whole: the users named, and nobody
else, fetch or push the directory and everything below it. Setting a
path that already has a rule replaces its users. / is the whole
repository.

With one user the repository may be left to the flags or the workspace;
with more, the first positional is the repository.`,
		Args: cobra.RangeArgs(2, 32),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			var rule apitypes.SetSubtreeRuleRequest
			if len(args) >= 3 {
				r = r.named(args[0])
				args = args[1:]
			} else {
				scoped, err := r.scoped(nil)
				if err != nil {
					return err
				}
				r = scoped
			}
			path, err := accessPath("set", args[0])
			if err != nil {
				return err
			}
			seen := map[string]bool{}
			for _, u := range args[1:] {
				if u == "" || seen[u] {
					return &usageError{fmt.Sprintf("access set: user %q (non-empty, named once)", u)}
				}
				seen[u] = true
				rule.Users = append(rule.Users, u)
			}
			rule.Path = path
			return r.callJSON(out, http.MethodPut, r.repoPath("/subtree-access"), rule, nil, func() {
				fmt.Fprintln(out.stdout, accessLine(path, rule.Users))
			})
		}),
	}
}

func newAccessDeleteCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "delete [repo] <path>",
		Short: "remove the access rule of one directory: open again",
		Args:  cobra.RangeArgs(1, 2),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			r, p, err := r.repoAndName(args)
			if err != nil {
				return err
			}
			path, err := accessPath("delete", p)
			if err != nil {
				return err
			}
			q := url.Values{"path": {path}}
			return r.callJSON(out, http.MethodDelete, withQuery(r.repoPath("/subtree-access"), q), nil, nil, func() {
				fmt.Fprintf(out.stdout, "removed the access rule on %s\n", path)
			})
		}),
	}
}
