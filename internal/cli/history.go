// history.go — reading history over the REST contract (docs/client/cli.md
// §5b): log, show, diff and blame are answered by the server, in a
// workspace or with -R alone. cat keeps its workspace fast path and asks
// the server anywhere else.
package cli

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/banyan-vcs/banyan/internal/apitypes"
	"github.com/banyan-vcs/banyan/internal/model"
)

// logPath is the path filter the log operation takes. Without a subtree it
// is a repository-absolute anchor path. In a subtree workspace the server
// walks the directory's view (docs/design/subtree-parity.md §5), so a file
// is spelled at the workspace's root and nothing means the directory's
// whole history.
func logPath(sub, file string) string {
	switch {
	case file != "" && sub != "":
		return file
	case file != "":
		return "/" + file
	}
	return ""
}

func newLogCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	limit := 20
	var rev string
	cmd := &cobra.Command{
		Use:   "log [path]",
		Short: "the commit log of a revision, newest first (answered by the server)",
		Args:  cobra.MaximumNArgs(1),
		RunE: apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, args []string) error {
			file := ""
			if len(args) == 1 {
				file = args[0]
			}
			q := url.Values{"limit": {strconv.Itoa(limit)}}
			if rev := r.at(rev); rev != "" {
				q.Set("rev", rev)
			}
			if p := logPath(r.sub, file); p != "" {
				q.Set("path", p)
			}
			var log apitypes.GetLogResponse
			return r.callJSON(out, http.MethodGet, "/api/v1/log"+r.query(q), nil, &log, func() {
				for _, e := range log.Entries {
					fmt.Fprintf(out.stdout, "%s %s\n", short(e.Oid), e.Subject)
				}
				if len(log.Entries) == 0 {
					fmt.Fprintln(out.stdout, "(no history)")
				}
			})
		}),
	}
	cmd.Flags().IntVarP(&limit, "limit", "n", 20, "entries to show")
	cmd.Flags().StringVar(&rev, "rev", "", "branch or revision to start from (default: the workspace's branch, else the repository's default branch)")
	return cmd
}

func newCatCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var rev string
	cmd := &cobra.Command{
		Use:   "cat [rev:]<path>",
		Short: "a file's bytes (HEAD from the workspace cache, else the server)",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			p, asked, err := splitRevPath(args[0])
			if err != nil {
				return &exitError{cmdErr(stderr, err)}
			}
			// A workspace answers HEAD from its own cache; with a revision
			// named, with -R or --subtree, or anywhere else, the server does.
			if flags.repo == "" && flags.sub == "" && rev == "" && asked == "" {
				if _, err := loadWorkspace(*wsRoot); err == nil {
					if code := runCat(*wsRoot, args[0], stdout, stderr); code != 0 {
						return &exitError{code}
					}
					return nil
				}
			}
			if asked == "" {
				asked = rev
			}
			return execAPI(wsRoot, true, stdout, stderr, args, func(r *remote, out output, _ []string) error {
				return catFile(r, out, asked, p)
			})
		},
	}
	cmd.Flags().StringVar(&rev, "rev", "", "branch or revision (default: the workspace's branch, else the default branch)")
	return cmd
}

// splitRevPath cuts "rev:path" at the first colon; no colon is the default
// revision. "HEAD:" is the same as no revision.
func splitRevPath(arg string) (path, rev string, err error) {
	if i := strings.Index(arg, ":"); i >= 0 {
		rev, arg = arg[:i], arg[i+1:]
	}
	if rev == "HEAD" {
		rev = ""
	}
	path, err = cleanPath(arg)
	return path, rev, err
}

// catFile reads one file at one revision through the raw-file operation.
// The bytes go to stdout as they are.
func catFile(r *remote, out output, rev, p string) error {
	q := url.Values{}
	if r.sub != "" {
		q.Set("sub", r.sub)
	}
	if rev = r.at(rev); rev != "" {
		q.Set("rev", rev)
	}
	res, err := r.client.call(http.MethodGet, r.repoPath("/raw/"+escapePath(p))+"?"+q.Encode(), nil, nil)
	if err != nil {
		return err
	}
	// bytes are bytes: no JSON, no newline added
	return out.bytesOut(res.body)
}

