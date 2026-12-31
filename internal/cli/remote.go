// remote.go — the seams every API-backed command family shares
// (docs/client/cli.md §5b): where the server and the repository come from,
// and how an answer is printed. The workspace commands keep their own
// paths; the families built on these seams need no workspace at all.
package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"

	"github.com/itchyny/gojq"
	"github.com/spf13/cobra"

	"github.com/banyan-vcs/banyan/internal/apitypes"
	"github.com/banyan-vcs/banyan/internal/model"
)

// apiFlags holds the root's persistent flags (cli.go). Run rebuilds the
// command tree for every invocation; newRootCmd resets it there.
type apiFlags struct {
	repo     string // -R/--repo
	server   string // --server
	sub      string // --subtree
	json     bool   // --json
	jq       string // --jq
	progress string // --progress
}

var flags apiFlags

// remote is one invocation's view of a server: the base URL, the client
// with its credential, and — when the command is repo-scoped — the
// repository and its subtree view.
type remote struct {
	server string
	repo   string
	sub    string
	client *client
	// ws is the enclosing workspace when it belongs to this server: its
	// branch is the default wherever a command wants one.
	ws *workspace
	// algo caches the repository's hash algorithm once asked for.
	algo *model.HashAlgo
}

// resolveRemote settles the server, then the repository. The flags win:
// --server, else the server of a clone URL on -R. After them the order
// is the enclosing workspace, BANYAN_SERVER, then the logged-in default
// host (the login chain). The workspace's repo and subtree follow it only
// onto its own server: pointing elsewhere must not carry a repo over.
func resolveRemote(wsRoot string, needRepo bool) (*remote, error) {
	var base, repo, sub, user, pass string
	if flags.repo != "" {
		var err error
		if base, repo, sub, user, pass, err = parseRepoArg(flags.repo); err != nil {
			return nil, err
		}
	}
	explicit := strings.TrimSuffix(flags.server, "/")
	if explicit != "" && base != "" && serverKey(explicit) != serverKey(base) {
		return nil, &usageError{fmt.Sprintf("--server %s and -R %s name different servers", explicit, flags.repo)}
	}
	ws, wsErr := loadWorkspace(wsRoot)
	server := explicit
	switch {
	case server != "":
	case base != "":
		server = base // the URL on -R names its own server
	case wsErr == nil:
		server = strings.TrimSuffix(ws.cfg.Server, "/")
	case os.Getenv("BANYAN_SERVER") != "":
		server = strings.TrimSuffix(os.Getenv("BANYAN_SERVER"), "/")
	default:
		if cfg := loadConfig(); cfg.DefaultHost != "" {
			server = cfg.DefaultHost
		}
	}
	if server == "" {
		return nil, &usageError{"no server: pass --server <url>, run inside a workspace, set BANYAN_SERVER, or log in and pick a default host (banyan host use)"}
	}
	r := &remote{server: server, client: newClient(server)}
	if wsErr == nil && serverKey(ws.cfg.Server) == serverKey(server) {
		r.ws = ws
		r.repo, r.sub = ws.cfg.Repo, ws.cfg.Sub
	}
	switch {
	case base != "":
		// The URL's repo, subtree and userinfo are its own, and the
		// workspace's branch is not this repo's.
		r = &remote{server: server, repo: repo, sub: sub, client: newClient(server)}
		r.client.setBasic(user, pass) // as on clone
	case repo != "" && r.repo != repo:
		r.repo, r.sub = repo, "" // another repo: the workspace's subtree is not its
	}
	if flags.sub != "" {
		if msysRewrote(flags.sub) {
			return nil, msysRefusal("--subtree", flags.sub)
		}
		r.sub = normalizeSub(flags.sub)
	}
	if needRepo && r.repo == "" {
		return nil, &usageError{"no repository: pass -R <repo> or run inside a workspace"}
	}
	return r, nil
}

