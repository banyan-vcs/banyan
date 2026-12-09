package console

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/tokenid"
)

// --- git traffic (docs/web/console.md §1-§2) ---

// handleGit routes /{group}/{project}[/path][.git]/{info/refs,git-upload-pack,
// git-receive-pack}: resolve the logical location, authenticate the PAT,
// apply the coarse gate (existence + repo/anchor access), then stream the
// request to the gateway's physical URL under a signed identity. The gateway
// keeps the deep per-ref enforcement (protected, personal branches).
func (s *Server) handleGit(w http.ResponseWriter, r *http.Request) {
	target, endpoint, ok := parseGitURL(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	service := serviceOf(endpoint, r.URL.RawQuery)
	if service == "" {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	loc, err := s.DB.Resolve(ctx, target.group, target.project, target.sub)
	if err != nil {
		http.NotFound(w, r) // unknown or archived: plain 404 (existence hygiene)
		return
	}

	// Authenticate. Missing credentials on a private repo challenge; public
	// repos serve anonymous readers via the signed pseudo-identity.
	u := s.gitIdentity(r)
	if loc.Project.Visibility != Public && u.ID == 0 {
		w.Header().Set("WWW-Authenticate", `Basic realm="banyan"`)
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}

	if service == "git-receive-pack" {
		ok, err := s.DB.CanPush(ctx, u, loc)
		if err != nil || !ok {
			http.Error(w, "permission denied", http.StatusForbidden)
			return
		}
	} else {
		ok, err := s.DB.CanFetch(ctx, u, loc)
		if err != nil || !ok {
			http.NotFound(w, r)
			return
		}
	}

	// Physical URL: /r/{repo_uid}.git[/tree/{sub}]/{endpoint}.
	phys := "/r/" + loc.Project.RepoUID + ".git"
	if loc.Sub != "" {
		phys += "/tree/" + loc.Sub
	}
	name := u.Username
	if u.ID == 0 {
		name = auth.AnonymousUser // public anonymous reader
	}
	s.proxyToGateway(w, r, phys+"/"+endpoint, r.URL.RawQuery, name)
}

// gitIdentity resolves the caller for git traffic. Invalid credentials are
// indistinguishable from none (the coarse gate still applies); the deep
// checks on the gateway only ever see the signed identity anyway.
func (s *Server) gitIdentity(r *http.Request) User {
	tok, basicUser, ok := tokenFromRequest(r)
	if !ok {
		return User{}
	}
	u, err := s.DB.LookupToken(r.Context(), tokenid.Hash(tok))
	if err != nil || (basicUser != "" && basicUser != u.Username) {
		return User{}
	}
	return u
}

type gitTarget struct {
	group, project, sub string
}

// parseGitURL splits a logical git URL. The service endpoint ends the URL;
// ".git" on the last repo segment is optional decoration. Segment 1 is the
// group, segment 2 the project, the remainder the subtree path.
func parseGitURL(path string) (t gitTarget, endpoint string, ok bool) {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if len(segs) < 3 {
		return t, "", false
	}
	end := ""
	switch {
	case segs[len(segs)-1] == "git-upload-pack" || segs[len(segs)-1] == "git-receive-pack":
		end = segs[len(segs)-1]
		segs = segs[:len(segs)-1]
	case len(segs) >= 2 && segs[len(segs)-2] == "info" && segs[len(segs)-1] == "refs":
		end = "info/refs"
		segs = segs[:len(segs)-2]
	default:
		return t, "", false
	}
	if len(segs) < 2 {
		return t, "", false
	}
	if last := segs[len(segs)-1]; strings.HasSuffix(last, ".git") {
		segs[len(segs)-1] = strings.TrimSuffix(last, ".git")
	}
	sub, err := CleanSub(strings.Join(segs[2:], "/"))
	if err != nil {
		return t, "", false
	}
	return gitTarget{group: segs[0], project: segs[1], sub: sub}, end, true
}

// serviceOf derives the requested git service from endpoint + query.
func serviceOf(endpoint, query string) string {
	if endpoint == "git-upload-pack" || endpoint == "git-receive-pack" {
		return endpoint
	}
	for _, kv := range strings.Split(query, "&") {
		if strings.TrimSpace(kv) == "service=git-upload-pack" {
			return "git-upload-pack"
		}
		if strings.TrimSpace(kv) == "service=git-receive-pack" {
			return "git-receive-pack"
		}
	}
	return ""
}

// --- the proxy core ---

// hop-by-hop headers never cross the proxy (RFC 7230 §6.1).
var hopHeaders = []string{
	"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

// clientBody is the client's request body as the upstream request carries it.
//
// The transport writes the upstream request from its own goroutine: the
// body goes straight to the connection, and once its last byte is out the
// transport reads the body once more to learn where it ends. Between those
// two reads this server may already be answering — the handler has the
// upstream's first bytes and writes them, and net/http closes the request
// body of a request it considers read (chunkWriter.writeHeader). The read
// of a closed body is http.ErrBodyReadAfterClose, which the transport takes
// for a failed request write and answers by closing the upstream
// connection — under a response that was streaming fine: the client's
// clone ends with "transfer closed with outstanding read data remaining"
// (pitfall 79, its loud form). The window is a few instructions wide;
// only a loaded machine loses it — CI lost roughly one clone in three, a
// quiet one never.
//
// The body here remembers the end it delivered: what the transport asks
// after that is answered without the server's body. A body the server
// closes before its end is still an error — those bytes never reached the
// upstream, and the request is not the one the client sent.
type clientBody struct {
	io.ReadCloser
	ended bool // the transport's goroutine alone reads and writes it
}

func (b *clientBody) Read(p []byte) (int, error) {
	if b.ended {
		return 0, io.EOF
	}
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.ended = true
	}
	return n, err
}

// upstreamBody answers the body the upstream request carries for a client
// request. A test swaps it to widen the window clientBody closes.
var upstreamBody = func(r *http.Request) io.ReadCloser {
	if r.Body == nil || r.Body == http.NoBody {
		return r.Body
	}
	return &clientBody{ReadCloser: r.Body}
}

// proxyToGateway streams one request to the gateway under a signed identity.
// Bodies flow through chunk-by-chunk (no whole-buffer anywhere — the T46
// discipline applies to the product plane as much as to the storage plane),
// and responses flush per chunk so sideband progress stays live.
func (s *Server) proxyToGateway(w http.ResponseWriter, r *http.Request, path, query, user string) {
	url := s.Gateway + path
	if query != "" {
		url += "?" + query
	}
	out, err := http.NewRequestWithContext(r.Context(), r.Method, url, upstreamBody(r))
	if err != nil {
		http.Error(w, "proxy: "+err.Error(), http.StatusInternalServerError)
		return
	}
	for k, vs := range r.Header {
		for _, v := range vs {
			out.Header.Add(k, v)
		}
	}
	for _, h := range hopHeaders {
		out.Header.Del(h)
	}
	// The console is the credential boundary: the client's Authorization
	// never crosses, the signed vouching does.
	out.Header.Del("Authorization")
	out.Header.Set(auth.IdentityHeaderName, auth.SignIdentity(s.Secret, user, time.Now()))
	out.ContentLength = r.ContentLength

	resp, err := proxyTransport().RoundTrip(out)
	if err != nil {
		http.Error(w, "proxy: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	streamCopy(w, resp.Body)
}

// streamCopy pumps body chunks with a flush after each — sideband progress
// frames must not queue up behind a buffering writer.
//
// An upstream body that breaks mid-stream (connection reset, gateway panic,
// any transport failure) must NOT be relayed as a well-formed short
// response: git would parse a truncated pack inside a cleanly terminated
// stream and report "N bytes of body are still expected" while nothing on
// this side says why. Kill the connection instead — the client gets a hard,
// retryable transport error. Stdlib precedent: ReverseProxy panics with
// http.ErrAbortHandler on mid-body copy errors (Go issue 23643).
func streamCopy(w http.ResponseWriter, body io.Reader) {
	rc := http.NewResponseController(w)
	buf := make([]byte, 64<<10)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return // the client is gone; nothing left to protect
			}
			_ = rc.Flush()
		}
		if err != nil {
			if err != io.EOF {
				log.Printf("console proxy: upstream body broke mid-stream: %v", err)
				panic(http.ErrAbortHandler)
			}
			return
		}
	}
}

var sharedTransport *http.Transport

// proxyTransport: no redirect following (the gateway answers directly), sane
// timeouts that never bound an in-flight pack stream.
func proxyTransport() *http.Transport {
	if sharedTransport == nil {
		sharedTransport = &http.Transport{
			DialContext:         (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			MaxIdleConns:        64,
			IdleConnTimeout:     90 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
		}
	}
	return sharedTransport
}

// --- management-API passthrough (docs/web/console.md §6) ---

// repoMap is how a logical name comes out for a caller.
type repoMap int

const (
	notHere  repoMap = iota // no project of this console's: the request goes on unchanged
	noAccess                // a project the caller cannot read: not there, and nothing is forwarded
	mapped                  // a project the caller may read: the name of its repository
)

// locate resolves the project a request names — "group/project[/…]" — for
// its caller, at the anchor the request addresses. The question is the git
// front's own (CanFetch at the location), so the two faces of one project
// agree on who sees it: a public project is everyone's to read, a private
// one takes a role on the chain, and whoever has none there is told it does
// not exist.
func (s *Server) locate(ctx context.Context, caller User, name, sub string) (string, repoMap) {
	segs := strings.Split(strings.Trim(name, "/"), "/")
	if len(segs) < 2 {
		return "", notHere
	}
	if cleaned, err := CleanSub(sub); err == nil {
		sub = cleaned
	} else { // an anchor this console cannot read is judged at the root
		sub = ""
	}
	loc, err := s.DB.Resolve(ctx, segs[0], segs[1], sub)
	if err != nil {
		return "", notHere
	}
	if ok, err := s.DB.CanFetch(ctx, caller, loc); err != nil || !ok {
		return "", noAccess
	}
	return loc.Project.RepoUID, mapped
}

// proxyAPI forwards every /api/v1 request the console does not own to the
// gateway under the caller's own name, remapping the repo argument wherever
// it appears: as the two path segments after /repos/, as the JSON body's
// "repo" field, or as the ?repo= query value. A project the caller cannot
// read is not there — the answer the console's own faces give — and nothing
// is forwarded; a name that is no project of this console's passes through
// unchanged (physical names for cluster operations keep working).
//
// What the gateway then decides, it decides for the caller: its rules, its
// management plane and its reads take the signed identity, as they do for
// git traffic. A call that brought no credentials crosses with none signed,
// and the gateway answers it as it answers any unauthenticated request.
func (s *Server) proxyAPI(w http.ResponseWriter, r *http.Request, caller User) {
	ctx := r.Context()
	path := r.URL.Path
	query := r.URL.Query()

	var body io.Reader = r.Body
	clen := r.ContentLength
	var fields map[string]any // the body's JSON, when it is small enough to read
	if r.Body != nil && (r.Method == http.MethodPost || r.Method == http.MethodPut) {
		const rewriteCap = 1 << 20
		raw, err := io.ReadAll(io.LimitReader(r.Body, rewriteCap+1))
		if err == nil && len(raw) > 0 {
			if len(raw) > rewriteCap {
				// Larger than the JSON rewrite cap: stream the full body
				// intact rather than silently truncating at 1 MiB.
				body = io.MultiReader(bytes.NewReader(raw), r.Body)
			} else {
				_ = json.Unmarshal(raw, &fields)
				body = bytes.NewReader(raw)
				clen = int64(len(raw))
			}
		}
	}

	// Path: /api/v1/repos/{group}/{project}/...
	var segs []string
	if rest, ok := strings.CutPrefix(path, "/api/v1/repos/"); ok {
		if all := strings.Split(rest, "/"); len(all) >= 2 {
			segs = all
		}
	}
	pathRepo := ""
	if segs != nil {
		pathRepo = segs[0] + "/" + segs[1]
	}
	bodyRepo, _ := fields["repo"].(string)
	queryRepo := query.Get("repo")
	// The anchor the request addresses is its ?sub=, or its body's.
	sub := query.Get("sub")
	if fromBody, _ := fields["sub"].(string); sub == "" {
		sub = fromBody
	}

	// Nothing is forwarded when the caller cannot read a project the
	// request names.
	hidden := false
	remap := func(name string) (string, bool) {
		if name == "" {
			return "", false
		}
		uid, state := s.locate(ctx, caller, name, sub)
		if state == noAccess {
			hidden = true
		}
		return uid, state == mapped
	}
	pathUID, pathOK := remap(pathRepo)
	bodyUID, bodyOK := remap(bodyRepo)
	queryUID, queryOK := remap(queryRepo)
	if hidden {
		if caller.ID == 0 {
			w.Header().Set("WWW-Authenticate", `Basic realm="banyan"`)
			apiErr(w, http.StatusUnauthorized, "UNAUTHORIZED", "a personal access token is required")
		} else {
			apiErr(w, http.StatusNotFound, "NOT_FOUND", "no such project")
		}
		return
	}
	if pathOK {
		path = "/api/v1/repos/" + pathUID
		if len(segs) > 2 {
			path += "/" + strings.Join(segs[2:], "/")
		}
	}
	if queryOK {
		query.Set("repo", queryUID)
	}
	if bodyOK {
		fields["repo"] = bodyUID
		if remade, err := json.Marshal(fields); err == nil {
			body = bytes.NewReader(remade)
			clen = int64(len(remade))
		}
	}

	out, err := http.NewRequestWithContext(ctx, r.Method, s.Gateway+path+"?"+query.Encode(), body)
	if err != nil {
		apiErr(w, http.StatusInternalServerError, "INTERNAL", err.Error())
		return
	}
	for k, vs := range r.Header {
		for _, v := range vs {
			out.Header.Add(k, v)
		}
	}
	for _, h := range hopHeaders {
		out.Header.Del(h)
	}
	// The console is the credential boundary here as on the git front: the
	// client's credentials never cross, and neither does a vouching it
	// brings — the signature is the console's own, for the caller alone.
	out.Header.Del("Authorization")
	out.Header.Del(auth.IdentityHeaderName)
	if caller.ID != 0 {
		out.Header.Set(auth.IdentityHeaderName, auth.SignIdentity(s.Secret, caller.Username, time.Now()))
	}
	out.ContentLength = clen

	resp, err := proxyTransport().RoundTrip(out)
	if err != nil {
		apiErr(w, http.StatusBadGateway, "UPSTREAM", err.Error())
		return
	}
	defer resp.Body.Close()
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	streamCopy(w, resp.Body)
}
