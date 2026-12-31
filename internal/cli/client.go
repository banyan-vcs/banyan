package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/banyan-vcs/banyan/internal/cliproto"
)

// client is the thin workspace's transport (docs/client/cli.md §4): plain JSON RPC to
// the httpd frontend. Error envelopes (docs/gateway/service-api.md §3.2) become *apiError so
// Run can map codes to exit codes (1 conflict / 2 server / 3 network).
//
// Two HTTP clients share one transport: `http` keeps a 60s wall clock for
// small JSON calls, `raw` has NO overall timeout for streams (fetch-trees
// frames, blob GETs, batch frames) — a big clone over a slow link must
// not die mid-body at an arbitrary second mark; dial/TLS/header timeouts
// still bound a dead peer (docs/operations/performance.md §9 D).
type client struct {
	base string
	http *http.Client
	raw  *http.Client
	// authHeader rides every request when a session credential (or a URL
	// userinfo override) exists for this server — docs/client/cli.md §4.5.
	authHeader string
	// refreshSSH: the server's SSH address when the credential came from
	// the banyan-auth exec — a 401 re-mints silently.
	refreshSSH string
	// envToken: the credential is BANYAN_TOKEN (docs/client/cli.md §4.5b) —
	// not re-minted, and a 401 points at the variable, not at login.
	envToken bool
	// caps/capsRoot: the cached server capabilities (multi-version
	// contract, docs/client/cli.md §4.4) — nil caps = unknown server, the
	// in-protocol fallbacks carry those.
	caps     *serverCaps
	capsRoot string
}

type apiError struct {
	Code    string
	Message string
	Status  int
}

func (e *apiError) Error() string {
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// netError marks transport-level failures (connection refused, timeout) —
// exit code 3, distinct from server-side errors.
type netError struct{ err error }

func (e *netError) Error() string { return e.err.Error() }
func (e *netError) Unwrap() error { return e.err }

func isConflictErr(err error) bool {
	api, ok := err.(*apiError)
	return ok && strings.HasPrefix(api.Code, "CONFLICT_")
}

func newClient(base string) *client {
	tr := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   8, // the batch/parallel lanes keep several streams hot
	}
	c := &client{
		base: strings.TrimSuffix(base, "/"),
		http: &http.Client{Timeout: 60 * time.Second, Transport: tr},
		raw:  &http.Client{Transport: tr},
	}
	// Session credential for this server (banyan login; docs/client/cli.md
	// §4.5) — short-lived, attached to every request. Expired ones still
	// ride: the 401 path re-mints over SSH when that's how they arrived.
	if cred := credForHost(c.base); cred != nil && cred.Token != "" {
		c.authHeader = basicHeaderValue(cred.User, cred.Token)
		if cred.Method == "ssh" {
			c.refreshSSH = cred.SSHAddr
		}
	}
	// BANYAN_TOKEN rides ahead of a stored session (docs/client/cli.md
	// §4.5b): the non-interactive lane for agents and CI. It is never
	// written to the store and never re-minted. The user name is optional —
	// the server resolves the token on its own; BANYAN_USER only pins that
	// it must belong to that account.
	if tok := os.Getenv("BANYAN_TOKEN"); tok != "" {
		c.authHeader = basicHeaderValue(os.Getenv("BANYAN_USER"), tok)
		c.refreshSSH, c.envToken = "", true
	}
	return c
}

// setBasic overrides the credential from a URL's userinfo
// (http://alice:demo@host/... now authenticates instead of being dropped).
func (c *client) setBasic(user, pass string) {
	if user == "" {
		return
	}
	c.authHeader = basicHeaderValue(user, pass)
	c.refreshSSH = ""
	c.envToken = false
}

// reauth mints a fresh session over SSH after a 401; false when this
// credential can't refresh (web path: the user re-runs banyan login).
func (c *client) reauth() bool {
	if c.refreshSSH == "" {
		return false
	}
	cred := credForHost(c.base)
	if cred == nil || cred.Token == "" {
		return false
	}
	// The retry is silent by design; the line alone says why the request
	// goes out again.
	renew := prog.startWait("renewing the session", "over SSH", 0)
	defer renew.done()
	minted, err := sshMint(c.refreshSSH, cred.User)
	if err != nil {
		return false
	}
	putCred(c.base, credential{User: minted.User, Token: minted.Token, Expires: minted.Expires, Method: "ssh", SSHAddr: c.refreshSSH})
	c.authHeader = basicHeaderValue(minted.User, minted.Token)
	return true
}

