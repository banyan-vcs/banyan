// refs.go — the branch and tag families (docs/client/cli.md §5b): the ref
// listing for reading and the ref CAS for writing
// (docs/gateway/service-api.md §3.3). Neither needs a workspace: -R names
// the repository, and a bare `banyan branch` or `banyan tag` still lists
// the enclosing workspace's, as it always did.
//
// Every write compares against the head the listing advertised, which is
// what the server checks: a head that moved in between is a 409 (exit 1),
// never a silent overwrite.
package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/banyan-vcs/banyan/internal/apitypes"
	"github.com/banyan-vcs/banyan/internal/cliproto"
	"github.com/banyan-vcs/banyan/internal/model"
)

const (
	headsPrefix = "refs/heads/"
	tagsPrefix  = "refs/tags/"
)

// refFamily is what differs between branches and tags.
type refFamily struct {
	noun   string
	prefix string
	// sourceFlag names the flag that picks where a new ref starts.
	sourceFlag string
	sourceUse  string
}

var (
	branchFamily = refFamily{noun: "branch", prefix: headsPrefix, sourceFlag: "from", sourceUse: "the branch to start from (default: the default branch)"}
	tagFamily    = refFamily{noun: "tag", prefix: tagsPrefix, sourceFlag: "at", sourceUse: "the commit the tag names (default: the default branch's head)"}
)

func newBranchCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return newRefFamily(wsRoot, stdout, stderr, branchFamily)
}

func newTagCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return newRefFamily(wsRoot, stdout, stderr, tagFamily)
}

func newRefFamily(wsRoot *string, stdout, stderr io.Writer, f refFamily) *cobra.Command {
	list := func(r *remote, out output, _ []string) error { return listRefFamily(r, out, f) }
	parent := &cobra.Command{
		Use:   f.noun,
		Short: fmt.Sprintf("%s refs of a repository: list (bare), or ls | create | delete", f.noun),
		Long: fmt.Sprintf(`Lists the repository's %s refs — bare, or as %s ls.

create and delete go through the ref CAS: the head a listing showed is
the one the server compares against, so a head that moved in between is
a 409 (exit 1), never a silent overwrite. Names are one segment: the
timeline model has no slashes under refs/heads or refs/tags.

With --subtree /dir — or inside a subtree workspace — ls, create, delete
and rename act on that directory's branches: each root branch's view at
the path, and the directory's own. A root branch is listed there too,
and is the root's to create over, rename or delete; the server says so.

The repository is -R's, or the enclosing workspace's.`, f.noun, f.noun),
		Args: cobra.NoArgs,
		RunE: apiRun(wsRoot, true, stdout, stderr, list),
	}
	parent.AddCommand(&cobra.Command{
		Use:   "ls",
		Short: fmt.Sprintf("list %s refs (--json: the refs as an array)", f.noun),
		Args:  cobra.NoArgs,
		RunE:  apiRun(wsRoot, true, stdout, stderr, list),
	})

	var from, message string
	create := &cobra.Command{
		Use:   fmt.Sprintf("create <name> [--%s <%s>]", f.sourceFlag, map[string]string{"from": "branch", "at": "rev"}[f.sourceFlag]),
		Short: fmt.Sprintf("create a %s (--%s picks where it starts)", f.noun, f.sourceFlag),
		Args:  cobra.ExactArgs(1),
		RunE: apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, args []string) error {
			return createRefFamily(r, out, f, args[0], from, message)
		}),
	}
	create.Flags().StringVar(&from, f.sourceFlag, "", f.sourceUse)
	if f.noun == "tag" {
		create.Flags().StringVarP(&message, "message", "m", "", "an annotated tag with this message (a lightweight one without)")
	}
	parent.AddCommand(create)

	var force bool
	del := &cobra.Command{
		Use:   "delete <name>",
		Short: fmt.Sprintf("delete a %s by its advertised head", f.noun),
		Args:  cobra.ExactArgs(1),
		RunE: apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, args []string) error {
			return deleteRefFamily(r, out, f, args[0], force)
		}),
	}
	if f.noun == "branch" {
		del.Flags().BoolVar(&force, "force", false, "delete the default branch, or a branch that has a rule, too")
	}
	parent.AddCommand(del)
	if f.noun == "branch" {
		parent.AddCommand(&cobra.Command{
			Use:   "rename <old> <new>",
			Short: "create <new> at <old>'s head, then delete <old>",
			Long: `The API has no rename: this is two writes, the new branch first. A
branch with a rule takes its rule along, on every timeline — set on the
new name, then removed from the old — which only the repository owner and
a service administrator may do. The new name must carry no rule of its
own: the carried one would overwrite it. If a write fails, the message
says what was left standing.`,
			Args: cobra.ExactArgs(2),
			RunE: apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, args []string) error {
				return renameBranch(r, out, args[0], args[1])
			}),
		})
	}
	if f.noun == "branch" {
		parent.AddCommand(newBranchRuleCmd(wsRoot, stdout, stderr))
	}
	return parent
}

