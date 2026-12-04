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
	"os"
	"sort"
	"strings"

	"github.com/itchyny/gojq"
	"github.com/spf13/cobra"
)

// apiFlags holds the root's persistent flags (cli.go). Run rebuilds the
// command tree for every invocation; newRootCmd resets it there.
type apiFlags struct {
	repo   string // -R/--repo
	server string // --server
	sub    string // --subtree
	json   bool   // --json
	jq     string // --jq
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
// or a float keeps the digits the server chose.
func (o output) answer(body []byte) error {
	if o.query != nil {
		return o.filtered(body)
	}
	if !json.Valid(body) { // text and binary answers pass through untouched
		_, err := o.stdout.Write(body)
		return err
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
	iter := o.query.Run(in)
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
func apiRun(wsRoot *string, needRepo bool, stdout, stderr io.Writer, body func(*remote, output, []string) error) func(*cobra.Command, []string) error {
	return func(_ *cobra.Command, args []string) error {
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
	if !json.Valid(res.body) {
		_, err := w.Write(res.body)
		return err
	}
	return out.answer(res.body)
}
