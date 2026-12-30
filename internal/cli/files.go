// files.go — the file family (docs/client/cli.md §5b): reading a
// repository's tree and files, and landing changesets on a branch, over
// the REST contract with no working tree. A write is a commit: the blobs
// go up first, then one changeset whose base is the head the branch
// advertised — a head that moved in between is a 409 (exit 1), never a
// silent overwrite.
package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"

	"github.com/spf13/cobra"

	"github.com/banyan-vcs/banyan/internal/apitypes"
	"github.com/banyan-vcs/banyan/internal/cliproto"
	"github.com/banyan-vcs/banyan/internal/model"
)

func newFileCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	parent := &cobra.Command{
		Use:   "file",
		Short: "files over the REST contract: ls | cat | put | rm | mv | commit",
		Long: `Reading and writing the files of a repository without a working tree.
The repository is -R's, or the enclosing workspace's; a subtree view
(--subtree) roots every path at that directory.

Every write is a commit: put, rm and mv each take -m and land their
changes; commit bundles several. The blobs go up first, then one
changeset whose base is the head the branch advertised, so a head that
moved in between is a 409 (exit 1). A -b branch that does not exist yet
is created at the default branch's head first.`,
		RunE: familyRun(stderr,
			"file: want ls|cat|put|rm|mv|commit",
			"file: unknown subcommand %q (ls | cat | put | rm | mv | commit)"),
	}
	parent.AddCommand(
		newFileLsCmd(wsRoot, stdout, stderr),
		newFileCatCmd(wsRoot, stdout, stderr),
		newFileEditCmd(wsRoot, stdout, stderr, "put"),
		newFileEditCmd(wsRoot, stdout, stderr, "rm"),
		newFileEditCmd(wsRoot, stdout, stderr, "mv"),
		newFileCommitCmd(wsRoot, stdout, stderr),
	)
	return parent
}

// cleanPath cleans a path the way the repository spells it: forward
// slashes, no leading or trailing slash, and never a step outside.
func cleanPath(p string) (string, error) {
	p = strings.Trim(path.Clean("/"+strings.ReplaceAll(p, "\\", "/")), "/")
	if p == "" {
		return "", &usageError{"an empty path is not a file"}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", &usageError{fmt.Sprintf("path %q: steps outside the repository", p)}
		}
	}
	return p, nil
}

// escapePath escapes a repository path segment by segment: the slashes
// are the route's, and stay readable.
func escapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

func newFileLsCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var rev string
	cmd := &cobra.Command{
		Use:   "ls [path] [--rev <branch>]",
		Short: "one directory level of a revision (default: the root of the default branch)",
		Args:  cobra.MaximumNArgs(1),
		RunE: apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, args []string) error {
			dir := ""
			if len(args) == 1 {
				var err error
				if dir, err = cleanPath(args[0]); err != nil {
					return err
				}
			}
			q := url.Values{}
			if rev = r.at(rev); rev != "" {
				q.Set("rev", rev)
			}
			if dir != "" {
				q.Set("path", "/"+dir)
			}
			var listing apitypes.ListTreeResponse
			_, done, err := r.call(out, http.MethodGet, "/api/v1/tree"+r.query(q), nil, &listing)
			if err != nil {
				// The root of a repository without commits has nothing to
				// list; the server answers 404 for it.
				if api, ok := err.(*apiError); ok && api.Status == http.StatusNotFound && dir == "" && rev == "" {
					if refs, rerr := r.listRefs(); rerr == nil && headOf(refs.Refs, "HEAD") == "" {
						return nil
					}
				}
				return err
			}
			if done {
				return nil
			}
			for _, e := range listing.Entries {
				size := "-"
				if e.Size != nil {
					size = fmt.Sprint(*e.Size)
				}
				fmt.Fprintf(out.stdout, "%s %s %s %8s %s\n", e.Mode, e.Type, e.Oid, size, e.Name)
			}
			return nil
		}),
	}
	cmd.Flags().StringVar(&rev, "rev", "", "a branch or revision (default: the workspace's branch, else the default branch)")
	return cmd
}

func newFileCatCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var rev string
	cmd := &cobra.Command{
		Use:   "cat <path> [--rev <branch>]",
		Short: "a file's bytes, verbatim",
		Args:  cobra.ExactArgs(1),
		RunE: apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, args []string) error {
			p, err := cleanPath(args[0])
			if err != nil {
				return err
			}
			return catFile(r, out, rev, p)
		}),
	}
	cmd.Flags().StringVar(&rev, "rev", "", "a branch or revision (default: the workspace's branch, else the default branch)")
	return cmd
}

// fileChange is one requested change before it becomes a commit's.
type fileChange struct {
	kind  string // put | rm | mv
	path  string // the repository path: put's and rm's target, mv's source
	local string // put: the local file ("-": stdin); mv: the target path
}

// parseFileChange reads one argument of the write verbs: `path=local` for
// put, a path for rm, `from=to` for mv. The first = separates, so a
// repository path that holds an = cannot be spelled here.
func parseFileChange(kind, arg string) (fileChange, error) {
	if kind == "rm" {
		p, err := cleanPath(arg)
		return fileChange{kind: kind, path: p}, err
	}
	a, b, ok := strings.Cut(arg, "=")
	shape := map[string]string{"put": "<path>=<local file>", "mv": "<from>=<to>"}[kind]
	if !ok || a == "" || b == "" {
		return fileChange{}, &usageError{fmt.Sprintf("file %s: want %s, got %q", kind, shape, arg)}
	}
	p, err := cleanPath(a)
	if err != nil {
		return fileChange{}, err
	}
	if kind == "put" {
		return fileChange{kind: kind, path: p, local: b}, nil
	}
	to, err := cleanPath(b)
	if err != nil {
		return fileChange{}, err
	}
	if to == p {
		return fileChange{}, &usageError{fmt.Sprintf("file mv: %s: the two paths are the same", arg)}
	}
	return fileChange{kind: kind, path: p, local: to}, nil
}

// fileCommitOptions is what a write was asked for.
type fileCommitOptions struct {
	message     string
	branch      string
	mode        string
	authorName  string
	authorEmail string
}

// addCommitFlags binds the flags every write verb shares.
func addCommitFlags(cmd *cobra.Command, opt *fileCommitOptions, withMode bool) {
	cmd.Flags().StringVarP(&opt.message, "message", "m", "", "the commit message (required)")
	cmd.Flags().StringVarP(&opt.branch, "branch", "b", "", "the branch to commit on (default: the default branch; one that does not exist is created)")
	cmd.Flags().StringVar(&opt.authorName, "name", "", "author name (default: the account you act as; $USER when the server cannot say)")
	cmd.Flags().StringVar(&opt.authorEmail, "email", "", "author email (default: <that account>@banyan.local)")
	if withMode {
		cmd.Flags().StringVar(&opt.mode, "mode", "", "100755 for an executable, 120000 for a symlink (default: the base entry's mode, else 100644)")
	}
}

// newFileEditCmd is put, rm or mv: the positionals become changes and
// one commit lands.
func newFileEditCmd(wsRoot *string, stdout, stderr io.Writer, kind string) *cobra.Command {
	var opt fileCommitOptions
	use := map[string]string{"put": "put <path>=<local>...", "rm": "rm <path>...", "mv": "mv <from>=<to>..."}[kind]
	short := map[string]string{"put": "upload local files and commit them", "rm": "remove files in one commit", "mv": "move files in one commit"}[kind]
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.MinimumNArgs(1),
		RunE: apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, args []string) error {
			changes := make([]fileChange, 0, len(args))
			for _, arg := range args {
				ch, err := parseFileChange(kind, arg)
				if err != nil {
					return err
				}
				changes = append(changes, ch)
			}
			return commitFiles(r, out, stderr, opt, changes)
		}),
	}
	addCommitFlags(cmd, &opt, kind == "put")
	return cmd
}

func newFileCommitCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var opt fileCommitOptions
	var puts, removes, moves []string
	cmd := &cobra.Command{
		Use:   "commit -m <message> [--put <path>=<local>] [--rm <path>] [--mv <from>=<to>]",
		Short: "land several changes as one commit",
		Args:  cobra.NoArgs,
		RunE: apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, _ []string) error {
			var changes []fileChange
			for _, group := range []struct {
				kind string
				args []string
			}{{"put", puts}, {"rm", removes}, {"mv", moves}} {
				for _, arg := range group.args {
					ch, err := parseFileChange(group.kind, arg)
					if err != nil {
						return err
					}
					changes = append(changes, ch)
				}
			}
			return commitFiles(r, out, stderr, opt, changes)
		}),
	}
	addCommitFlags(cmd, &opt, true)
	cmd.Flags().StringArrayVar(&puts, "put", nil, "a local file at a repository path: <path>=<local> (- for stdin)")
	cmd.Flags().StringArrayVar(&removes, "rm", nil, "a repository path to remove")
	cmd.Flags().StringArrayVar(&moves, "mv", nil, "a file to move: <from>=<to>")
	return cmd
}

// commitFiles lands the changes as one commit on a branch.
func commitFiles(r *remote, out output, stderr io.Writer, opt fileCommitOptions, changes []fileChange) error {
	if opt.message == "" {
		return &usageError{"file commit: -m <message> is required"}
	}
	if len(changes) == 0 {
		return &usageError{"file commit: nothing to commit (pass --put, --rm or --mv)"}
	}
	refs, err := r.listRefs()
	if err != nil {
		return err
	}
	summary, err := r.summary()
	if err != nil {
		return err
	}
	branch, empty := opt.branch, headOf(refs.Refs, "HEAD") == ""
	switch {
	case branch == "":
		branch = summary.DefaultBranch
	case empty && branch != summary.DefaultBranch:
		// Nothing to branch from yet: the first commit is the default branch's.
		fmt.Fprintf(stderr, "note: %s is empty, so the commit lands on its default branch %s\n", r.repo, summary.DefaultBranch)
		branch = summary.DefaultBranch
	}
	head, created := headOf(refs.Refs, "refs/heads/"+branch), ""
	if head == "" && !empty {
		// A branch that does not exist yet is created at the default branch's
		// head first: the commit operation writes onto an existing branch. A
		// repository without commits has nothing to branch from — its first
		// commit is the default branch's, and the commit takes a zero base.
		// On a subtree the branch is the directory's own, at the default
		// branch's view there.
		created = headOf(refs.Refs, "HEAD")
		if _, err := r.client.call(http.MethodPost, "/api/v1/refs", apitypes.UpdateRefRequest{
			Repo: r.repo, Name: "refs/heads/" + branch, Old: "", New: created, Sub: r.subtree(),
		}, nil); err != nil {
			return err
		}
		head = created
	}
	base := head
	if r.sub != "" {
		if base, err = r.subtreeHead(branch); err != nil {
			return err
		}
	}
	commitChanges, uploads, err := buildChanges(r, branch, opt, changes)
	if err != nil {
		return err
	}
	if len(uploads) > 0 {
		if err := r.client.putObjects(r.repo, uploads); err != nil {
			return err
		}
	}
	// A commit made over the API is authored as the account that made it,
	// unless the flags say otherwise.
	name, email := r.author(opt.authorName, opt.authorEmail)
	req := apitypes.CreateCommitRequest{
		Repo: r.repo, Base: base, Branch: &branch, Message: opt.message, Changes: commitChanges,
		Author: &apitypes.Identity{Name: name, Email: email}, Sub: r.subtree(),
	}
	res, err := r.client.call(http.MethodPost, "/api/v1/commit", req, nil)
	if err != nil {
		if api, ok := err.(*apiError); ok && api.Code == "CONFLICT_BASE_MOVED" {
			fmt.Fprintln(stderr, "hint: the branch moved since it was read — read it again and retry")
		}
		return err
	}
	if created != "" {
		fmt.Fprintf(stderr, "note: created branch %s at %s\n", branch, short(created))
	}
	if out.machine() {
		return out.answer(res.body)
	}
	var landed apitypes.CreateCommitResponse
	if err := res.decode(&landed); err != nil {
		return err
	}
	// The count is what was asked for: a move is two entries on the wire.
	fmt.Fprintf(out.stdout, "committed %s on %s (%d change(s))%s\n", short(landed.Head), branch, len(changes), prog.suffix())
	return nil
}

