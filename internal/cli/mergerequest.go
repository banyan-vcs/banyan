// mergerequest.go — the merge-request command family (docs/design/merge-requests.md,
// docs/client/cli.md §5b): ls / open / show / approve / unapprove / merge /
// close / reopen / comments / comment / review / resolve / diff, over the
// REST contract with no working tree. The server owns the merge (3-way
// over the raw timeline heads, approvals counted, protection rules
// enforced) — the CLI only drives the lifecycle.
package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/banyan-vcs/banyan/internal/apitypes"
)

// mrStates are the states a listing can be narrowed to, as the API spells
// them.
var mrStates = []string{"open", "merged", "closed"}

// newMergeRequestCmd builds the family. The canonical spelling is
// merge-request; the camelCase mergeRequest stays as an alias (it was the
// original dispatch word).
func newMergeRequestCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	parent := &cobra.Command{
		Use:     "merge-request",
		Aliases: []string{"mergeRequest"},
		Short:   "merge-request lifecycle (server-side merge, approvals)",
		Long: `Opening, discussing, reviewing and merging over the REST contract, with
no working tree: the repository is -R's, or the enclosing workspace's.

The server owns the merge — three-way over the heads, approvals counted,
the target's protection rule enforced — and answers 409 when the gate
holds, which is exit 1.`,
		RunE: familyRun(stderr,
			"merge-request: want ls|open|show|approve|unapprove|merge|close|reopen|comments|comment|review|resolve|unresolve|diff",
			"merge-request: unknown subcommand %q"),
	}
	parent.AddCommand(
		newMRListCmd(wsRoot, stdout, stderr),
		newMROpenCmd(wsRoot, stdout, stderr),
		newMRShowCmd(wsRoot, stdout, stderr),
	)
	// The verbs whose whole answer is that they went through.
	for _, v := range []struct{ verb, method, suffix, line string }{
		{"approve", http.MethodPost, "/approve", "approved !%d"},
		{"unapprove", http.MethodDelete, "/approve", "approval withdrawn on !%d"},
	} {
		parent.AddCommand(&cobra.Command{
			Use:   v.verb + " <iid>",
			Short: v.verb + " it, as the current user",
			Args:  cobra.ExactArgs(1),
			RunE: withMR(wsRoot, stdout, stderr, func(r *remote, out output, iid int64, _ []string) error {
				if _, done, err := r.call(out, v.method, r.repoPath(mrPath(iid, v.suffix)), nil, nil); err != nil || done {
					return err
				}
				fmt.Fprintf(out.stdout, v.line+"\n", iid)
				return nil
			}),
		})
	}
	var message string
	merge := &cobra.Command{
		Use:   "merge <iid> [-m <message>]",
		Short: "merge into the target branch",
		Args:  cobra.ExactArgs(1),
		RunE: withMR(wsRoot, stdout, stderr, func(r *remote, out output, iid int64, _ []string) error {
			res, done, err := r.call(out, http.MethodPost, r.repoPath(mrPath(iid, "/merge")), apitypes.MergeMergeRequestRequest{Message: &message}, nil)
			if err != nil || done {
				return err
			}
			var m apitypes.MergeRequestInfo
			if err := res.decode(&m); err != nil {
				return err
			}
			fmt.Fprintf(out.stdout, "!%d merged as %s\n", m.Iid, m.MergeCommit)
			return nil
		}),
	}
	merge.Flags().StringVarP(&message, "message", "m", "", "the merge commit's message (default: the server's)")
	parent.AddCommand(merge)
	for _, v := range []struct{ verb, suffix, done string }{{"close", "/close", "closed"}, {"reopen", "/reopen", "reopened"}} {
		parent.AddCommand(&cobra.Command{
			Use:   v.verb + " <iid>",
			Short: v.verb + " it",
			Args:  cobra.ExactArgs(1),
			RunE: withMR(wsRoot, stdout, stderr, func(r *remote, out output, iid int64, _ []string) error {
				res, done, err := r.call(out, http.MethodPost, r.repoPath(mrPath(iid, v.suffix)), nil, nil)
				if err != nil || done {
					return err
				}
				var m apitypes.MergeRequestInfo
				if err := res.decode(&m); err != nil {
					return err
				}
				fmt.Fprintf(out.stdout, "!%d %s\n", m.Iid, v.done) // the verb, not the state it lands in
				return nil
			}),
		})
	}
	parent.AddCommand(
		newMRCommentsCmd(wsRoot, stdout, stderr),
		newMRCommentCmd(wsRoot, stdout, stderr),
		newMRReviewCmd(wsRoot, stdout, stderr),
		newMRResolveCmd(wsRoot, stdout, stderr, "resolve"),
		newMRResolveCmd(wsRoot, stdout, stderr, "unresolve"),
		newMRDiffCmd(wsRoot, stdout, stderr),
	)
	return parent
}