// branch is the workspace's branch, or "" outside one.
func (r *remote) branch() string {
	if r.ws == nil {
		return ""
	}
	return r.ws.cfg.Branch
}

// at is the revision a read uses when the caller named none: the
// workspace's branch. Empty outside a workspace, where the server reads
// the default branch.
func (r *remote) at(rev string) string {
	if rev == "" {
		return r.branch()
	}
	return rev
}

// call is client.call with the machine output handled: under --json or
// --jq the server's answer is printed here and done is true, so a command
// body ends with `if err != nil || done { return err }` and goes on to its
// own text.
func (r *remote) call(out output, method, path string, in, typed any) (res *response, done bool, err error) {
	return r.callWith(r.client.call, out, method, path, in, typed)
}

// callLong is call for an operation the server answers when it is done,
// minutes later perhaps: a backup, a repack, an import.
func (r *remote) callLong(out output, method, path string, in, typed any) (res *response, done bool, err error) {
	return r.callWith(r.client.callLong, out, method, path, in, typed)
}

func (r *remote) callWith(send func(string, string, any, any) (*response, error), out output, method, path string, in, typed any) (res *response, done bool, err error) {
	res, err = send(method, path, in, typed)
	if err != nil || !out.machine() {
		return res, false, err
	}
	return res, true, out.answer(res.body)
}

// callJSON runs r.call with dst as its declared answer and calls render to
// print the human-readable output. The answer is decoded before the machine
// output check, so a 2xx body that is not the JSON the contract declares is
// an error under --json and --jq as well, named after the call.
func (r *remote) callJSON(out output, method, path string, in, dst any, render func()) error {
	return r.callJSONWith(r.call, out, method, path, in, dst, render)
}

// callJSONLong is callJSON on the client without a timeout.
func (r *remote) callJSONLong(out output, method, path string, in, dst any, render func()) error {
	return r.callJSONWith(r.callLong, out, method, path, in, dst, render)
}

func (r *remote) callJSONWith(call func(output, string, string, any, any) (*response, bool, error), out output, method, path string, in, dst any, render func()) error {
	_, done, err := call(out, method, path, in, dst)
	if err != nil || done {
		return err
	}
	if render != nil {
		render()
	}
	return nil
}

// scoped is the repository a repo-scoped subcommand works on: the
// positional name when there is one, else the one the flags or the
// workspace settled.
func (r *remote) scoped(args []string) (*remote, error) {
	if len(args) == 0 || args[0] == "" {
		if r.repo == "" {
			return nil, &usageError{"no repository: pass its name, -R <repo>, or run inside a workspace"}
		}
		return r, nil
	}
	return r.named(args[0]), nil
}

// named is the same server with another repository in view. Another name
// is another repository: the workspace's subtree does not follow it.
func (r *remote) named(repo string) *remote {
	if r.repo == repo {
		return r
	}
	other := *r
	other.repo, other.sub, other.algo = repo, "", nil
	return &other
}

// repoPath is /api/v1/repos/<repo> followed by suffix.
func (r *remote) repoPath(suffix string) string {
	return "/api/v1/repos/" + url.PathEscape(r.repo) + suffix
}

// query renders the repository, and its subtree view when it has one, as
// a query string with extra values added.
func (r *remote) query(extra url.Values) string {
	q := url.Values{"repo": {r.repo}}
	if r.sub != "" {
		q.Set("sub", r.sub)
	}
	for k, vs := range extra {
		for _, v := range vs {
			q.Add(k, v)
		}
	}
	return withQuery("", q)
}

// withQuery appends a query string when it has one.
func withQuery(path string, q url.Values) string {
	if len(q) == 0 {
		return path
	}
	return path + "?" + q.Encode()
}

// subtree is the repository's subtree view as the request types take it:
// nil for the whole repository.
func (r *remote) subtree() *string {
	if r.sub == "" {
		return nil
	}
	return &r.sub
}