// authorize stamps the session header when present.
func (c *client) authorize(req *http.Request) {
	if c.authHeader != "" {
		req.Header.Set("Authorization", c.authHeader)
	}
}

func (c *client) do(method, path string, body io.Reader, contentType string) (*http.Response, error) {
	return c.doWith(method, path, body, contentType, nil)
}

// sendOn executes one HTTP request on hc with a single silent 401 reauth
// retry. Callers pass bodyBytes so the retry can replay the body whole.
// sent, when given, receives the body's bytes as the transport takes them.
// Every request is a wait on the line — method, path and the client's
// limit — until its headers arrive; a phase that already owns the line
// (an upload, a frame being received) keeps it.
func (c *client) sendOn(hc *http.Client, method, path string, bodyBytes []byte, contentType string, hdr http.Header, sent func(int64)) (*http.Response, error) {
	send := func() (*http.Response, error) {
		wait := prog.request(method, path, hc.Timeout)
		defer wait.done()
		var r io.Reader
		if bodyBytes != nil {
			r = bytes.NewReader(bodyBytes)
			if sent != nil {
				r = &tallyReader{r: r, add: sent}
			}
		}
		req, err := http.NewRequest(method, c.base+path, r)
		if err != nil {
			return nil, &netError{err}
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		for k, vs := range hdr {
			req.Header[k] = vs
		}
		c.authorize(req)
		resp, err := hc.Do(req)
		if err != nil {
			return nil, &netError{err}
		}
		return resp, nil
	}
	resp, err := send()
	if err == nil && resp.StatusCode == http.StatusUnauthorized && c.reauth() {
		resp.Body.Close()
		return send() // fresh session, one silent retry
	}
	return resp, err
}

// tallyReader reports a body's bytes as the transport takes them: what
// left the process, as close to the wire as the client can see.
type tallyReader struct {
	r   io.Reader
	add func(int64)
}

func (t *tallyReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 {
		t.add(int64(n))
	}
	return n, err
}

// doWith is do with extra request headers.
func (c *client) doWith(method, path string, body io.Reader, contentType string, hdr http.Header) (*http.Response, error) {
	return c.doWithOn(c.http, method, path, body, contentType, hdr)
}

// doWithOn is doWith on a client of the caller's choosing.
func (c *client) doWithOn(hc *http.Client, method, path string, body io.Reader, contentType string, hdr http.Header) (*http.Response, error) {
	// Snapshot the body: the 401 reauth retry must re-send it whole
	// (callers pass in-memory readers — uploads are pre-chunked).
	var bodyBytes []byte
	if body != nil {
		bodyBytes, _ = io.ReadAll(body)
	}
	return c.sendOn(hc, method, path, bodyBytes, contentType, hdr, nil)
}

// hint401 decorates a final 401 with the re-login line when the stored
// credential cannot refresh (the web path — SSH sessions re-mint silently,
// so they never surface here). The raw envelope gives the user no direction.
func (c *client) hint401(err error) error {
	if api, ok := err.(*apiError); ok && api.Status == http.StatusUnauthorized && c.refreshSSH == "" && c.authHeader != "" {
		if c.envToken {
			api.Message += " — BANYAN_TOKEN was rejected: check the token, and BANYAN_USER when it is set"
		} else {
			api.Message += " — re-login: banyan login " + c.base
		}
	}
	return err
}

// post sends a JSON request; a 2xx response is decoded into out (when non-nil).
func (c *client) post(path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	resp, err := c.do(http.MethodPost, path, body, "application/json")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return c.hint401(decodeResp(resp, out))
}

// postRaw sends a JSON request and returns the raw STREAM response on the
// no-wall-clock client (callers inspect Content-Type and parse frames).
func (c *client) postRaw(path string, in any) (*http.Response, error) {
	return c.postRawOn(c.raw, path, in)
}

func (c *client) postRawOn(hc *http.Client, path string, in any) (*http.Response, error) {
	var bodyBytes []byte
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		bodyBytes = raw
	}
	resp, err := c.sendOn(hc, http.MethodPost, path, bodyBytes, "application/json", nil, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		apiErr := envelopeErr(resp) // reads the body BEFORE the close
		resp.Body.Close()
		return nil, c.hint401(apiErr)
	}
	return resp, nil
}