// commitInfo is what a commit object says about itself.
type commitInfo struct {
	OID     string      `json:"oid"`
	Author  string      `json:"author"`
	Email   string      `json:"email"`
	When    int64       `json:"when"`
	Message string      `json:"message"`
	Parents []model.OID `json:"parents"`
	Tree    string      `json:"tree"`
}

// resolveCommit names the commit a revision points at: an object id as
// spelled, an abbreviated one when it is unambiguous among the log's
// newest 1000, a branch's advertised head, else whatever the log starts
// with for that revision.
func (r *remote) resolveCommit(rev string) (string, error) {
	if isOID(rev) {
		return rev, nil
	}
	if len(rev) >= 4 && allHex(rev) {
		page, err := r.logPage("1000")
		if err != nil {
			return "", err
		}
		var matches []string
		for _, e := range page.Entries {
			if strings.HasPrefix(e.Oid, rev) {
				matches = append(matches, e.Oid)
			}
		}
		switch len(matches) {
		case 1:
			return matches[0], nil
		case 0:
			// Not an abbreviation of anything in reach: a branch may still
			// be spelled in hex.
		default:
			return "", &usageError{fmt.Sprintf("short oid %s is ambiguous: %d commits start with it", rev, len(matches))}
		}
	}
	refs, err := r.listRefs()
	if err != nil {
		return "", err
	}
	name := "refs/heads/" + rev
	if rev == "" {
		name = "HEAD"
	}
	if head := headOf(refs.Refs, name); head != "" {
		return head, nil
	}
	q := url.Values{"limit": {"1"}}
	if rev != "" {
		q.Set("rev", rev)
	}
	var log apitypes.GetLogResponse
	if _, err := r.client.call(http.MethodGet, "/api/v1/log"+r.query(q), nil, &log); err != nil {
		return "", err
	}
	if len(log.Entries) == 0 {
		return "", &usageError{fmt.Sprintf("no commit at %q in %s", rev, r.repo)}
	}
	return log.Entries[0].Oid, nil
}

// logPage is the newest page of the default branch's log.
func (r *remote) logPage(limit string) (*apitypes.GetLogResponse, error) {
	var page apitypes.GetLogResponse
	if _, err := r.client.call(http.MethodGet, "/api/v1/log"+r.query(url.Values{"limit": {limit}}), nil, &page); err != nil {
		return nil, err
	}
	return &page, nil
}

// readCommit fetches and decodes a commit object.
func (r *remote) readCommit(oid string) (*model.AnchoredCommit, error) {
	raw, err := r.client.getBytes("/api/v1/objects" + r.query(url.Values{"oid": {oid}}))
	if err != nil {
		return nil, err
	}
	commit, err := model.DecodeCommit(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", short(oid), err)
	}
	return commit, nil
}

// tagAnnotation is the annotation of the tag a revision spells: nil for
// anything that is not a tag, and for a lightweight one, whose head is
// the commit itself.
func (r *remote) tagAnnotation(rev, commit string) (*tagAnnotation, error) {
	if rev == "" {
		return nil, nil
	}
	refs, err := r.listRefs()
	if err != nil {
		return nil, err
	}
	head := headOf(refs.Refs, tagsPrefix+rev)
	if head == "" || head == commit {
		return nil, nil
	}
	raw, err := r.client.getBytes("/api/v1/objects" + r.query(url.Values{"oid": {head}}))
	if err != nil {
		return nil, err
	}
	return parseTagObject(raw, rev)
}

// parseTagObject reads git's tag object: the headers before the blank
// line (object, type, tag, tagger), then the message. The name is the
// ref's when the object does not carry one.
func parseTagObject(raw []byte, name string) (*tagAnnotation, error) {
	if !bytes.HasPrefix(raw, []byte("object ")) {
		return nil, fmt.Errorf("%s%s is not a tag object", tagsPrefix, name)
	}
	header, message, _ := bytes.Cut(raw, []byte("\n\n"))
	tag := &tagAnnotation{Name: name, Message: string(message)}
	for _, line := range strings.Split(string(header), "\n") {
		key, value, _ := strings.Cut(line, " ")
		switch key {
		case "tag":
			tag.Name = value
		case "tagger":
			tag.Tagger, tag.Email, tag.When = parseIdentity(value)
		}
	}
	return tag, nil
}