// buildChanges turns the requested changes into the commit's list, with
// the blobs to upload beside them. A move is the entry again at the new
// path and a delete at the old one, so only a file moves: a directory is
// a tree object, and the commit operation takes blobs.
func buildChanges(r *remote, branch string, opt fileCommitOptions, changes []fileChange) (out []apitypes.Change, uploads []cliproto.ObjectRecord, err error) {
	// The files named by --put are read whole; the phase counts them and
	// the bytes read on this machine.
	puts := 0
	for _, ch := range changes {
		if ch.kind == "put" {
			puts++
		}
	}
	reads := noPhase
	if puts > 0 { // a commit of removes and moves reads nothing
		reads = prog.startCount("reading files", "read", "files", int64(puts))
	}
	defer reads.end(&err)
	for _, ch := range changes {
		switch ch.kind {
		case "put":
			var data []byte
			if ch.local == "-" {
				data, err = io.ReadAll(os.Stdin)
			} else {
				data, err = os.ReadFile(ch.local)
			}
			if err != nil {
				return nil, nil, err
			}
			reads.add(1)
			reads.seeBytes(int64(len(data)))
			// Asked once an invocation: the registry's answer is kept.
			algo, err := r.algorithm()
			if err != nil {
				return nil, nil, err
			}
			oid := string(model.ObjectOID(model.BlobType, data, algo))
			uploads = append(uploads, cliproto.ObjectRecord{OID: oid, Type: "blob", Data: data})
			change := apitypes.Change{Path: ch.path, Blob: &oid}
			if opt.mode != "" {
				change.Mode = &opt.mode
			}
			out = append(out, change)
		case "rm":
			del := true
			out = append(out, apitypes.Change{Path: ch.path, Delete: &del})
		case "mv":
			mode, oid, err := entryOf(r, branch, ch.path)
			if err != nil {
				return nil, nil, err
			}
			out = append(out, apitypes.Change{Path: ch.local, Blob: &oid, Mode: &mode})
			del := true
			out = append(out, apitypes.Change{Path: ch.path, Delete: &del})
		}
	}
	return out, uploads, nil
}

// entryOf is a file's mode and blob id at a branch's tip, read from its
// parent directory's listing.
func entryOf(r *remote, branch, p string) (mode, oid string, err error) {
	dir, name := path.Split(p)
	q := url.Values{"rev": {branch}}
	if dir != "" {
		q.Set("path", "/"+strings.TrimSuffix(dir, "/"))
	}
	var listing apitypes.ListTreeResponse
	if _, err := r.client.call(http.MethodGet, "/api/v1/tree"+r.query(q), nil, &listing); err != nil {
		return "", "", err
	}
	for _, e := range listing.Entries {
		if e.Name == name {
			if e.Type == "tree" {
				return "", "", &usageError{fmt.Sprintf("file mv: %s is a directory; move its files one by one", p)}
			}
			return e.Mode, e.Oid, nil
		}
	}
	return "", "", &usageError{fmt.Sprintf("file mv: %s does not exist on %s", p, branch)}
}

// subtreeHead is the head of a subtree view: what base has to equal for a
// commit on a directory timeline. The ref listing knows branches, not
// views; the view's head rides on the fetch that has nothing left to send
// once resolve has named the view's tree.
func (r *remote) subtreeHead(branch string) (string, error) {
	rev := branch
	var resolved apitypes.ResolveResult
	if _, err := r.client.call(http.MethodPost, "/api/v1/resolve",
		apitypes.ResolveRequest{Repo: r.repo, Rev: &rev, Sub: r.subtree()}, &resolved); err != nil {
		return "", err
	}
	var view apitypes.FetchTreesResponse
	if _, err := r.client.call(http.MethodPost, "/api/v1/fetch-trees",
		apitypes.FetchTreesRequest{Repo: r.repo, Rev: &rev, HaveTree: &resolved.Oid, Sub: r.subtree()}, &view); err != nil {
		return "", err
	}
	return view.Head, nil
}
