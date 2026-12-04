// apicmd.go — the three commands that make the REST surface usable on its
// own (docs/client/cli.md §5b): `api` sends any request and prints what
// comes back, `whoami` names the account behind the credential, `version`
// reports the build. Everything else the API-backed families do is built
// on the same seams (remote.go).
package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/itchyny/gojq"
	"github.com/spf13/cobra"

	"github.com/banyan-vcs/banyan/internal/apitypes"
)

func newAPICmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var opt apiOptions
	cmd := &cobra.Command{
		Use:   "api <endpoint> [-X <method>] [-f k=v] [-F k=v] [--input <file>|-]",
		Short: "one REST call: raw request in, raw answer out",
		Long: `Sends one request to the gateway's REST surface and prints the answer
as it came back. <endpoint> is a path; without a leading slash it is
relative to /api/v1 (repos becomes /api/v1/repos). The contract itself is
served at /api/v1/openapi.json.

The method is GET, or POST when fields or --input are given; -X overrides.
-f and -F ride the query string on GET and HEAD, a JSON body otherwise.
A 2xx prints the body and exits 0; anything else is the gateway's error
code with the usual exit codes.`,
		Args: cobra.ExactArgs(1),
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, args []string) error {
			return runAPI(args[0], r, out, opt)
		}),
	}
	cmd.Flags().StringVarP(&opt.method, "method", "X", "", "HTTP method (default GET; POST with fields or --input)")
	cmd.Flags().StringArrayVarP(&opt.rawFields, "raw-field", "f", nil, "string parameter k=v")
	cmd.Flags().StringArrayVarP(&opt.fields, "field", "F", nil, "typed parameter k=v: a JSON value, @file for a file's text, else a string")
	cmd.Flags().StringArrayVarP(&opt.headers, "header", "H", nil, "request header 'Name: value'")
	cmd.Flags().StringVar(&opt.input, "input", "", "request body from a file (- for stdin)")
	cmd.Flags().BoolVarP(&opt.include, "include", "i", false, "print the status line and headers first")
	return cmd
}

// apiOptions is what `banyan api` was asked for.
type apiOptions struct {
	method    string
	rawFields []string // -f: strings
	fields    []string // -F: typed
	headers   []string
	input     string
	include   bool
}

func runAPI(endpoint string, r *remote, out output, opt apiOptions) error {
	path := endpoint
	if !strings.HasPrefix(path, "/") {
		path = "/api/v1/" + path
	}
	hdr := http.Header{}
	for _, h := range opt.headers {
		name, value, ok := strings.Cut(h, ":")
		if !ok || strings.TrimSpace(name) == "" {
			return &usageError{fmt.Sprintf("--header: want 'Name: value', got %q", h)}
		}
		hdr.Set(strings.TrimSpace(name), strings.TrimSpace(value))
	}
	// One table for both field flags: -F after -f, the last spelling of a
	// key winning.
	params := map[string]any{}
	for _, kv := range opt.rawFields {
		k, v, err := splitField(kv)
		if err != nil {
			return err
		}
		params[k] = v
	}
	for _, kv := range opt.fields {
		k, v, err := splitField(kv)
		if err != nil {
			return err
		}
		typed, err := typedValue(v)
		if err != nil {
			return err
		}
		params[k] = typed
	}
	method := strings.ToUpper(opt.method)
	if method == "" {
		method = http.MethodGet
		if len(params) > 0 || opt.input != "" {
			method = http.MethodPost
			// Said, not assumed: one path can answer GET and POST with two
			// operations (objects does), and the wrong one's answer looks
			// like a right one.
			if out.stderr != nil {
				fmt.Fprintln(out.stderr, "api: sent as POST, because fields or --input were given; -X GET sends them as the query string")
			}
		}
	}
	var body io.Reader
	var contentType string
	switch {
	case opt.input != "":
		data, err := readInput(opt.input)
		if err != nil {
			return err
		}
		body, contentType = bytes.NewReader(data), hdr.Get("Content-Type")
		if contentType == "" {
			contentType = "application/json"
		}
	case len(params) > 0 && (method == http.MethodGet || method == http.MethodHead):
		q := url.Values{}
		for k, v := range params {
			q.Set(k, stringify(v))
		}
		path += "?" + q.Encode()
	case len(params) > 0:
		raw, err := json.Marshal(params)
		if err != nil {
			return err
		}
		body, contentType = bytes.NewReader(raw), "application/json"
	}
	res, err := r.client.exchange(method, path, body, contentType, hdr)
	if err != nil {
		return err
	}
	if !res.ok() {
		if opt.include {
			if perr := printResponse(out, res, true); perr != nil {
				return perr
			}
		}
		return envelopeFrom(res.status, bytes.NewReader(res.body))
	}
	return printResponse(out, res, opt.include)
}

// splitField cuts "k=v" (the first =; a value may hold more).
func splitField(kv string) (string, string, error) {
	k, v, ok := strings.Cut(kv, "=")
	if !ok || k == "" {
		return "", "", &usageError{fmt.Sprintf("field: want k=v, got %q", kv)}
	}
	return k, v, nil
}