// response is one answered exchange: the status line, the headers and the
// body as the server wrote it. --json prints the bytes verbatim;
// json.Indent only adds whitespace between tokens, so no value is
// re-encoded.
type response struct {
	status int
	text   string // the status line's text: "200 OK"
	header http.Header
	body   []byte
}

// decode parses a JSON body into out.
func (r *response) decode(out any) error {
	return json.Unmarshal(r.body, out)
}

// call is the lane the API-backed commands ride (docs/client/cli.md §5b):
// any method, any path, the answer kept raw. in, when not nil, is
// JSON-encoded as the request body; out, when non-nil, receives a decoded
// 2xx body. Every other status is an *apiError carrying the envelope's
// code, so a 409 stays exit 1 and everything else exit 2 through cmdErr.
func (c *client) call(method, path string, in, out any) (*response, error) {
	return c.callOn(c.http, method, path, in, out)
}

// callLong is call for an operation the server answers when it is done —
// a backup, a repack, an import that may run for minutes: the streaming
// client, which has no timeout of its own.
func (c *client) callLong(method, path string, in, out any) (*response, error) {
	return c.callOn(c.raw, method, path, in, out)
}

func (c *client) callOn(hc *http.Client, method, path string, in, out any) (*response, error) {
	var body io.Reader
	var contentType string
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return nil, err
		}
		body, contentType = bytes.NewReader(raw), "application/json"
	}
	res, err := c.exchangeOn(hc, method, path, body, contentType, nil)
	if err != nil {
		return nil, err
	}
	if !res.ok() {
		return nil, c.hint401(envelopeFrom(res.status, bytes.NewReader(res.body)))
	}
	if out != nil {
		if err := res.decode(out); err != nil {
			return nil, fmt.Errorf("%s %s: not the JSON the contract declares: %w", method, path, err)
		}
	}
	return res, nil
}

// ok reports a 2xx.
func (r *response) ok() bool { return r.status >= 200 && r.status <= 299 }

// exchange sends one request and reads the whole answer, whatever its
// status: `banyan api` prints failures as received. hdr adds or replaces
// request headers (Content-Type included).
func (c *client) exchange(method, path string, body io.Reader, contentType string, hdr http.Header) (*response, error) {
	return c.exchangeOn(c.http, method, path, body, contentType, hdr)
}

// exchangeOn is exchange on a client of the caller's choosing.
func (c *client) exchangeOn(hc *http.Client, method, path string, body io.Reader, contentType string, hdr http.Header) (*response, error) {
	resp, err := c.doWithOn(hc, method, path, body, contentType, hdr)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, &netError{err}
	}
	return &response{status: resp.StatusCode, text: resp.Status, header: resp.Header, body: raw}, nil
}

func (c *client) getBytes(path string) ([]byte, error) {
	resp, err := c.rawGet(path)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, envelopeErr(resp)
	}
	return io.ReadAll(resp.Body)
}

// rawGet issues a GET on the no-wall-clock client — object bytes may be
// arbitrarily large on arbitrarily slow links.
func (c *client) rawGet(path string) (*http.Response, error) {
	return c.sendOn(c.raw, http.MethodGet, path, nil, "", nil, nil)
}

