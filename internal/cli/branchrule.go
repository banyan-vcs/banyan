// branchrule.go — `branch rule` (docs/client/cli.md §5b): a branch's
// protection rule and the approvals a merge into it needs
// (docs/design/branch-protection.md). Reading is any member's; setting,
// changing and deleting are the repository owner's or a service
// administrator's, which the server checks.
//
// A rule is four settings on one timeline: who may push to the branch
// directly, who may delete it, whether it may be rewound, and how many
// approvals a merge into it needs. `set` writes the whole rule — what a
// flag leaves out takes the rule's default — and `edit` changes only what
// its flags name.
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

// ruleRanks are the circles a rule names, as the API spells them: none
// admits nobody, owner the repository owner, developer every developer.
var ruleRanks = []string{"none", "owner", "developer"}

// ruleLevels are the two-level labels `set` still takes as a shorthand.
var ruleLevels = []string{"protected", "merge-request-only"}

func newBranchRuleCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	parent := &cobra.Command{
		Use:   "rule",
		Short: "branch protection: ls | set | edit | delete",
		Long: `A branch rule is what protects a branch: who may push to it
directly, who may delete it, whether it may be rewound, and how many
approvals a merge into it needs. A rule set with no flags is the default:
the repository owner pushes, nobody deletes, nobody rewinds, and a merge
takes one approval. Under a rule the change arrives as a merge request
that any developer merges once the approvals stand, and a service
administrator stands above the rule.

A rule is set on one timeline: the root repository's by default, or a
directory's own with --sub. A rule on the root's branch also covers that
branch in every directory; a directory's rule only adds to it.

Setting, changing and removing a rule takes the repository owner or a
service administrator.

Deleting is half of a rewrite. Where nobody may rewind the branch, a
developer who may delete it and push it directly does not delete it:
rebuilt, the branch would hold any history. The owner deletes as the
rule says.

The repository is -R's, or the enclosing workspace's.`,
		RunE: familyRun(stderr,
			"branch rule: want ls|set|edit|delete",
			"branch rule: unknown subcommand %q"),
	}
	parent.AddCommand(
		newBranchRuleListCmd(wsRoot, stdout, stderr),
		newBranchRuleSetCmd(wsRoot, stdout, stderr),
		newBranchRuleEditCmd(wsRoot, stdout, stderr),
		newBranchRuleDeleteCmd(wsRoot, stdout, stderr),
	)
	return parent
}

// rulePath is the rule collection of one timeline: the repository's
// branch-rules, narrowed to a directory's own timeline by ?sub=.
func rulePath(r *remote, sub, suffix string) string {
	var q url.Values
	if sub != "" {
		q = url.Values{"sub": {sub}}
	}
	return withQuery(r.repoPath("/branch-rules"+suffix), q)
}

// printRule prints one rule as a line: the timeline, the branch, and the
// four settings.
func printRule(out output, rule apitypes.BranchRule) {
	force := "off"
	if rule.ForcePush {
		force = "on"
	}
	fmt.Fprintf(out.stdout, "%s\t%s\tdirect push %s\tdelete %s\tforce push %s\tapprovals %d\n",
		rule.Anchor, rule.Branch, rule.DirectPush, rule.Delete, force, rule.Approvals)
}

func newBranchRuleListCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var sub string
	cmd := &cobra.Command{
		Use:   "ls [--sub /dir]",
		Short: "the rules the repository carries, one line each",
		Args:  cobra.NoArgs,
		RunE: apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, _ []string) error {
			var res apitypes.ListBranchRulesResponse
			return r.callJSON(out, http.MethodGet, rulePath(r, sub, ""), nil, &res, func() {
				for _, rule := range res.Rules {
					printRule(out, rule)
				}
			})
		}),
	}
	cmd.Flags().StringVar(&sub, "sub", "", "only the rules on this directory's own timeline, such as /lib")
	return cmd
}