// mrPath is the merge-request collection's path followed by suffix, the
// iid's segment included: "/merge-requests/3" + suffix.
func mrPath(iid int64, suffix string) string {
	return "/merge-requests/" + strconv.FormatInt(iid, 10) + suffix
}

// mrURL is the shareable web address of a merge request
// (docs/design/merge-requests.md §4). A server that advertises its web
// console (web_url, on /api/v1/proto) gets the link there; one that does
// not is read as a single-origin deployment, and the link sits on the
// server talked to. The lookup never fails: by then the request is open.
func (r *remote) mrURL(repo string, iid int64) string {
	base := r.server
	var proto apitypes.ProtoResponse
	if _, err := r.client.call(http.MethodGet, "/api/v1/proto", nil, &proto); err == nil && proto.Web != nil {
		if web := strings.TrimSpace(*proto.Web); web != "" {
			base = web
		}
	}
	return strings.TrimSuffix(base, "/") + "/r/" + url.PathEscape(repo) + "/-/merge_requests/" + strconv.FormatInt(iid, 10)
}

// parseIID reads a merge request's number.
func parseIID(s string) (int64, error) {
	iid, err := strconv.ParseInt(s, 10, 64)
	if err != nil || iid <= 0 {
		return 0, &usageError{fmt.Sprintf("merge-request: %q is not a merge request number (a positive integer)", s)}
	}
	return iid, nil
}

// withMR is the RunE of a verb whose first positional names the merge
// request: the number is read before anything is sent, and the rest of
// the positionals go to the body.
func withMR(wsRoot *string, stdout, stderr io.Writer, body func(*remote, output, int64, []string) error) func(*cobra.Command, []string) error {
	return func(_ *cobra.Command, args []string) error {
		iid, err := parseIID(args[0])
		if err != nil {
			return &exitError{cmdErr(stderr, err)}
		}
		return apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, _ []string) error {
			return body(r, out, iid, args[1:])
		})(nil, args)
	}
}

// commentBody is the text a comment or a review carries: the positionals
// joined, or all of stdin when the only one is "-".
func commentBody(parts []string, what string) (string, error) {
	if len(parts) == 1 && parts[0] == "-" {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return "", err
		}
		return strings.TrimRight(string(data), "\r\n"), nil
	}
	body := strings.Join(parts, " ")
	if strings.TrimSpace(body) == "" {
		return "", &usageError{fmt.Sprintf("merge-request %s: a body is required (words, or - for stdin)", what)}
	}
	return body, nil
}

func newMRListCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "ls [state]",
		Short: "list merge requests (default: the repository's; every repository's without -R)",
		Args:  cobra.MaximumNArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			state := ""
			if len(args) == 1 {
				state = args[0]
			}
			if state != "" && !among(state, mrStates) {
				return &usageError{fmt.Sprintf("merge-request ls: state %q (want open, merged or closed)", state)}
			}
			q := url.Values{}
			if state != "" {
				q.Set("state", state)
			}
			var list []apitypes.MergeRequestInfo
			if r.repo == "" {
				var all apitypes.ListAllMergeRequestsResponse
				_, done, err := r.call(out, http.MethodGet, withQuery("/api/v1/merge-requests", q), nil, &all)
				if err != nil || done {
					return err
				}
				list = all.MergeRequests
			} else {
				var own apitypes.ListMergeRequestsResponse
				_, done, err := r.call(out, http.MethodGet, withQuery(r.repoPath("/merge-requests"), q), nil, &own)
				if err != nil || done {
					return err
				}
				list = own.MergeRequests
			}
			for _, m := range list {
				where := "" // numbers are per repository: name it when several are listed
				if r.repo == "" {
					where = m.Repo
				}
				fmt.Fprintf(out.stdout, "%s!%-3d %-7s %-24.24s %s → %s (%s)\n", where, m.Iid, m.State, m.Title, m.Source, m.Target, m.Author)
			}
			return nil
		}),
	}
}