// getObjectsBatch fetches a chunk of objects over ONE connection as the
// CLI protocol's zlib frame (docs/operations/performance.md §9 D). A
// server without the endpoint answers a JSON error envelope — the caller
// falls back to per-oid GETs, so old servers keep working.
func (c *client) getObjectsBatch(repo string, oids []string) (map[string][]byte, error) {
	resp, err := c.postRaw("/api/v1/objects/batch", map[string]any{"repo": repo, "oids": oids})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), cliproto.ContentTypeObjects) {
		return nil, fmt.Errorf("objects/batch: unexpected content-type %q", resp.Header.Get("Content-Type"))
	}
	_, records, err := cliproto.ParseObjectsFrame(resp.Body)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]byte, len(records))
	for _, o := range records {
		out[o.OID] = o.Data
	}
	return out, nil
}

func decodeResp(resp *http.Response, out any) error {
	// The JSON face's success vocabulary is 200 and 201 Created (merge
	// request creation answers 201) — anything else carries the envelope.
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return envelopeErr(resp)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func envelopeErr(resp *http.Response) error {
	return envelopeFrom(resp.StatusCode, resp.Body)
}

// envelopeFrom turns a failure body into an *apiError. A body that is not
// the gateway's envelope — the plain-text 401 of the auth fence, a proxy's
// HTML error page — is quoted as the message when it is short enough to be
// one; the raw text says more than "unexpected response" ever did.
func envelopeFrom(status int, body io.Reader) error {
	raw, _ := io.ReadAll(io.LimitReader(body, 4096))
	var env struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &env) == nil && env.Error.Code != "" {
		return &apiError{Code: env.Error.Code, Message: env.Error.Message, Status: status}
	}
	message := "unexpected response"
	if text := strings.TrimSpace(string(raw)); text != "" && utf8.ValidString(text) && len(text) <= 200 && !strings.ContainsAny(text, "<>\n") {
		message = text
	}
	return &apiError{Code: "HTTP_" + strconv.Itoa(status), Message: message, Status: status}
}

// --- typed API wrappers ---

// fetchTreesResponse is the shared CLI-protocol shape (internal/cliproto
// owns the framing both ends speak — v2 zlib records + deltas, v1 and
// JSON as the downgrade ladder).
type fetchTreesResponse = cliproto.FetchResult

// fetchFormat picks the framing hint: v2 unless the capability cache
// knows this server predates it (an old server would otherwise downgrade
// the whole clone to JSON framing — correct but 1.33x the bytes).
func (c *client) fetchFormat() string {
	if !c.caps.has("fetch-trees-bin2") {
		return "bin"
	}
	return "binz"
}

