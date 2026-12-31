// repos.go — the repository and group families (docs/client/cli.md §5b):
// the registry, its labels, hierarchy and membership, all over the REST
// contract. A bare `banyan repo` or `banyan group` lists (repo used to
// refuse); the rest is repo create | show | edit | delete | rename |
// members | member, and group create | delete | members | member.
package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/banyan-vcs/banyan/internal/apitypes"
	"github.com/banyan-vcs/banyan/internal/model"
)

func newRepoCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	list := func(r *remote, out output, _ []string) error { return listRepos(r, out) }
	ls := &cobra.Command{
		Use:   "ls",
		Short: "list repositories as a tree (--json: the registry's answer)",
		Args:  cobra.NoArgs,
		RunE:  apiRun(wsRoot, false, stdout, stderr, list),
	}
	parent := &cobra.Command{
		Use:   "repo",
		Short: "repositories: ls (bare) | create | show | edit | delete | rename | members | member | force-push | placement",
		Long: `The repository registry over the REST contract. Bare, or as repo ls, it
lists every repository the server holds as a tree. repo delete removes a
repository for good, with everything keyed by its name; it takes an
administrator and there is no undo.

A subcommand about one repository takes its name as a positional; without
one it is -R's, or the enclosing workspace's.`,
		Args: cobra.NoArgs,
		RunE: apiRun(wsRoot, false, stdout, stderr, list),
	}
	parent.AddCommand(
		ls,
		newRepoCreateCmd(wsRoot, stdout, stderr),
		newRepoShowCmd(wsRoot, stdout, stderr),
		newRepoEditCmd(wsRoot, stdout, stderr),
		newRepoDeleteCmd(wsRoot, stdout, stderr),
		newRepoRenameCmd(wsRoot, stdout, stderr),
		newRepoMembersCmd(wsRoot, stdout, stderr),
		newRepoMemberCmd(wsRoot, stdout, stderr),
		newRepoForcePushCmd(wsRoot, stdout, stderr),
		newRepoPlacementCmd(wsRoot, stdout, stderr),
	)
	return parent
}

func newRepoCreateCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var description, parent, group, from, authorization string
	cmd := &cobra.Command{
		Use:   "create <name> [-d <text>] [--parent <repo>] [--group <name>] | --import <url> [name]",
		Short: "create a repository, empty or imported from a remote by the server",
		Long: `Create a repository. Empty, the name is the positional; -d, --parent
and --group describe it. With --import the server fetches an http(s)
remote and builds the repository from it (docs/gateway/authorization.md
§8d): the remote's HEAD becomes the default branch, and the name may be
left out when the URL's last segment names it. --authorization is the
Authorization header the server sends the remote — a Basic header built
from a token, for example; - reads it from stdin, so the secret stays
out of the command line. It is used for the fetch and not recorded. A
local repository goes up with banyan import instead; this one has the
server fetch, and the command waits for as long as that takes.`,
		Args: func(_ *cobra.Command, args []string) error {
			if from != "" {
				return cobra.MaximumNArgs(1)(nil, args)
			}
			return cobra.ExactArgs(1)(nil, args)
		},
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			if from == "" {
				if authorization != "" {
					return &usageError{"repo create: --authorization goes with --import"}
				}
				req := apitypes.CreateRepoRequest{Name: args[0]}
				if description != "" {
					req.Description = &description
				}
				if parent != "" {
					req.Parent = &parent
				}
				if group != "" {
					req.Group = &group
				}
				var created apitypes.CreateRepoResponse
				return r.callJSON(out, http.MethodPost, "/api/v1/repos", req, &created, func() {
					if created.Parent != "" {
						fmt.Fprintf(out.stdout, "created %s under %s\n", created.Name, created.Parent)
					} else {
						fmt.Fprintf(out.stdout, "created %s\n", created.Name)
					}
				})
			}
			if description != "" || parent != "" || group != "" {
				return &usageError{"repo create: -d, --parent and --group describe an empty repository; set them with repo edit after the import"}
			}
			if !strings.HasPrefix(from, "http://") && !strings.HasPrefix(from, "https://") {
				return &usageError{"repo create: --import wants an http(s) URL; SSH remotes are not served"}
			}
			if authorization == "-" {
				line, err := bufio.NewReader(os.Stdin).ReadString('\n')
				if err != nil && line == "" {
					return fmt.Errorf("stdin: %w", err)
				}
				authorization = strings.TrimSpace(line)
			}
			req := apitypes.ImportRepoRequest{Url: from}
			if len(args) == 1 {
				req.Name = &args[0]
			}
			if authorization != "" {
				req.SourceAuthorization = &authorization
			}
			var imported apitypes.ImportRepoResponse
			return r.callJSONLong(out, http.MethodPost, "/api/v1/imports", req, &imported, func() {
				fmt.Fprintf(out.stdout, "imported %s from %s · %d refs · default branch %s\n",
					imported.Repo, withoutUserInfo(imported.Url), imported.Refs, imported.DefaultBranch)
			})
		}),
	}
	cmd.Flags().StringVarP(&description, "description", "d", "", "the display one-liner")
	cmd.Flags().StringVar(&parent, "parent", "", "nest under this repository")
	cmd.Flags().StringVar(&group, "group", "", "label it with this group")
	cmd.Flags().StringVar(&from, "import", "", "the server fetches this http(s) remote and builds the repository from it; the name may be left out")
	cmd.Flags().StringVar(&authorization, "authorization", "", "with --import: the Authorization header for the remote; - reads it from stdin")
	return cmd
}