// emitJSON prints a value the command assembled itself — a narrowed or
// joined answer — through the same --jq and indentation as a raw one.
func emitJSON(out output, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return out.answer(raw)
}

// listRefs is the repository's ref listing: the heads git's advertisement
// shows, which are the values the ref CAS compares against.
func (r *remote) listRefs() (*apitypes.ListRefsResponse, error) {
	var refs apitypes.ListRefsResponse
	if _, err := r.client.call(http.MethodGet, "/api/v1/refs"+r.query(nil), nil, &refs); err != nil {
		return nil, err
	}
	return &refs, nil
}

// headOf is a ref's advertised head, "" when the listing has no such ref.
func headOf(refs []apitypes.Ref, name string) string {
	for _, ref := range refs {
		if ref.Name == name {
			return ref.Head
		}
	}
	return ""
}

// isOID reports whether s is spelled like an object id of either width.
func isOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	return allHex(s)
}

// allHex reports whether s is non-empty hexadecimal.
func allHex(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isHex(s[i]) {
			return false
		}
	}
	return true
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// author is who a write is authored as: each field from its flag, else
// from the account the credential belongs to — a commit made over the API
// is that account's, whoever sits at the keyboard. When the server cannot
// say (no auth on it, or unreachable), the workspace commands' default
// stands: $USER.
func (r *remote) author(nameFlag, emailFlag string) (name, email string) {
	name, email = defaultAuthor()
	if nameFlag != "" {
		name = nameFlag
	}
	if emailFlag != "" {
		email = emailFlag
	}
	if nameFlag != "" && emailFlag != "" {
		return name, email
	}
	var who apitypes.WhoamiResponse
	if _, err := r.client.call(http.MethodGet, "/api/v1/auth/whoami", nil, &who); err == nil && who.User != "" {
		if nameFlag == "" {
			name = who.User
		}
		if emailFlag == "" {
			email = who.User + "@banyan.local"
		}
	}
	return name, email
}

// algorithm is the repository's hash algorithm. The CLI hashes what it
// uploads itself — tag objects, blobs — with it. Asked once: the registry
// answers it on the way (summary), and it is kept for the invocation.
func (r *remote) algorithm() (model.HashAlgo, error) {
	if r.algo == nil {
		if _, err := r.summary(); err != nil {
			return model.SHA1, err
		}
	}
	return *r.algo, nil
}

// parseRepoArg accepts -R's two spellings: a repository name, or a clone
// URL (http://[user:pass@]host/r/<repo>[/tree/<dir>][.git]) that also
// names the server, the subtree and, in its userinfo, the credential.
// base is "" for a bare name.
func parseRepoArg(arg string) (base, repo, sub, user, pass string, err error) {
	if strings.Contains(arg, "://") {
		base, repo, sub, user, pass, err := parseCloneURL(arg)
		if err != nil {
			return "", "", "", "", "", &usageError{fmt.Sprintf("-R: %v", err)}
		}
		return base, repo, sub, user, pass, nil
	}
	if arg == "" || strings.Contains(arg, "/") {
		return "", "", "", "", "", &usageError{fmt.Sprintf("-R: %q is not a repository name (a clone URL, http://host/r/<repo>, names a server too)", arg)}
	}
	return "", arg, "", "", "", nil
}

// normalizeSub puts a subtree on its wire form: a leading slash, no
// trailing one. The API takes `sub` the way a workspace stores it.
func normalizeSub(sub string) string {
	return "/" + strings.Trim(sub, "/")
}

// output is how an API-backed command prints: text for a person by
// default, the server's answer under --json or --jq. Notes go to stderr
// and are never part of an answer.
type output struct {
	stdout io.Writer
	stderr io.Writer
	query  *gojq.Query // the compiled --jq program, or nil
	raw    bool        // --json
}