// typedValue reads a -F value: @file (or @- for stdin) is the file's
// text; anything that parses as JSON is that value (true, 3, null, [1]);
// the rest is a string.
func typedValue(v string) (any, error) {
	if strings.HasPrefix(v, "@") {
		data, err := readInput(v[1:])
		if err != nil {
			return nil, err
		}
		return string(data), nil
	}
	var typed any
	if json.Unmarshal([]byte(v), &typed) == nil {
		return typed, nil
	}
	return v, nil
}

// stringify renders a query value: a string as itself, anything else as
// its JSON.
func stringify(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

// readInput is a file's bytes, or stdin's for "-".
func readInput(name string) ([]byte, error) {
	if name == "-" {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			return nil, fmt.Errorf("stdin: %w", err)
		}
		return data, nil
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func newWhoamiCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "whoami",
		Short: "the account behind the current credential",
		Long: `Asks the server who the credential belongs to — the self-check before
anything else (which account a token is, whether a session still lives).
Prints the account name; --json the server's answer.`,
		Args: cobra.NoArgs,
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, _ []string) error {
			var me apitypes.WhoamiResponse
			res, err := r.client.call(http.MethodGet, "/api/v1/auth/whoami", nil, &me)
			if err != nil {
				return err
			}
			if out.machine() {
				return out.answer(res.body)
			}
			fmt.Fprintln(out.stdout, me.User)
			if me.MustChange {
				fmt.Fprintln(out.stdout, "(the account must choose its own password at the next login)")
			}
			return nil
		}),
	}
}

func newVersionCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "the client's build, and the server's protocol",
		Long: `Reports this binary's build: the module version when it was installed
with go install, else the commit and time stamped in by go build. When a
server resolves (the usual chain: --server, the workspace, BANYAN_SERVER,
the default host) its protocol advertisement rides along; an unreachable
server is a note on stderr, not a failure — the client's version is
still the answer.`,
		Args: cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			if code := runVersion(*wsRoot, stdout, stderr); code != 0 {
				return &exitError{code}
			}
			return nil
		},
	}
}

// buildInfo is what the binary knows about itself.
type buildInfo struct {
	// Version is the module version, or "devel" for an unstamped build.
	Version string `json:"version"`
	Commit  string `json:"commit,omitempty"`
	// Built is the commit's time, RFC 3339.
	Built string `json:"built,omitempty"`
	// Dirty: the working tree had uncommitted changes.
	Dirty bool   `json:"dirty,omitempty"`
	Go    string `json:"go"`
}

// serverVersion is what the server advertises at /api/v1/proto (the
// multi-version contract, docs/client/cli.md §4.4).
type serverVersion struct {
	URL      string   `json:"url"`
	Server   string   `json:"server"`
	Proto    int32    `json:"proto"`
	Features []string `json:"features"`
}

func currentBuild() buildInfo {
	b := buildInfo{Version: "devel", Go: runtime.Version()}
	if bi, ok := debug.ReadBuildInfo(); ok {
		if v := bi.Main.Version; v != "" && v != "(devel)" {
			b.Version = v
		}
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				b.Commit = s.Value
			case "vcs.time":
				b.Built = s.Value
			case "vcs.modified":
				b.Dirty = s.Value == "true"
			}
		}
	}
	return b
}

func runVersion(wsRoot string, stdout, stderr io.Writer) int {
	client := currentBuild()
	var server *serverVersion
	// The server part is best effort: no server is fine, a dead one is a
	// note. Only a --jq that does not parse is a usage error.
	var query *gojq.Query
	if flags.jq != "" {
		parsed, err := gojq.Parse(flags.jq)
		if err != nil {
			return usageErr(stderr, "--jq: %v", err)
		}
		query = parsed
	}
	if r, rerr := resolveRemote(wsRoot, false); rerr == nil {
		var proto apitypes.ProtoResponse
		if _, cerr := r.client.call(http.MethodGet, "/api/v1/proto", nil, &proto); cerr == nil {
			server = &serverVersion{URL: r.server, Server: proto.Server, Proto: proto.Proto, Features: proto.Features}
		} else {
			fmt.Fprintf(stderr, "server %s: unreachable: %v\n", r.server, cerr)
		}
	}
	if query != nil || flags.json {
		raw, err := json.Marshal(struct {
			Client buildInfo      `json:"client"`
			Server *serverVersion `json:"server,omitempty"`
		}{client, server})
		if err != nil {
			return cmdErr(stderr, err)
		}
		if err := (output{stdout: stdout, raw: flags.json, query: query}).answer(raw); err != nil {
			return cmdErr(stderr, err)
		}
		return 0
	}
	line := fmt.Sprintf("banyan %s (%s)", client.Version, client.Go)
	if client.Commit != "" {
		line += " " + shortCommit(client.Commit)
		if client.Built != "" {
			line += ", built " + client.Built
		}
	}
	if client.Dirty {
		line += " (modified)"
	}
	fmt.Fprintln(stdout, line)
	if server != nil {
		fmt.Fprintf(stdout, "banyand proto %d at %s — features %s\n", server.Proto, server.URL, strings.Join(server.Features, ", "))
	}
	return 0
}

// shortCommit keeps a commit readable: 12 hex digits.
func shortCommit(oid string) string {
	if len(oid) > 12 {
		return oid[:12]
	}
	return oid
}