// withoutUserInfo is a URL without the credential its userinfo carried:
// a line that echoes a remote must not echo its secret.
func withoutUserInfo(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.User = nil
	return u.String()
}

func newRepoShowCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "show [repo]",
		Short: "one repository: branch, algorithm, hierarchy, label, size",
		Args:  cobra.MaximumNArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			r, err := r.scoped(args)
			if err != nil {
				return err
			}
			return showRepo(r, out)
		}),
	}
}

func newRepoEditCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var c editChange
	cmd := &cobra.Command{
		Use:   "edit [repo] [--description <text>] [--group <name>] [--parent <repo>] [--owner <user>]",
		Short: "change a repository's description, group label, parent or owner",
		Long: `Each flag given is one change, and an empty value clears what it
names: --parent "" moves the repository back to the root, --owner "" leaves
the repository without one. --group and --owner take the repository owner
or a service administrator, and --parent an administrator. A repository
that names no owner takes its first one from an administrator. The
changes land one after another, so a refused one leaves the ones before it
applied.`,
		Args: cobra.MaximumNArgs(1),
	}
	// RunE is set apart: it reads the flags off the command it belongs to.
	cmd.RunE = apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
		r, err := r.scoped(args)
		if err != nil {
			return err
		}
		return editRepo(r, out, cmd.Flags(), c)
	})
	cmd.Flags().StringVarP(&c.description, "description", "d", "", "the display one-liner")
	cmd.Flags().StringVar(&c.group, "group", "", "label it with this group")
	cmd.Flags().StringVar(&c.parent, "parent", "", "move it under this repository")
	cmd.Flags().StringVar(&c.owner, "owner", "", "make this user the repository owner")
	return cmd
}

// newRepoDeleteCmd wraps DELETE /api/v1/repos/{repo}. It asks nothing: the
// server has already answered for the name (404 for one that is not there)
// and for the rank (403), and a prompt is nothing an agent can answer.
func newRepoDeleteCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "delete [repo]",
		Short: "delete a repository with everything keyed by it (admin; there is no undo)",
		Args:  cobra.MaximumNArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			r, err := r.scoped(args)
			if err != nil {
				return err
			}
			return r.callJSON(out, http.MethodDelete, "/api/v1/repos/"+url.PathEscape(r.repo), nil, nil, func() {
				fmt.Fprintf(out.stdout, "deleted repository %s\n", r.repo)
			})
		}),
	}
}

func newRepoRenameCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "rename <old> <new>",
		Short: "rename a repository (names are flat; nothing moves)",
		Args:  cobra.ExactArgs(2),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			var renamed apitypes.RenameRepoResponse
			return r.callJSON(out, http.MethodPost, "/api/v1/repos/"+url.PathEscape(args[0])+"/rename",
				apitypes.RenameRepoRequest{To: args[1]}, &renamed, func() {
					fmt.Fprintf(out.stdout, "renamed %s -> %s\n", renamed.From, renamed.To)
				})
		}),
	}
}

func newRepoMembersCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "members [repo]",
		Short: "the repository's membership: direct rows, then inherited ones",
		Args:  cobra.MaximumNArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			r, err := r.scoped(args)
			if err != nil {
				return err
			}
			var members apitypes.ListRepoMembersResponse
			return r.callJSON(out, http.MethodGet, r.repoPath("/members"), nil, &members, func() {
				for _, m := range members.Members {
					line := m.User + "\t" + string(m.Rank)
					if m.ViaGroup != "" {
						line += "\t(via group " + m.ViaGroup + ")"
					}
					fmt.Fprintln(out.stdout, line)
				}
			})
		}),
	}
}