// fetchTrees fetches one view. The line opens before the request — the wait
// for the server to start is part of receiving — and the frame's header
// turns it into a count once the server says how much it holds; a server
// that announces nothing leaves it counting what arrives.
func (c *client) fetchTrees(repo, sub, rev, haveTree string, paths []string) (res *fetchTreesResponse, err error) {
	req := map[string]any{"repo": repo, "format": c.fetchFormat()}
	if sub != "" {
		req["sub"] = sub
	}
	if rev != "" {
		req["rev"] = rev
	}
	if haveTree != "" {
		req["haveTree"] = haveTree
	}
	if len(paths) > 0 {
		req["paths"] = paths
	}
	ph := prog.startCount("receiving objects", "received", "objects", -1)
	defer ph.end(&err)
	resp, err := c.postRaw("/api/v1/fetch-trees", req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch ct := resp.Header.Get("Content-Type"); {
	case strings.HasPrefix(ct, cliproto.ContentTypeV2), strings.HasPrefix(ct, cliproto.ContentTypeV1):
		return cliproto.ParseProgress(resp.Body, &cliproto.Progress{
			Header: func(trees, blobs, deltas, pending int, _ int64) {
				if n := trees + blobs + deltas; n > 0 {
					ph.setTotal(int64(n))
				}
			},
			Record: func(_ byte, size int) {
				ph.add(1)
				ph.addBytes(int64(size))
			},
		}) // magic sniff picks v1/v2 — older servers degrade silently
	}
	// Oldest server: JSON response (content negotiation by response type) —
	// one document, counted as it is decoded.
	var out fetchTreesResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	for _, raw := range out.Trees {
		ph.add(1)
		ph.addBytes(int64(len(raw)))
	}
	for _, raw := range out.Blobs {
		ph.add(1)
		ph.addBytes(int64(len(raw)))
	}
	return &out, nil
}

// putObjects uploads a commit's blobs in ≤64MiB chunks (docs/operations/
// performance.md §9 E): a huge commit neither builds one giant request
// body nor leans on any single POST succeeding. Each chunk rides the
// binary frames with per-record zlib (§9 A2); an older server that
// answers 400 on the unknown Content-Type gets the JSON body once — the
// multi-version ladder, cheap because it only ever fires on old servers.
// The line totals each chunk as its frame is built — the wire size is
// known before the request — and counts the bytes the transport takes.
var putChunkBytes = 64 << 20 // var: the chunking test shrinks it

func (c *client) putObjects(repo string, objs []cliproto.ObjectRecord) (err error) {
	ph := prog.startBytes("uploading", "uploaded", -1)
	defer ph.end(&err)
	var chunk []cliproto.ObjectRecord
	var carried int
	flush := func() error {
		if len(chunk) == 0 {
			return nil
		}
		err := c.putObjectsOnce(repo, chunk, ph)
		chunk = chunk[:0]
		carried = 0
		return err
	}
	for _, o := range objs {
		if len(chunk) > 0 && carried+len(o.Data) > putChunkBytes {
			if err := flush(); err != nil {
				return err
			}
		}
		chunk = append(chunk, o)
		carried += len(o.Data)
	}
	return flush()
}

func (c *client) putObjectsOnce(repo string, objs []cliproto.ObjectRecord, ph *phase) error {
	if !c.caps.has("objects-frame") {
		// The cache knows: JSON only (no trial POST to burn). That body is
		// marshaled inside the call, so its bytes ride uncounted.
		return c.putObjectsJSON(repo, objs)
	}
	var buf bytes.Buffer
	if err := cliproto.WriteObjectsFrame(&buf, repo, "sha1", objs); err != nil {
		return err
	}
	ph.growTotal(int64(buf.Len()))
	resp, err := c.sendOn(c.http, http.MethodPost, "/api/v1/objects/content", buf.Bytes(), cliproto.ContentTypeObjects, nil, ph.add)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusOK {
		resp.Body.Close()
		return nil
	}
	if resp.StatusCode == http.StatusBadRequest {
		resp.Body.Close() // an older server: release the connection before the JSON retry
		c.capsStale()     // the cache was wrong or absent — next command rediscovers
		return c.putObjectsJSON(repo, objs)
	}
	defer resp.Body.Close()
	return envelopeErr(resp)
}

func (c *client) putObjectsJSON(repo string, objs []cliproto.ObjectRecord) error {
	var jsonObjs []map[string]any
	for _, o := range objs {
		jsonObjs = append(jsonObjs, map[string]any{"oid": o.OID, "type": o.Type, "data": o.Data})
	}
	return c.post("/api/v1/objects/content", map[string]any{"repo": repo, "objects": jsonObjs}, nil)
}

type commitResponse struct {
	Head     string `json:"head"`
	RootView string `json:"rootView"`
	Tree     string `json:"tree"`
}

func (c *client) commit(repo, sub, branch, base, message, name, email string, changes []map[string]any) (*commitResponse, error) {
	req := map[string]any{
		"repo": repo, "base": base, "message": message, "changes": changes,
		"author": map[string]string{"name": name, "email": email},
	}
	if sub != "" {
		req["sub"] = sub
	}
	if branch != "" {
		req["branch"] = branch
	}
	var out commitResponse
	if err := c.post("/api/v1/commit", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

type syncResponse struct {
	Status   string `json:"status"` // uptodate | rebased
	Rebased  int    `json:"rebased"`
	Head     string `json:"head"`
	RootView string `json:"rootView"`
}

func (c *client) sync(repo, sub, branch string) (*syncResponse, error) {
	req := map[string]any{"repo": repo, "sub": sub}
	if branch != "" {
		req["branch"] = branch
	}
	var out syncResponse
	if err := c.post("/api/v1/sync", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *client) getObject(repo, oid string) ([]byte, error) {
	return c.getBytes("/api/v1/objects?repo=" + url.QueryEscape(repo) + "&oid=" + url.QueryEscape(oid))
}