// listRefFamily prints one line per ref: the head, shortened, and the
// name without its prefix — the listing the workspace commands always
// printed. Under --json it is the refs of this family as an array.
func listRefFamily(r *remote, out output, f refFamily) error {
	refs, err := r.listRefs()
	if err != nil {
		return err
	}
	var own []apitypes.Ref
	if out.machine() {
		own = make([]apitypes.Ref, 0, len(refs.Refs)) // an empty family is [], never null
	}
	for _, ref := range refs.Refs {
		if strings.HasPrefix(ref.Name, f.prefix) {
			own = append(own, ref)
		}
	}
	if out.machine() {
		return emitJSON(out, own) // a narrowed answer: built here, not the server's bytes
	}
	for _, ref := range own {
		fmt.Fprintf(out.stdout, "%s %s\n", short(ref.Head), strings.TrimPrefix(ref.Name, f.prefix))
	}
	return nil
}

// checkRefName refuses what would only make a confusing request. The
// server has the last word on names; this catches the typos.
func checkRefName(f refFamily, name string) error {
	if name == "" || strings.ContainsAny(name, " \t\r\n") || strings.HasPrefix(name, "-") {
		return &usageError{fmt.Sprintf("%s name %q: not a name", f.noun, name)}
	}
	if strings.Contains(name, "/") {
		return &usageError{fmt.Sprintf("%s name %q: one segment, no slashes (the timeline model)", f.noun, name)}
	}
	return nil
}

// createRefFamily creates one ref by the CAS: old is zero, so an existing
// name is a 409 rather than a move. The start is a branch's advertised
// head, a tag's, or an object id spelled out.
func createRefFamily(r *remote, out output, f refFamily, name, from, message string) error {
	if err := checkRefName(f, name); err != nil {
		return err
	}
	if f.noun == "tag" && r.sub != "" {
		return &usageError{"tags live in the root repository: drop --subtree"}
	}
	full := f.prefix + name
	refs, err := r.listRefs()
	if err != nil {
		return err
	}
	target, origin := headOf(refs.Refs, "HEAD"), "HEAD"
	if from != "" {
		target, origin = resolveAdvertised(refs.Refs, from), from
		if target == "" && len(from) >= 4 && allHex(from) {
			// An abbreviated object id: the one commit it names.
			target, _ = r.resolveCommit(from)
		}
	}
	if target == "" {
		if from == "" {
			return &usageError{fmt.Sprintf("cannot create %s: repository %s is empty", full, r.repo)}
		}
		return &usageError{fmt.Sprintf("unknown revision %q: not a branch, a tag or an object id", from)}
	}
	kind := ""
	if f.noun == "tag" && message != "" {
		// An annotated tag is an object of its own, uploaded first; the
		// ref then names the tag, as git expects.
		algo, err := r.algorithm()
		if err != nil {
			return err
		}
		body := tagObject(r, name, target, message)
		oid := string(model.ObjectOID(model.TagType, body, algo))
		if err := r.client.putObjects(r.repo, []cliproto.ObjectRecord{{OID: oid, Type: "tag", Data: body}}); err != nil {
			return err
		}
		target, kind = oid, "annotated, "
	}
	return r.callJSON(out, http.MethodPost, "/api/v1/refs", apitypes.UpdateRefRequest{
		Repo: r.repo, Name: full, Old: "", New: target, Sub: r.subtree(),
	}, nil, func() {
		fmt.Fprintf(out.stdout, "created %s at %s (%sfrom %s)\n", full, short(target), kind, origin)
	})
}

// resolveAdvertised is where a revision names: a branch's or a tag's
// advertised head, or the object id itself.
func resolveAdvertised(refs []apitypes.Ref, rev string) string {
	if head := headOf(refs, headsPrefix+rev); head != "" {
		return head
	}
	if head := headOf(refs, tagsPrefix+rev); head != "" {
		return head
	}
	if isOID(rev) {
		return rev
	}
	return ""
}