type memberSpec struct {
	long        string
	addUse      string
	addShort    string
	removeUse   string
	removeShort string
	args        cobra.PositionalArgs
	set         func(r *remote, out output, args []string, rank string) error
}

func newMemberCmd(wsRoot *string, stdout, stderr io.Writer, spec memberSpec) *cobra.Command {
	var rank string
	add := &cobra.Command{
		Use:   spec.addUse,
		Short: spec.addShort,
		Args:  spec.args,
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			if rank == "" {
				rank = "developer"
			}
			return spec.set(r, out, args, rank)
		}),
	}
	add.Flags().StringVar(&rank, "rank", "", "viewer, developer or owner (default developer)")
	remove := &cobra.Command{
		Use:   spec.removeUse,
		Short: spec.removeShort,
		Args:  spec.args,
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			return spec.set(r, out, args, "")
		}),
	}
	member := &cobra.Command{
		Use:   "member",
		Short: "membership: add | remove",
		Long:  spec.long,
	}
	member.AddCommand(add, remove)
	return member
}

func printMemberChange(w io.Writer, user, rank, target string) {
	if rank == "" {
		fmt.Fprintf(w, "removed %s from %s\n", user, target)
	} else {
		fmt.Fprintf(w, "%s is %s of %s\n", user, rank, target)
	}
}

func newRepoMemberCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return newMemberCmd(wsRoot, stdout, stderr, memberSpec{
		long: `The repository's member table is the repository owner's to change — the
one named when it was created, or a member of owner rank, direct or
inherited — or a service administrator's. Anybody else answers FORBIDDEN.`,
		addUse:      "add [repo] <user> [--rank viewer|developer|owner]",
		addShort:    "grant a user a direct rank (default developer)",
		removeUse:   "remove [repo] <user>",
		removeShort: "remove the direct grant",
		args:        cobra.RangeArgs(1, 2),
		set: func(r *remote, out output, args []string, rank string) error {
			r, user, err := r.repoAndUser(args)
			if err != nil {
				return err
			}
			return setRepoMember(r, out, user, rank)
		},
	})
}

// repoAndUser settles `member add [repo] <user>`: two positionals are the
// repository and the user; one is the user, on the repository the flags or
// the workspace named.
func (r *remote) repoAndUser(args []string) (*remote, string, error) {
	if len(args) == 2 {
		return r.named(args[0]), args[1], nil
	}
	scoped, err := r.scoped(nil)
	if err != nil {
		return nil, "", err
	}
	return scoped, args[0], nil
}

func setRepoMember(r *remote, out output, user, rank string) error {
	var answer apitypes.RepoMemberResponse
	return r.callJSON(out, http.MethodPut, r.repoPath("/members"),
		apitypes.SetRepoMemberRequest{User: user, Rank: rank}, &answer, func() {
			printMemberChange(out.stdout, answer.User, rankOf(rank, string(answer.Rank)), answer.Repo)
		})
}

func rankOf(requested, actual string) string {
	if requested == "" {
		return ""
	}
	return actual
}

// listRepos prints the registry as a tree: children indent two spaces per
// level under their parent. The server lists name-ordered; a row whose
// parent is missing from the listing is shown as a root.
func listRepos(r *remote, out output) error {
	var listing apitypes.ListReposResponse
	if _, done, err := r.call(out, http.MethodGet, "/api/v1/repos", nil, &listing); err != nil || done {
		return err
	}
	known := map[string]bool{}
	for _, repo := range listing.Repos {
		known[repo.Id] = true
	}
	children := map[string][]int{}
	var roots []int
	for i, repo := range listing.Repos {
		if repo.Parent != nil && *repo.Parent != repo.Id && known[*repo.Parent] {
			children[*repo.Parent] = append(children[*repo.Parent], i)
		} else {
			roots = append(roots, i)
		}
	}
	var walk func(i, depth int)
	walk = func(i, depth int) {
		repo := listing.Repos[i]
		fmt.Fprintf(out.stdout, "%s%s\t%s (%s)\n", strings.Repeat("  ", depth), repo.Id, repo.DefaultBranch, repo.Algorithm)
		for _, c := range children[repo.Id] {
			walk(c, depth+1)
		}
	}
	for _, i := range roots {
		walk(i, 0)
	}
	return nil
}

// repoView is one repository as `repo show` reports it: the registry row
// with the label and the footprint that live behind their own operations.
// What is absent is an empty string or zero, never null.
type repoView struct {
	Id            string `json:"id"`
	DefaultBranch string `json:"defaultBranch"`
	Algorithm     string `json:"algorithm"`
	Description   string `json:"description"`
	Parent        string `json:"parent"`
	UpdatedAt     int64  `json:"updatedAt"`
	Group         string `json:"group"`
	Owner         string `json:"owner"`
	SizeBytes     int64  `json:"sizeBytes"`
	Packs         int32  `json:"packs"`
}

