// branchrule.go — `branch rule` (docs/client/cli.md §5b): a branch's
// protection level and the approvals a merge into it needs
// (docs/design/merge-requests.md). Reading is any member's; setting and
// deleting need admin rank on the repository, which the server checks.
package cli

import (
	"fmt"
	"io"
	"net/http"

	"github.com/spf13/cobra"

	"github.com/banyan-vcs/banyan/internal/apitypes"
)

// ruleLevels are the levels a rule can have, as the API spells them.
var ruleLevels = []string{"protected", "merge-request-only"}

func newBranchRuleCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	parent := &cobra.Command{
		Use:   "rule",
		Short: "branch protection: ls | set | delete",
		Long: `A branch rule is a branch's protection level and the approvals a merge
into it needs. protected: a record that owners push to the branch
directly; who actually may push is the deployment's policy (the console
project's protected branches, or auth protected_branches), not this rule.
merge-request-only: nobody does; changes arrive through a merge request
with the approvals, and one is the default.

The repository is -R's, or the enclosing workspace's.`,
		RunE: familyRun(stderr,
			"branch rule: want ls|set|delete",
			"branch rule: unknown subcommand %q"),
	}
	parent.AddCommand(
		&cobra.Command{
			Use:   "ls",
			Short: "the branches that have a rule",
			Args:  cobra.NoArgs,
			RunE: apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, _ []string) error {
				var res apitypes.ListBranchRulesResponse
				_, done, err := r.call(out, http.MethodGet, r.repoPath("/branch-rules"), nil, &res)
				if err != nil || done {
					return err
				}
				for _, rule := range res.Rules {
					fmt.Fprintf(out.stdout, "%s\t%s\tapprovals %d\n", rule.Branch, rule.Level, rule.Approvals)
				}
				return nil
			}),
		},
		newBranchRuleSetCmd(wsRoot, stdout, stderr),
		&cobra.Command{
			Use:   "delete <branch>",
			Short: "remove the rule of one branch",
			Args:  cobra.ExactArgs(1),
			RunE: apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, args []string) error {
				if _, done, err := r.call(out, http.MethodDelete, r.repoPath("/branch-rules/"+escapePath(args[0])), nil, nil); err != nil || done {
					return err
				}
				fmt.Fprintf(out.stdout, "removed the rule on %s\n", args[0])
				return nil
			}),
		},
	)
	return parent
}

// newBranchRuleSetCmd is `branch rule set`. Unlike the branch commands
// beside it, the name may carry slashes: a rule can guard release/v2.
func newBranchRuleSetCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var level string
	var approvals int
	cmd := &cobra.Command{
		Use:   "set <branch> --level protected|merge-request-only [--approvals <n>]",
		Short: "set one branch's rule",
		Args:  cobra.ExactArgs(1),
		RunE: apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, args []string) error {
			if !among(level, ruleLevels) {
				return &usageError{fmt.Sprintf("branch rule set: --level is required (want protected or merge-request-only, got %q)", level)}
			}
			if approvals < 0 || approvals > 9 {
				return &usageError{fmt.Sprintf("branch rule set: --approvals %d (want 0 to 9)", approvals)}
			}
			res, done, err := r.call(out, http.MethodPut, r.repoPath("/branch-rules/"+escapePath(args[0])),
				apitypes.SetBranchRuleRequest{Level: level, Approvals: int32(approvals)}, nil)
			if err != nil || done {
				return err
			}
			var rule apitypes.BranchRule
			if err := res.decode(&rule); err != nil {
				return err
			}
			fmt.Fprintf(out.stdout, "%s\t%s\tapprovals %d\n", rule.Branch, rule.Level, rule.Approvals)
			return nil
		}),
	}
	cmd.Flags().StringVar(&level, "level", "", "protected or merge-request-only (required)")
	cmd.Flags().IntVar(&approvals, "approvals", 0, "approvals a merge into the branch needs, 0 to 9 (default: 1 for merge-request-only)")
	return cmd
}