// deleteRefFamily deletes by the advertised head: the CAS turns a head
// that moved into a 409 instead of removing what someone else just pushed.
// The default branch takes --force, and so does a branch with a rule; the
// server is the one that says so — on a deployment with an auth service or
// without one.
func deleteRefFamily(r *remote, out output, f refFamily, name string, force bool) error {
	if err := checkRefName(f, name); err != nil {
		return err
	}
	full := f.prefix + name
	refs, err := r.listRefs()
	if err != nil {
		return err
	}
	head := headOf(refs.Refs, full)
	if head == "" {
		return &usageError{fmt.Sprintf("%s does not exist in %s", full, r.repo)}
	}
	req := apitypes.UpdateRefRequest{Repo: r.repo, Name: full, Old: head, New: "", Sub: r.subtree()}
	if force {
		req.Force = &force
	}
	if _, done, err := r.call(out, http.MethodPost, "/api/v1/refs", req, nil); err != nil || done {
		if api, ok := err.(*apiError); ok {
			switch api.Code {
			case "FORCE_REQUIRED":
				return &usageError{api.Message + ": pass --force to delete it"}
			case "SHARED_BRANCH":
				// A directory lists the root's branches; it does not own them.
				return &usageError{api.Message + ": delete it in the root repository"}
			}
		}
		return err
	}
	fmt.Fprintf(out.stdout, "deleted %s (was %s)\n", full, short(head))
	return nil
}

// renameBranch is two writes — the new branch at the old one's head, then
// the old one deleted by that same head — and four when the branch has a
// rule (docs/design/branch-protection.md §8): the rule follows the branch.
// It is set on the new name first, the new branch stands, then the rule
// leaves the old name and the old branch is deleted unruled. The other way
// round the rule's no-deletions refuses the second write and leaves two
// branches behind. A ruled branch is therefore the repository owner's or a
// service administrator's to rename, and the CLI says so before it acts.
// A name that exists already is the server's 409 on the branch write. The
// default branch is refused before either: its name is the repository's
// HEAD, the server refuses the deletion that would finish the rename, and
// the new branch would stay.
func renameBranch(r *remote, out output, oldName, newName string) error {
	for _, name := range []string{oldName, newName} {
		if err := checkRefName(branchFamily, name); err != nil {
			return err
		}
	}
	if oldName == newName {
		return &usageError{"rename: the two names are the same"}
	}
	refs, err := r.listRefs()
	if err != nil {
		return err
	}
	head := headOf(refs.Refs, headsPrefix+oldName)
	if head == "" {
		return &usageError{fmt.Sprintf("%s%s does not exist in %s", headsPrefix, oldName, r.repo)}
	}
	// Not skipped when the registry cannot be read: an unknown default
	// branch is no licence to leave the repository's HEAD in the air.
	summary, err := r.summary()
	if err != nil {
		return err
	}
	if summary.DefaultBranch == oldName {
		return &usageError{fmt.Sprintf("%s%s is the default branch of %s and cannot be renamed", headsPrefix, oldName, r.repo)}
	}
	if r.sub != "" {
		// A name the root has is the whole repository's: the second write
		// could not delete it, so the first is not made either
		// (docs/design/subtree-parity.md §5).
		roots, err := r.rootRefs()
		if err != nil {
			return err
		}
		if headOf(roots, headsPrefix+oldName) != "" {
			return &usageError{fmt.Sprintf("rename: %s%s in %s%s is a branch of the whole repository — the root renames it", headsPrefix, oldName, r.repo, r.sub)}
		}
	}

	rules, err := auditRenameRules(r, oldName, newName, r.sub)
	if err != nil {
		return err
	}
	if err := carryBranchRules(r, newName, rules); err != nil {
		return err
	}
	if _, err := r.client.call(http.MethodPost, "/api/v1/refs", apitypes.UpdateRefRequest{
		Repo: r.repo, Name: headsPrefix + newName, Old: "", New: head, Sub: r.subtree(),
	}, nil); err != nil {
		uncarryBranchRules(r, newName, rules)
		return err
	}
	for _, rule := range rules {
		if err := moveBranchRule(r, http.MethodDelete, oldName, rule, nil); err != nil {
			return fmt.Errorf("%s%s was created and carries the rule, but the rule stayed on %s%s too: %w",
				headsPrefix, newName, headsPrefix, oldName, err)
		}
	}
	if _, err := r.client.call(http.MethodPost, "/api/v1/refs", apitypes.UpdateRefRequest{
		Repo: r.repo, Name: headsPrefix + oldName, Old: head, New: "", Sub: r.subtree(),
	}, nil); err != nil {
		return fmt.Errorf("%s%s was created, but deleting %s%s failed: %w", headsPrefix, newName, headsPrefix, oldName, err)
	}
	if out.machine() {
		return emitJSON(out, struct {
			From  string `json:"from"`
			To    string `json:"to"`
			Head  string `json:"head"`
			Rules int    `json:"rules"`
		}{oldName, newName, head, len(rules)})
	}
	fmt.Fprintf(out.stdout, "renamed %s%s -> %s%s (%s)\n", headsPrefix, oldName, headsPrefix, newName, short(head))
	return nil
}