// showRepo is one repository as the registry sees it, with the label and
// the footprint that live behind their own operations.
func showRepo(r *remote, out output) error {
	summary, err := r.summary()
	if err != nil {
		return err
	}
	var label apitypes.RepoGroupResponse
	if _, err := r.client.call(http.MethodGet, r.repoPath("/group"), nil, &label); err != nil {
		return err
	}
	var size apitypes.RepoSizeResponse
	if _, err := r.client.call(http.MethodGet, r.repoPath("/size"), nil, &size); err != nil {
		return err
	}
	view := repoView{
		Id: summary.Id, DefaultBranch: summary.DefaultBranch, Algorithm: summary.Algorithm,
		Group: label.Group, SizeBytes: size.Bytes, Packs: size.Packs,
	}
	if summary.Description != nil {
		view.Description = *summary.Description
	}
	if summary.Parent != nil {
		view.Parent = *summary.Parent
	}
	if summary.UpdatedAt != nil {
		view.UpdatedAt = *summary.UpdatedAt
	}
	if summary.Owner != nil {
		view.Owner = *summary.Owner
	}
	if out.machine() {
		return emitJSON(out, view)
	}
	fmt.Fprintf(out.stdout, "%s\t%s, default branch %s\n", view.Id, view.Algorithm, view.DefaultBranch)
	if view.Parent != "" {
		fmt.Fprintf(out.stdout, "parent\t%s\n", view.Parent)
	}
	if view.Group != "" {
		fmt.Fprintf(out.stdout, "group\t%s\n", view.Group)
	}
	if view.Owner != "" {
		fmt.Fprintf(out.stdout, "owner\t%s\n", view.Owner)
	}
	if view.UpdatedAt != 0 {
		fmt.Fprintf(out.stdout, "updated\t%s\n", time.Unix(view.UpdatedAt, 0).UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(out.stdout, "size\t%s in %d packs\n", humanBytes(size.Bytes), size.Packs)
	if view.Description != "" {
		fmt.Fprintf(out.stdout, "description\t%s\n", view.Description)
	}
	return nil
}

// summary finds the repository in the registry and caches its hash
// algorithm on the way.
func (r *remote) summary() (*apitypes.RepoSummary, error) {
	var listing apitypes.ListReposResponse
	if _, err := r.client.call(http.MethodGet, "/api/v1/repos", nil, &listing); err != nil {
		return nil, err
	}
	for i := range listing.Repos {
		if listing.Repos[i].Id == r.repo {
			algo := model.SHA1
			if listing.Repos[i].Algorithm == "sha256" {
				algo = model.SHA256
			}
			r.algo = &algo
			return &listing.Repos[i], nil
		}
	}
	return nil, &usageError{fmt.Sprintf("repository %q is not registered on %s", r.repo, r.server)}
}

// editChange is what `repo edit` was asked to change.
type editChange struct {
	description, group, parent, owner string
}

// editRepo applies each flag that was given as its own operation; an empty
// value clears what it names. Under --json every answer is printed, keyed
// by what it changed.
func editRepo(r *remote, out output, given *pflag.FlagSet, c editChange) error {
	type change struct {
		key, path, said string
		body            any
	}
	var changes []change
	add := func(key, path, value, set, cleared string, body any) {
		said := set
		if value == "" {
			said = cleared
		}
		changes = append(changes, change{key, path, said, body})
	}
	if given.Changed("description") {
		add("description", "/description", c.description, "description set", "description cleared",
			apitypes.SetRepoDescriptionRequest{Description: c.description})
	}
	if given.Changed("group") {
		add("group", "/group", c.group, "labelled with group "+c.group, "group label removed",
			apitypes.SetRepoGroupRequest{Group: c.group})
	}
	if given.Changed("parent") {
		add("parent", "/parent", c.parent, "moved under "+c.parent, "moved back to the root",
			apitypes.SetRepoParentRequest{Parent: c.parent})
	}
	if given.Changed("owner") {
		add("owner", "/owner", c.owner, "owner set to "+c.owner, "owner cleared",
			apitypes.SetRepoOwnerRequest{Owner: c.owner})
	}
	if len(changes) == 0 {
		return &usageError{"repo edit: nothing to change (pass --description, --group, --parent or --owner)"}
	}
	answers := map[string]any{}
	for _, ch := range changes {
		res, err := r.client.call(http.MethodPut, r.repoPath(ch.path), ch.body, nil)
		if err != nil {
			return err
		}
		var answer any
		if json.Unmarshal(res.body, &answer) != nil {
			answer = string(res.body)
		}
		answers[ch.key] = answer
		if !out.machine() {
			fmt.Fprintf(out.stdout, "%s: %s\n", r.repo, ch.said)
		}
	}
	if out.machine() {
		return emitJSON(out, answers)
	}
	return nil
}

// humanBytes renders a size the way people read one.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

// --- groups ---

// groupPath is /api/v1/groups/<name> followed by suffix.
func groupPath(name, suffix string) string { return "/api/v1/groups/" + url.PathEscape(name) + suffix }

func listGroups(r *remote, out output, _ []string) error {
	var listing apitypes.ListGroupsResponse
	return r.callJSON(out, http.MethodGet, "/api/v1/groups", nil, &listing, func() {
		for _, g := range listing.Groups {
			fmt.Fprintf(out.stdout, "%s\t%s\t%s\n", g.Name, g.CreatedBy, g.Description)
		}
	})
}

func newGroupCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	parent := &cobra.Command{
		Use:   "group",
		Short: "groups: ls (bare) | create | delete | members | member",
		Long: `A group labels repositories and carries a member table that every
labelled repository inherits. Bare, or as group ls, it lists them.
Deleting one is the group's creator's or a service administrator's to do;
it removes the members and labels with it, and no confirmation is asked.`,
		Args: cobra.NoArgs,
		RunE: apiRun(wsRoot, false, stdout, stderr, listGroups),
	}
	parent.AddCommand(
		newGroupLsCmd(wsRoot, stdout, stderr),
		newGroupCreateCmd(wsRoot, stdout, stderr),
		newGroupDeleteCmd(wsRoot, stdout, stderr),
		newGroupMembersCmd(wsRoot, stdout, stderr),
		newGroupMemberCmd(wsRoot, stdout, stderr),
	)
	return parent
}

func newGroupLsCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "ls",
		Short: "list groups with their repository labels",
		Args:  cobra.NoArgs,
		RunE:  apiRun(wsRoot, false, stdout, stderr, listGroups),
	}
}

func newGroupCreateCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var description string
	cmd := &cobra.Command{
		Use:   "create <name> [-d <text>]",
		Short: "create a group",
		Args:  cobra.ExactArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			var created apitypes.CreateGroupResponse
			return r.callJSON(out, http.MethodPost, "/api/v1/groups",
				apitypes.CreateGroupRequest{Name: args[0], Description: description}, &created, func() {
					fmt.Fprintf(out.stdout, "created group %s\n", created.Name)
				})
		}),
	}
	cmd.Flags().StringVarP(&description, "description", "d", "", "what the group is for")
	return cmd
}

func newGroupDeleteCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "delete <name>",
		Short: "delete a group with its members and repository labels",
		Args:  cobra.ExactArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			return r.callJSON(out, http.MethodDelete, groupPath(args[0], ""), nil, nil, func() {
				fmt.Fprintf(out.stdout, "deleted group %s\n", args[0])
			})
		}),
	}
}

func newGroupMembersCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "members <name>",
		Short: "the group's member table",
		Args:  cobra.ExactArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			var members apitypes.ListGroupMembersResponse
			return r.callJSON(out, http.MethodGet, groupPath(args[0], "/members"), nil, &members, func() {
				for _, m := range members.Members {
					fmt.Fprintf(out.stdout, "%s\t%s\n", m.User, m.Rank)
				}
			})
		}),
	}
}

func newGroupMemberCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return newMemberCmd(wsRoot, stdout, stderr, memberSpec{
		long: `The group's member table is the group's creator to change, or a service
administrator's. Every repository labelled with the group inherits it.`,
		addUse:      "add <name> <user> [--rank viewer|developer|owner]",
		addShort:    "grant a user a rank in the group (default developer)",
		removeUse:   "remove <name> <user>",
		removeShort: "remove the member",
		args:        cobra.ExactArgs(2),
		set: func(r *remote, out output, args []string, rank string) error {
			return setGroupMember(r, out, args[0], args[1], rank)
		},
	})
}

func setGroupMember(r *remote, out output, group, user, rank string) error {
	var answer apitypes.GroupMemberResponse
	return r.callJSON(out, http.MethodPut, groupPath(group, "/members"),
		apitypes.SetGroupMemberRequest{User: user, Rank: rank}, &answer, func() {
			printMemberChange(out.stdout, answer.User, rankOf(rank, string(answer.Rank)), "group "+answer.Group)
		})
}