// machine reports whether the caller asked for the answer rather than
// prose: --json, or --jq (a filter of the answer implies it).
func (o output) machine() bool { return o.raw || o.query != nil }

// answer prints the server's answer: through --jq when given (one result
// per line, a string raw, anything else compact JSON), else indented.
// json.Indent copies every token and only adds whitespace, so a 64-bit id
// or a float keeps the digits the server chose. Text and binary answers
// are bytes, not documents: they pass through, as one string under --jq.
func (o output) answer(body []byte) error {
	if !json.Valid(body) {
		return o.bytesOut(body)
	}
	if o.query != nil {
		return o.filtered(body)
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, body, "", "  "); err != nil {
		return err
	}
	_, err := fmt.Fprintln(o.stdout, indented.String())
	return err
}

// filtered runs the --jq program over a JSON answer. The decoder keeps
// numbers as json.Number so no id loses digits on the way through.
func (o output) filtered(body []byte) error {
	var in any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&in); err != nil {
		return fmt.Errorf("--jq wants a JSON answer: %w", err)
	}
	return o.emit(o.query.Run(in))
}

// bytesOut writes an answer that is not JSON — a diff, a file's bytes —
// as it is. A --jq program still runs, over the bytes as one string.
func (o output) bytesOut(body []byte) error {
	if o.query == nil {
		_, err := o.stdout.Write(body)
		return err
	}
	return o.emit(o.query.Run(string(body)))
}

// emit prints a --jq iteration: a string raw, each result on its own line.
func (o output) emit(iter gojq.Iter) error {
	enc := json.NewEncoder(o.stdout)
	for {
		v, ok := iter.Next()
		if !ok {
			return nil
		}
		if err, isErr := v.(error); isErr {
			return err
		}
		if s, isStr := v.(string); isStr {
			fmt.Fprintln(o.stdout, s)
			continue
		}
		if err := enc.Encode(v); err != nil {
			return err
		}
	}
}

// apiRun is the RunE of an API-backed command: --jq is compiled before
// anything is sent (a typo is a usage error, not a write that went
// through and an unprintable answer), the remote is settled, and the
// body's error picks the exit code through cmdErr. args are the
// positionals cobra validated.
func execAPI(wsRoot *string, needRepo bool, stdout, stderr io.Writer, args []string, body func(*remote, output, []string) error) error {
	out := output{stdout: stdout, stderr: stderr, raw: flags.json}
	if flags.jq != "" {
		query, err := gojq.Parse(flags.jq)
		if err != nil {
			return &exitError{usageErr(stderr, "--jq: %v", err)}
		}
		out.query = query
	}
	r, err := resolveRemote(*wsRoot, needRepo)
	if err != nil {
		return &exitError{cmdErr(stderr, err)}
	}
	if err := body(r, out, args); err != nil {
		return &exitError{cmdErr(stderr, err)}
	}
	return nil
}

func apiRun(wsRoot *string, needRepo bool, stdout, stderr io.Writer, body func(*remote, output, []string) error) func(*cobra.Command, []string) error {
	return func(_ *cobra.Command, args []string) error {
		return execAPI(wsRoot, needRepo, stdout, stderr, args, body)
	}
}

// printResponse writes an answer the way `banyan api` shows one: with
// include, the status line and the headers first (as they ride the wire,
// CRLF), then the body — JSON indented, anything else verbatim.
func printResponse(out output, res *response, include bool) error {
	w := out.stdout
	if include {
		fmt.Fprintf(w, "HTTP/1.1 %s\r\n", res.text)
		names := make([]string, 0, len(res.header))
		for k := range res.header {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			fmt.Fprintf(w, "%s: %s\r\n", k, strings.Join(res.header[k], ", "))
		}
		fmt.Fprint(w, "\r\n")
	}
	if len(res.body) == 0 {
		return nil
	}
	return out.answer(res.body) // bytes that are not JSON pass through in answer
}