// auditRenameRules collects the rules on oldName — on the root's timelines,
// or, on a subtree, on that directory's alone: the root's rules stay with
// the root's branch of the name — refuses if newName already has a rule,
// and verifies that the caller is allowed to carry rules.
func auditRenameRules(r *remote, oldName, newName, sub string) ([]apitypes.BranchRule, error) {
	all, err := r.branchRules()
	if err != nil {
		return nil, err
	}
	var rules, taken []apitypes.BranchRule
	for _, rule := range all {
		if sub != "" && rule.Anchor != sub {
			continue
		}
		switch rule.Branch {
		case oldName:
			rules = append(rules, rule)
		case newName:
			taken = append(taken, rule)
		}
	}
	if len(taken) > 0 {
		return nil, &usageError{fmt.Sprintf("rename: %s%s already has a rule, which the rename would overwrite — remove it first or choose another name",
			headsPrefix, newName)}
	}
	if len(rules) > 0 {
		var standing apitypes.RepoOwnerResponse
		if _, err := r.client.call(http.MethodGet, r.repoPath("/owner"), nil, &standing); err != nil {
			return nil, err
		}
		if standing.ViewerRank != apitypes.RepoRankOwner && standing.ViewerRank != apitypes.RepoRankAdmin {
			return nil, &usageError{fmt.Sprintf("rename: %s%s has a rule, so the repository owner or a service administrator renames it; you stand as a %s in %s",
				headsPrefix, oldName, standing.ViewerRank, r.repo)}
		}
	}
	return rules, nil
}

// moveBranchRule sets one rule on a branch, or removes it. The timeline it
// sits on follows it.
func moveBranchRule(r *remote, method, branch string, rule apitypes.BranchRule, body any) error {
	sub := ""
	if rule.Anchor != "/" {
		sub = rule.Anchor
	}
	_, err := r.client.call(method, rulePath(r, sub, "/"+escapePath(branch)), body, nil)
	return err
}

func carryBranchRules(r *remote, newName string, rules []apitypes.BranchRule) error {
	for _, rule := range rules {
		err := moveBranchRule(r, http.MethodPut, newName, rule, apitypes.BranchRuleWrite{
			DirectPush: stringPtr(string(rule.DirectPush)), Delete: stringPtr(string(rule.Delete)),
			ForcePush: &rule.ForcePush, Approvals: &rule.Approvals,
		})
		if err != nil {
			uncarryBranchRules(r, newName, rules)
			return fmt.Errorf("rename: carrying the rule to %s%s: %w", headsPrefix, newName, err)
		}
	}
	return nil
}

func uncarryBranchRules(r *remote, newName string, rules []apitypes.BranchRule) {
	for _, rule := range rules {
		_ = moveBranchRule(r, http.MethodDelete, newName, rule, nil)
	}
}

// stringPtr is a string the contract's optional fields ask for by address.
func stringPtr(s string) *string { return &s }

// rootRefs is the root repository's listing whatever subtree the remote is
// on: the root's branches are the ones a subtree does not own.
func (r *remote) rootRefs() ([]apitypes.Ref, error) {
	var refs apitypes.ListRefsResponse
	q := url.Values{"repo": {r.repo}}
	if _, err := r.client.call(http.MethodGet, "/api/v1/refs"+withQuery("", q), nil, &refs); err != nil {
		return nil, err
	}
	return refs.Refs, nil
}

// tagObject is git's annotated tag: the commit it names, its own name,
// the tagger and the message. The tagger is who the caller acts as.
func tagObject(r *remote, name, target, message string) []byte {
	author, email := r.author("", "")
	if !strings.HasSuffix(message, "\n") {
		message += "\n"
	}
	return []byte(fmt.Sprintf("object %s\ntype commit\ntag %s\ntagger %s <%s> %d +0000\n\n%s",
		target, name, author, email, time.Now().Unix(), message))
}
