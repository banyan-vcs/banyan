// hook.go — `hook ls | set | delete`: the receive hooks of one repository
// (docs/gateway/git-compat.md §7). A hook is an HTTP callback the serving
// gateway evaluates at push time, registered in the metadata plane so every
// gateway sees the same ones. Reading is any member's; setting and removing
// are the repository owner's or a service administrator's, which the server
// checks.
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

// hookEvents are the moments a hook may be called at, as the API spells them.
var hookEvents = []string{"pre-receive", "update", "post-receive"}

func newHookCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	parent := &cobra.Command{
		Use:   "hook",
		Short: "receive hooks: ls | set | delete",
		Long: `A receive hook is an HTTP callback the serving gateway calls while it
judges a push (docs/gateway/git-compat.md §7). pre-receive sees the whole
push before anything lands and may refuse it; update judges one ref at a
time; post-receive hears what landed. A hook scoped to a directory covers
that subtree; one with no directory covers the whole repository. A 2xx
answer allows the push; anything else, a timeout included, refuses it.
The secret rides to the callback as X-Banyan-Hook-Secret, and is never
printed here.

Setting a known id replaces that hook. Setting and removing take the
repository owner or a service administrator. The repository is the
positional, or -R's, or the enclosing workspace's.`,
		RunE: familyRun(stderr,
			"hook: want ls|set|delete",
			"hook: unknown subcommand %q"),
	}
	parent.AddCommand(
		newHookListCmd(wsRoot, stdout, stderr),
		newHookSetCmd(wsRoot, stdout, stderr),
		newHookDeleteCmd(wsRoot, stdout, stderr),
	)
	return parent
}

// repoAndName settles `<verb> [repo] <name>`: two positionals are the
// repository and the id; one is the id, on the repository the flags or the
// workspace named.
func (r *remote) repoAndName(args []string) (*remote, string, error) {
	if len(args) == 2 {
		return r.named(args[0]), args[1], nil
	}
	scoped, err := r.scoped(nil)
	if err != nil {
		return nil, "", err
	}
	return scoped, args[0], nil
}

// hookLine is one hook as a line: the id, the directory (the whole
// repository as /), the events and the callback. The secret stays out.
func hookLine(h apitypes.HookInfo) string {
	dir := h.Dir
	if dir == "" {
		dir = "/"
	}
	return fmt.Sprintf("%s\t%s\t%s\t%s", h.Id, dir, strings.Join(h.Events, ","), h.Url)
}

func newHookListCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "ls [repo]",
		Short: "the repository's receive hooks, one line each",
		Args:  cobra.MaximumNArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			r, err := r.scoped(args)
			if err != nil {
				return err
			}
			var res apitypes.ListHooksResponse
			return r.callJSON(out, http.MethodGet, r.repoPath("/hooks"), nil, &res, func() {
				for _, h := range res.Hooks {
					fmt.Fprintln(out.stdout, hookLine(h))
				}
			})
		}),
	}
}

func newHookSetCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var h apitypes.SetHookRequest
	var events []string
	var secret string
	var timeout int
	cmd := &cobra.Command{
		Use:   "set [repo] <id> --url <url> [--event <name>[,<name>]] [--dir <dir>] [--secret <s>] [--timeout-ms <n>]",
		Short: "register a receive hook, or replace the one with that id",
		Long: `Registers the hook under its id; a known id is replaced whole.
--event names the moments the hook is called at — pre-receive, update or
post-receive, more than one by repeating the flag or with commas — and
defaults to pre-receive alone. --dir scopes the hook to a directory of
the repository; without it the hook covers the whole repository.
--timeout-ms bounds each callback (0 and the server's default, 10
seconds); --secret is sent to the callback as X-Banyan-Hook-Secret and is
not printed back. The line printed is the hook as ls lists it.

The callback has to answer 2xx for the push to land: a hook pointed at
nothing refuses every push in its scope.`,
		Args: cobra.RangeArgs(1, 2),
	}
	// RunE is set apart: it reads the flags off the command it belongs to.
	cmd.RunE = apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
		r, id, err := r.repoAndName(args)
		if err != nil {
			return err
		}
		if id == "" || strings.ContainsAny(id, "/\\ ") {
			return &usageError{fmt.Sprintf("hook set: id %q (one token: no slash, backslash or space)", id)}
		}
		if !strings.HasPrefix(h.Url, "http://") && !strings.HasPrefix(h.Url, "https://") {
			return &usageError{fmt.Sprintf("hook set: --url %q (want an http(s) URL)", h.Url)}
		}
		if msysRewrote(h.Dir) {
			return msysRefusal("hook set: --dir", h.Dir)
		}
		dir := strings.Trim(h.Dir, "/")
		for _, seg := range strings.Split(dir, "/") {
			if seg == "." || seg == ".." {
				return &usageError{fmt.Sprintf("hook set: --dir %q (a directory of the repository, no . or .. in it)", h.Dir)}
			}
		}
		for _, e := range events {
			for _, one := range strings.Split(e, ",") {
				one = strings.TrimSpace(one)
				if !among(one, hookEvents) {
					return &usageError{fmt.Sprintf("hook set: --event %q (want pre-receive, update or post-receive)", one)}
				}
				h.Events = append(h.Events, one)
			}
		}
		if len(h.Events) == 0 {
			h.Events = []string{"pre-receive"}
		}
		h.Id, h.Dir = id, dir
		if secret != "" {
			h.Secret = &secret
		}
		if timeout != 0 {
			n := int32(timeout)
			h.TimeoutMs = &n
		}
		return r.callJSON(out, http.MethodPut, r.repoPath("/hooks"), h, nil, func() {
			fmt.Fprintln(out.stdout, hookLine(apitypes.HookInfo{Id: h.Id, Dir: h.Dir, Events: h.Events, Url: h.Url}))
		})
	})
	cmd.Flags().StringVar(&h.Url, "url", "", "the callback's URL (2xx allows the push)")
	cmd.Flags().StringArrayVar(&events, "event", nil, "when to call it: pre-receive, update, post-receive (default pre-receive)")
	cmd.Flags().StringVar(&h.Dir, "dir", "", "scope it to this directory of the repository")
	cmd.Flags().StringVar(&secret, "secret", "", "sent to the callback as X-Banyan-Hook-Secret")
	cmd.Flags().IntVar(&timeout, "timeout-ms", 0, "each callback's bound in milliseconds (0 is the server's default)")
	return cmd
}

func newHookDeleteCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "delete [repo] <id>",
		Short: "remove a receive hook",
		Args:  cobra.RangeArgs(1, 2),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			r, id, err := r.repoAndName(args)
			if err != nil {
				return err
			}
			path := withQuery(r.repoPath("/hooks"), url.Values{"id": {id}})
			return r.callJSON(out, http.MethodDelete, path, nil, nil, func() {
				fmt.Fprintf(out.stdout, "removed hook %s\n", id)
			})
		}),
	}
}