// parseIdentity reads git's "Name <email> 1234567890 +0000".
func parseIdentity(s string) (name, email string, when int64) {
	i := strings.LastIndex(s, "<")
	j := strings.LastIndex(s, ">")
	if i < 0 || j < i {
		return s, "", 0
	}
	name, email = strings.TrimSpace(s[:i]), s[i+1:j]
	fields := strings.Fields(s[j+1:])
	if len(fields) > 0 {
		when, _ = strconv.ParseInt(fields[0], 10, 64)
	}
	return name, email, when
}

func newShowCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "show [<rev>]",
		Short: "one commit: its message and its diff against the first parent; an annotated tag, then the commit it names",
		Long: `Prints a commit as git show does: the header, the message, then the
patch against the first parent (a root commit has none). A revision
that spells an annotated tag prints the tag first — its name, who
tagged, when, and its message — then the commit it names. With no
revision, the branch's tip.`,
		Args: cobra.MaximumNArgs(1),
		RunE: apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, args []string) error {
			rev := ""
			if len(args) == 1 {
				rev = args[0]
			}
			return showCommit(r, out, r.at(rev))
		}),
	}
}

// view holds a commit and the patch against its first parent.
type view struct {
	commitInfo
	Diff string `json:"diff"`
	// Tag is there when the revision spelled an annotated tag.
	Tag *tagAnnotation `json:"tag,omitempty"`
}

// tagAnnotation is what an annotated tag says beyond the commit it names.
type tagAnnotation struct {
	Name    string `json:"name"`
	Tagger  string `json:"tagger"`
	Email   string `json:"email"`
	When    int64  `json:"when"`
	Message string `json:"message"`
}

// showCommit prints a commit the way git show does: the header, the
// message, then the patch. A root commit has no parent to diff against.
// A revision that spells an annotated tag prints the tag first, then the
// commit it names — also as git does.
func showCommit(r *remote, out output, rev string) error {
	oid, err := r.resolveCommit(rev)
	if err != nil {
		return err
	}
	commit, err := r.readCommit(oid)
	if err != nil {
		return err
	}
	tag, err := r.tagAnnotation(rev, oid)
	if err != nil {
		return err
	}
	patch := ""
	if len(commit.Parents) > 0 {
		res, err := r.client.call(http.MethodGet, "/api/v1/diff"+r.query(url.Values{"from": {string(commit.Parents[0])}, "to": {oid}}), nil, nil)
		if err != nil {
			return err
		}
		patch = string(res.body)
	}
	shown := view{commitInfo: commitInfo{
		OID: oid, Author: commit.Author.Name, Email: commit.Author.Email, When: commit.Author.When.Unix(),
		Message: commit.Message, Parents: commit.Parents, Tree: string(commit.TreeOID),
	}, Diff: patch, Tag: tag}
	if out.machine() {
		return emitJSON(out, shown)
	}
	if tag != nil {
		fmt.Fprintf(out.stdout, "tag %s\nTagger: %s <%s>\nDate:   %s\n\n", tag.Name, tag.Tagger, tag.Email, time.Unix(tag.When, 0).UTC().Format("Mon Jan 2 15:04:05 2006 -0700"))
		for _, line := range strings.Split(strings.TrimSuffix(tag.Message, "\n"), "\n") {
			fmt.Fprintf(out.stdout, "    %s\n", line)
		}
		fmt.Fprintln(out.stdout)
	}
	fmt.Fprintf(out.stdout, "commit %s\nAuthor: %s <%s>\nDate:   %s\n\n", oid, commit.Author.Name, commit.Author.Email, commit.Author.When.Format("Mon Jan 2 15:04:05 2006 -0700"))
	for _, line := range strings.Split(strings.TrimSuffix(commit.Message, "\n"), "\n") {
		fmt.Fprintf(out.stdout, "    %s\n", line)
	}
	if patch == "" {
		if len(commit.Parents) == 0 {
			fmt.Fprintln(out.stdout, "(a root commit: nothing to diff against)")
		}
		return nil
	}
	fmt.Fprintln(out.stdout)
	_, err = io.WriteString(out.stdout, patch)
	return err
}

func newDiffCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var file string
	cmd := &cobra.Command{
		Use:   "diff <from>..<to> | <from> <to> | <rev> [--path <path>]",
		Short: "the diff between two revisions, as git prints it; one revision diffs against its first parent",
		Args:  cobra.RangeArgs(1, 2),
		RunE: apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, args []string) error {
			from, to := "", ""
			switch {
			case len(args) == 2:
				from, to = args[0], args[1]
			case strings.Contains(args[0], ".."):
				from, to, _ = strings.Cut(args[0], "..")
			default:
				oid, err := r.resolveCommit(args[0])
				if err != nil {
					return err
				}
				commit, err := r.readCommit(oid)
				if err != nil {
					return err
				}
				if len(commit.Parents) == 0 {
					if !out.machine() {
						fmt.Fprintf(out.stdout, "(commit %s is a root commit: nothing to diff against)\n", short(oid))
					}
					return nil
				}
				from, to = string(commit.Parents[0]), oid
			}
			if from == "" || to == "" {
				return &usageError{fmt.Sprintf("diff: want <from>..<to>, got %q", args[0])}
			}
			// Either end is a branch, a short oid or a full one.
			resolved, err := r.resolveCommit(from)
			if err != nil {
				return err
			}
			from = resolved
			if to, err = r.resolveCommit(to); err != nil {
				return err
			}
			q := url.Values{"from": {from}, "to": {to}}
			if file != "" {
				// The operation filters on the change's own path: a file
				// exactly, a directory by its trailing slash. A leading
				// slash is the user's and is dropped.
				p := strings.TrimPrefix(strings.ReplaceAll(file, "\\", "/"), "/")
				if p == "" {
					return &usageError{"diff --path: not a path"}
				}
				q.Set("path", p)
			}
			res, err := r.client.call(http.MethodGet, "/api/v1/diff"+r.query(q), nil, nil)
			if err != nil {
				return err
			}
			return out.bytesOut(res.body)
		}),
	}
	cmd.Flags().StringVar(&file, "path", "", "only this file (lib/a.txt), or this directory (lib/, by its trailing slash)")
	return cmd
}

// blameLine is one line of a file with the commit that last touched it.
type blameLine struct {
	OID     string `json:"oid"`
	Author  string `json:"author"`
	When    int64  `json:"when"`
	Summary string `json:"summary"`
	Line    int    `json:"line"`
	Content string `json:"content"`
}

// parseBlame reads `git blame --line-porcelain`: a header per line, its
// metadata, then the line's content behind a tab.
func parseBlame(text string) []blameLine {
	var lines []blameLine
	cur := blameLine{}
	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "\t"):
			cur.Content = line[1:]
			lines = append(lines, cur)
			cur = blameLine{}
		case strings.Contains(line, " ") && isOID(strings.SplitN(line, " ", 2)[0]):
			// "<oid> <orig-line> <final-line> [<group-size>]"
			fields := strings.Fields(line)
			cur.OID = fields[0]
			if len(fields) > 2 {
				cur.Line, _ = strconv.Atoi(fields[2])
			}
		case strings.HasPrefix(line, "author "):
			cur.Author = strings.TrimPrefix(line, "author ")
		case strings.HasPrefix(line, "author-time "):
			cur.When, _ = strconv.ParseInt(strings.TrimPrefix(line, "author-time "), 10, 64)
		case strings.HasPrefix(line, "summary "):
			cur.Summary = strings.TrimPrefix(line, "summary ")
		}
	}
	return lines
}

func newBlameCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var rev string
	var raw bool
	cmd := &cobra.Command{
		Use:   "blame <path> [--rev <branch>]",
		Short: "who last touched each line of a file",
		Args:  cobra.ExactArgs(1),
		RunE: apiRun(wsRoot, true, stdout, stderr, func(r *remote, out output, args []string) error {
			p, err := cleanPath(args[0])
			if err != nil {
				return err
			}
			// The blame operation names its revision: the workspace's branch,
			// else the default branch the registry names.
			if rev = r.at(rev); rev == "" {
				summary, err := r.summary()
				if err != nil {
					return err
				}
				rev = summary.DefaultBranch
			}
			res, err := r.client.call(http.MethodGet, "/api/v1/blame"+r.query(url.Values{"rev": {rev}, "path": {"/" + p}}), nil, nil)
			if err != nil {
				return err
			}
			if raw {
				return out.bytesOut(res.body)
			}
			lines := parseBlame(string(res.body))
			if out.machine() {
				return emitJSON(out, lines)
			}
			width := 0
			for _, l := range lines {
				if len(l.Author) > width {
					width = len(l.Author)
				}
			}
			for _, l := range lines {
				fmt.Fprintf(out.stdout, "%s (%-*s %s %4d) %s\n", short(l.OID), width, l.Author, time.Unix(l.When, 0).Format("2006-01-02"), l.Line, l.Content)
			}
			return nil
		}),
	}
	cmd.Flags().StringVar(&rev, "rev", "", "a branch or revision (default: the workspace's branch, else the default branch)")
	cmd.Flags().BoolVar(&raw, "raw", false, "the server's --line-porcelain bytes as they are")
	return cmd
}

// runCat is cat inside a workspace: HEAD resolves through the cached
// manifest tree, with no network; any miss or another revision falls back
// to the server-side resolve.
func runCat(wsRoot, arg string, stdout, stderr io.Writer) int {
	rev, path := "HEAD", arg
	if i := strings.Index(arg, ":"); i >= 0 {
		rev, path = arg[:i], arg[i+1:]
	}
	ws, err := loadWorkspace(wsRoot)
	if err != nil {
		return cmdErr(stderr, err)
	}
	c := wsClient(ws)
	data, err := catLocal(ws, c, rev, path)
	if err != nil {
		// Fall back to the server-side resolve for non-HEAD revs or cache
		// misses. The API speaks branch names, not the "HEAD" alias.
		revAPI := rev
		if rev == "HEAD" || rev == "" {
			revAPI = ws.cfg.Branch
		}
		var out struct {
			Type string `json:"type"`
			OID  string `json:"oid"`
		}
		if jerr := c.post("/api/v1/resolve", map[string]any{
			"repo": ws.cfg.Repo, "sub": ws.cfg.Sub, "rev": revAPI, "path": path,
		}, &out); jerr != nil {
			return cmdErr(stderr, jerr)
		}
		data, err = c.getObject(ws.cfg.Repo, out.OID)
		if err != nil {
			return cmdErr(stderr, err)
		}
	}
	_, _ = stdout.Write(data)
	return 0
}

// catLocal resolves HEAD:path through the cached manifest tree; any miss
// (rev != HEAD, evicted tree) yields an error and the caller falls back to RPC.
func catLocal(ws *workspace, c *client, rev, path string) ([]byte, error) {
	if rev != "HEAD" && rev != "" {
		return nil, fmt.Errorf("non-HEAD rev")
	}
	cur := model.OID(ws.man.Tree)
	if cur.IsZero() {
		return nil, fmt.Errorf("empty manifest tree")
	}
	segs := strings.Split(strings.Trim(path, "/"), "/")
	for i, seg := range segs {
		raw, ok := ws.cacheGet(string(cur))
		if !ok {
			return nil, fmt.Errorf("tree %s not cached", cur)
		}
		tree, err := model.DecodeTree(raw)
		if err != nil {
			return nil, err
		}
		var found *model.TreeEntry
		for j := range tree.Entries {
			if tree.Entries[j].Name == seg {
				found = &tree.Entries[j]
				break
			}
		}
		if found == nil {
			return nil, fmt.Errorf("path %q not in manifest tree", path)
		}
		if i == len(segs)-1 {
			if found.IsDir {
				return nil, fmt.Errorf("%q is a directory", path)
			}
			if data, ok := ws.cacheGet(string(found.Target)); ok {
				return data, nil
			}
			return c.getObject(ws.cfg.Repo, string(found.Target))
		}
		if !found.IsDir {
			return nil, fmt.Errorf("%q: not a directory", seg)
		}
		cur = found.Target
	}
	return nil, fmt.Errorf("empty path")
}