// among reports whether s is one of the listed spellings.
func among(s string, options []string) bool {
	for _, o := range options {
		if s == o {
			return true
		}
	}
	return false
}

func newMROpenCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var description string
	cmd := &cobra.Command{
		Use:   "open <source> <target> <title...>",
		Short: "open a merge request from one branch into another",
		Args:  cobra.MinimumNArgs(3),
		RunE: apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, args []string) error {
			req := apitypes.OpenMergeRequestRequest{Source: args[0], Target: args[1], Title: strings.Join(args[2:], " ")}
			if description != "" {
				req.Description = &description
			}
			res, done, err := r.call(out, http.MethodPost, r.repoPath("/merge-requests"), req, nil)
			if err != nil || done {
				return err
			}
			var m apitypes.MergeRequestInfo
			if err := res.decode(&m); err != nil {
				return err
			}
			fmt.Fprintf(out.stdout, "!%d %s\n", m.Iid, r.mrURL(r.repo, m.Iid))
			return nil
		}),
	}
	cmd.Flags().StringVarP(&description, "description", "d", "", "the merge request's description")
	return cmd
}

func newMRShowCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "show <iid>",
		Short: "one merge request with its live state: mergeability, approvals, who is blocking",
		Args:  cobra.ExactArgs(1),
		RunE: withMR(wsRoot, stdout, stderr, func(r *remote, out output, iid int64, _ []string) error {
			var v apitypes.MergeRequestView
			_, done, err := r.call(out, http.MethodGet, r.repoPath(mrPath(iid, "")), nil, &v)
			if err != nil || done {
				return err
			}
			fmt.Fprintf(out.stdout, "!%d %s [%s]\n%s → %s · opened by %s\n", v.Iid, v.Title, v.State, v.Source, v.Target, v.Author)
			if v.State == apitypes.Open {
				if v.Mergeable {
					fmt.Fprintln(out.stdout, "mergeable: no conflicts")
				} else {
					fmt.Fprintf(out.stdout, "conflicts: %s\n", strings.Join(listOf(v.Conflicts), ", "))
				}
				if v.RuleLevel != nil && *v.RuleLevel != "" {
					// The rule as its settings; the label is who may push,
					// read on its own.
					force := "off"
					if v.RuleForcePush != nil && *v.RuleForcePush {
						force = "on"
					}
					fmt.Fprintf(out.stdout, "target rule: %s · direct push %s, delete %s, force push %s, approvals %d/%d\n",
						*v.RuleLevel, ruleWord(v.RuleDirectPush), ruleWord(v.RuleDelete), force, len(v.Approvals), v.RequiredApprovals)
				}
				if blocking := listOf(v.Blocking); len(blocking) > 0 {
					fmt.Fprintf(out.stdout, "blocking: %s\n", strings.Join(blocking, ", "))
				}
			}
			if len(v.Approvals) > 0 {
				fmt.Fprintf(out.stdout, "approved by: %s\n", strings.Join(v.Approvals, ", "))
			}
			if v.MergeCommit != "" {
				fmt.Fprintf(out.stdout, "merged as %s by %s\n", v.MergeCommit, v.MergedBy)
			}
			return nil
		}),
	}
}

// listOf reads an optional array: absent is empty.
func listOf(v *[]string) []string {
	if v == nil {
		return nil
	}
	return *v
}

// ruleWord reads an optional setting of the target's rule: absent is a
// dash, for a target that carries no rule.
func ruleWord(v *string) string {
	if v == nil || *v == "" {
		return "-"
	}
	return *v
}

func newMRCommentsCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "comments <iid>",
		Short: "the discussion: each thread with its replies, then the approvals",
		Args:  cobra.ExactArgs(1),
		RunE: withMR(wsRoot, stdout, stderr, func(r *remote, out output, iid int64, _ []string) error {
			var d apitypes.MergeRequestDiscussionResponse
			_, done, err := r.call(out, http.MethodGet, r.repoPath(mrPath(iid, "/comments")), nil, &d)
			if err != nil || done {
				return err
			}
			replies := map[int64][]apitypes.MergeRequestComment{}
			for _, c := range d.Comments {
				if c.ParentId != nil && *c.ParentId != 0 {
					replies[*c.ParentId] = append(replies[*c.ParentId], c)
				}
			}
			for _, c := range d.Comments {
				if c.ParentId != nil && *c.ParentId != 0 {
					continue
				}
				fmt.Fprintln(out.stdout, commentLine(c))
				printBody(out.stdout, c.Body, "    ")
				if c.Resolved {
					by := ""
					if c.ResolvedBy != nil && *c.ResolvedBy != "" {
						by = " by " + *c.ResolvedBy
					}
					fmt.Fprintf(out.stdout, "    (resolved%s)\n", by)
				}
				for _, reply := range replies[c.Id] {
					fmt.Fprintln(out.stdout, "    "+commentLine(reply))
					printBody(out.stdout, reply.Body, "        ")
				}
			}
			for _, a := range d.ApprovalEvents {
				fmt.Fprintf(out.stdout, "approved: %s %s\n", a.User, when(a.At))
			}
			return nil
		}),
	}
}

// commentLine is a comment's header: its id, author and time, the verdict
// of a review, and the file anchor when it has one.
func commentLine(c apitypes.MergeRequestComment) string {
	line := fmt.Sprintf("#%d %s %s", c.Id, c.Author, when(c.CreatedAt))
	if c.Verdict != nil && *c.Verdict != "" {
		line += " [" + *c.Verdict + "]"
	}
	if c.Path != nil && *c.Path != "" {
		n := 0
		if c.Line != nil {
			n = int(*c.Line)
		}
		side := "new"
		if c.Side != nil && *c.Side != "" {
			side = *c.Side
		}
		line += fmt.Sprintf(" %s %s:%d", *c.Path, side, n)
	}
	return line
}

func printBody(w io.Writer, body, indent string) {
	for _, line := range strings.Split(strings.TrimSuffix(body, "\n"), "\n") {
		fmt.Fprintln(w, indent+line)
	}
}

// when is a Unix time as the CLI prints it in discussion listings.
func when(unix int64) string {
	return time.Unix(unix, 0).Format("2006-01-02 15:04")
}

func newMRCommentCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var path, side string
	var line int
	var reply int64
	cmd := &cobra.Command{
		Use:   "comment <iid> <body...>",
		Short: "add a comment: plain, anchored to a file, or a reply to a thread",
		Args:  cobra.MinimumNArgs(1),
		RunE: withMR(wsRoot, stdout, stderr, func(r *remote, out output, iid int64, rest []string) error {
			body, err := commentBody(rest, "comment")
			if err != nil {
				return err
			}
			req := apitypes.AddMergeRequestCommentRequest{Body: body}
			switch {
			case reply > 0:
				req.ParentId = &reply
			case path != "":
				// The server stamps the anchor; a path without its side and
				// line is not one.
				if side == "" || line <= 0 {
					return &usageError{"merge-request comment: an anchored comment wants --path, --side old|new and --line"}
				}
				n := int32(line)
				req.Path, req.Side, req.Line = &path, &side, &n
			case side != "" || line > 0:
				return &usageError{"merge-request comment: --side and --line go with --path"}
			}
			res, done, err := r.call(out, http.MethodPost, r.repoPath(mrPath(iid, "/comments")), req, nil)
			if err != nil || done {
				return err
			}
			var c apitypes.MergeRequestComment
			if err := res.decode(&c); err != nil {
				return err
			}
			fmt.Fprintf(out.stdout, "#%d on !%d\n", c.Id, c.Iid)
			return nil
		}),
	}
	cmd.Flags().StringVar(&path, "path", "", "anchor the comment to this file")
	cmd.Flags().StringVar(&side, "side", "", "the side the line is on: old or new")
	cmd.Flags().IntVar(&line, "line", 0, "the line the comment is on")
	cmd.Flags().Int64Var(&reply, "reply", 0, "reply to this thread (its head comment's id)")
	return cmd
}

func newMRReviewCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "review <iid> <approve|request-changes|comment> [body...]",
		Short: "submit a review; request-changes blocks the merge until the same reviewer approves",
		Args:  cobra.MinimumNArgs(2),
		RunE: withMR(wsRoot, stdout, stderr, func(r *remote, out output, iid int64, rest []string) error {
			verdict := rest[0]
			if !among(verdict, []string{"approve", "request-changes", "comment"}) {
				return &usageError{fmt.Sprintf("merge-request review: verdict %q (want approve, request-changes or comment)", verdict)}
			}
			req := apitypes.SubmitMergeRequestReviewRequest{Verdict: verdict}
			if len(rest) > 1 {
				body, err := commentBody(rest[1:], "review")
				if err != nil {
					return err
				}
				req.Body = &body
			}
			res, done, err := r.call(out, http.MethodPost, r.repoPath(mrPath(iid, "/review")), req, nil)
			if err != nil || done {
				return err
			}
			var c apitypes.MergeRequestComment
			if err := res.decode(&c); err != nil {
				return err
			}
			fmt.Fprintf(out.stdout, "#%d review %s on !%d\n", c.Id, verdict, c.Iid)
			return nil
		}),
	}
}

// newMRResolveCmd is resolve or unresolve: a thread head is marked, and
// the server refuses a reply.
func newMRResolveCmd(wsRoot *string, stdout, stderr io.Writer, verb string) *cobra.Command {
	resolved := verb == "resolve"
	return &cobra.Command{
		Use:   verb + " <iid> <id>",
		Short: verb + " a comment thread (its head's id)",
		Args:  cobra.ExactArgs(2),
		RunE: withMR(wsRoot, stdout, stderr, func(r *remote, out output, iid int64, rest []string) error {
			id, err := parseCommentID(rest[0])
			if err != nil {
				return err
			}
			if _, done, err := r.call(out, http.MethodPost, r.repoPath(mrPath(iid, "/comments/"+strconv.FormatInt(id, 10)+"/resolve")),
				apitypes.ResolveMergeRequestCommentRequest{Resolved: resolved}, nil); err != nil || done {
				return err
			}
			fmt.Fprintf(out.stdout, "%sd #%d on !%d\n", verb, id, iid)
			return nil
		}),
	}
}

func parseCommentID(s string) (int64, error) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, &usageError{fmt.Sprintf("merge-request: %q is not a comment id (a positive integer)", s)}
	}
	return id, nil
}

func newMRDiffCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var file string
	cmd := &cobra.Command{
		Use:   "diff <iid> [--path <path>]",
		Short: "what the merge request would change: merge base to source tip, as git prints it",
		Args:  cobra.ExactArgs(1),
		RunE: withMR(wsRoot, stdout, stderr, func(r *remote, out output, iid int64, _ []string) error {
			// The view is read for its two ends, not printed: the answer is
			// the patch, the same one the web shows.
			var v apitypes.MergeRequestView
			if _, err := r.client.call(http.MethodGet, r.repoPath(mrPath(iid, "")), nil, &v); err != nil {
				return err
			}
			from := v.MergeBase
			if from == "" {
				refs, err := r.listRefs()
				if err != nil {
					return err
				}
				if from = headOf(refs.Refs, "refs/heads/"+v.Target); from == "" {
					return &usageError{fmt.Sprintf("merge-request diff: !%d has no merge base and %s has no head", iid, v.Target)}
				}
			}
			q := url.Values{"repo": {r.repo}, "from": {from}, "to": {v.SourceTip}}
			if file != "" {
				p := strings.TrimPrefix(strings.ReplaceAll(file, "\\", "/"), "/")
				if p == "" {
					return &usageError{"merge-request diff --path: not a path"}
				}
				q.Set("path", p)
			}
			res, err := r.client.call(http.MethodGet, withQuery("/api/v1/diff", q), nil, nil)
			if err != nil {
				return err
			}
			return out.bytesOut(res.body)
		}),
	}
	cmd.Flags().StringVar(&file, "path", "", "only this file (lib/a.txt), or this directory (lib/, by its trailing slash)")
	return cmd
}