// ruleFlags is what `set` and `edit` may name. Every setting is optional:
// what a flag leaves out is the rule's default on `set`, and untouched on
// `edit`.
type ruleFlags struct {
	level, directPush, del, sub string
	forcePush                   bool
	// approvals is -1 when the flag was not given.
	approvals int
}

// addRuleFlags registers the settings on a command.
func addRuleFlags(cmd *cobra.Command, f *ruleFlags, withLevel bool) {
	cmd.Flags().StringVar(&f.directPush, "direct-push", "", "who pushes to the branch directly: none, owner or developer (default owner)")
	cmd.Flags().StringVar(&f.del, "delete", "", "who deletes the branch: none, owner or developer (default none)")
	cmd.Flags().StringVar(&f.sub, "sub", "", "the rule goes on this directory's own timeline, such as /lib (direct-push none is the root's alone)")
	cmd.Flags().IntVar(&f.approvals, "approvals", -1, "approvals a merge into the branch needs, 0 to 9 (default 1)")
	if withLevel {
		cmd.Flags().StringVar(&f.level, "level", "", "shorthand for direct push: protected (the default rule) or merge-request-only (nobody pushes)")
		cmd.Flags().BoolVar(&f.forcePush, "force-push", false, "let a non-fast-forward update land")
		return
	}
	cmd.Flags().BoolVar(&f.forcePush, "force-push", false, "let a non-fast-forward update land; --force-push=false forbids it again")
}

// checkRuleFlags refuses what would only make a confusing request. The
// server has the last word on the settings. An approvals count is either
// not said at all or 0 to 9 — the two commands differ in how "said" shows.
func checkRuleFlags(verb, branch string, f ruleFlags, approvalsSaid bool) error {
	if !among(f.directPush, append([]string{""}, ruleRanks...)) {
		return &usageError{fmt.Sprintf("branch rule %s %s: --direct-push %q (want none, owner or developer)", verb, branch, f.directPush)}
	}
	if !among(f.del, append([]string{""}, ruleRanks...)) {
		return &usageError{fmt.Sprintf("branch rule %s %s: --delete %q (want none, owner or developer)", verb, branch, f.del)}
	}
	said := approvalsSaid || f.approvals != -1
	if said && (f.approvals < 0 || f.approvals > 9) {
		return &usageError{fmt.Sprintf("branch rule %s %s: --approvals %d (want 0 to 9)", verb, branch, f.approvals)}
	}
	if f.level != "" {
		if !among(f.level, ruleLevels) {
			return &usageError{fmt.Sprintf("branch rule %s %s: --level %q (want protected or merge-request-only)", verb, branch, f.level)}
		}
		// The label is direct_push spelled another way; the two have to
		// say the same thing when both are given.
		if f.directPush != "" && ((f.level == "merge-request-only") != (f.directPush == "none")) {
			return &usageError{fmt.Sprintf("branch rule %s %s: --level %s and --direct-push %s disagree", verb, branch, f.level, f.directPush)}
		}
	}
	// The gate is the root's alone: a directory timeline has no merge
	// request for a way in, and the server refuses the rule there.
	if strings.Trim(f.sub, "/") != "" && (f.directPush == "none" || f.level == "merge-request-only") {
		return &usageError{fmt.Sprintf("branch rule %s %s: --sub %s with direct push none (a directory timeline has no merge request; the gate is the root's alone)", verb, branch, f.sub)}
	}
	return nil
}

func newBranchRuleSetCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var f ruleFlags
	cmd := &cobra.Command{
		Use:   "set <branch> [--sub /dir] [--direct-push owner|developer|none] [--delete none|owner|developer] [--force-push] [--approvals <n>] [--level protected|merge-request-only]",
		Short: "set one branch's rule: the whole rule",
		Long: `Writes the whole rule. A setting no flag names takes the rule's
default — the owner pushes, nobody deletes, no rewind, one approval — so
a rule that already exists loses whatever its flags do not name again.
To change one setting and keep the rest, use edit.

The name may carry slashes: a rule can guard release/v2.`,
		Args: cobra.ExactArgs(1),
		RunE: apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, args []string) error {
			if err := checkRuleFlags("set", args[0], f, false); err != nil {
				return err
			}
			body := apitypes.BranchRuleWrite{}
			if f.level != "" {
				body.Level = &f.level
			}
			if f.directPush != "" {
				body.DirectPush = &f.directPush
			}
			if f.del != "" {
				body.Delete = &f.del
			}
			if f.forcePush {
				body.ForcePush = &f.forcePush
			}
			if f.approvals >= 0 {
				n := int32(f.approvals)
				body.Approvals = &n
			}
			return writeRule(r, out, http.MethodPut, rulePath(r, f.sub, "/"+escapePath(args[0])), &body)
		}),
	}
	addRuleFlags(cmd, &f, true)
	return cmd
}

func newBranchRuleEditCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var f ruleFlags
	cmd := &cobra.Command{
		Use:   "edit <branch> [--sub /dir] [--direct-push owner|developer|none] [--delete none|owner|developer] [--force-push[=true|false]] [--approvals <n>]",
		Short: "change the settings a rule names; the others stay",
		Long: `Changes only what its flags name; the rest of the rule stays as
it is. --force-push=false is a change too: it forbids the rewind again.
The rule has to exist — set makes one.`,
		Args: cobra.ExactArgs(1),
	}
	// RunE is set apart: it reads the flags off the command it belongs to.
	cmd.RunE = apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, args []string) error {
		if err := checkRuleFlags("edit", args[0], f, cmd.Flags().Changed("approvals")); err != nil {
			return err
		}
		given := cmd.Flags()
		if !given.Changed("direct-push") && !given.Changed("delete") &&
			!given.Changed("force-push") && !given.Changed("approvals") {
			return &usageError{"branch rule edit: nothing to change (pass --direct-push, --delete, --force-push or --approvals)"}
		}
		body := apitypes.BranchRulePatch{}
		if given.Changed("direct-push") {
			body.DirectPush = &f.directPush
		}
		if given.Changed("delete") {
			body.Delete = &f.del
		}
		if given.Changed("force-push") {
			body.ForcePush = &f.forcePush
		}
		if given.Changed("approvals") {
			n := int32(f.approvals)
			body.Approvals = &n
		}
		return writeRule(r, out, http.MethodPatch, rulePath(r, f.sub, "/"+escapePath(args[0])), &body)
	})
	addRuleFlags(cmd, &f, false)
	return cmd
}

// writeRule sends a rule write and prints the rule the server kept.
func writeRule(r *remote, out output, method, path string, body any) error {
	var rule apitypes.BranchRule
	return r.callJSON(out, method, path, body, &rule, func() {
		printRule(out, rule)
	})
}

func newBranchRuleDeleteCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var sub string
	cmd := &cobra.Command{
		Use:   "delete <branch> [--sub /dir]",
		Short: "remove the rule of one branch",
		Args:  cobra.ExactArgs(1),
		RunE: apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, args []string) error {
			return r.callJSON(out, http.MethodDelete, rulePath(r, sub, "/"+escapePath(args[0])), nil, nil, func() {
				where := " on " + sub
				if sub == "" {
					where = ""
				}
				fmt.Fprintf(out.stdout, "removed the rule on %s%s\n", args[0], where)
			})
		}),
	}
	cmd.Flags().StringVar(&sub, "sub", "", "the rule on this directory's own timeline, such as /lib")
	return cmd
}

// branchRules answers the repository's rules on every timeline.
func (r *remote) branchRules() ([]apitypes.BranchRule, error) {
	var res apitypes.ListBranchRulesResponse
	if _, err := r.client.call(http.MethodGet, r.repoPath("/branch-rules"), nil, &res); err != nil {
		return nil, err
	}
	return res.Rules, nil
}
