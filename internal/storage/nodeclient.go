package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/banyan-vcs/banyan/internal/clusterauth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// NodeClient is the gateway's / reconciler's HTTP client to one storage node
// (docs/storage/ha.md §3): packs travel as raw bodies, content-addressed by
// query params; the warehouse endpoints speak JSON.
type NodeClient struct {
	Addr string
	// Token is the credential the node asks of every caller on that
	// surface (internal/clusterauth). It rides each request, whichever
	// method sent it: the transport reads the field as the request leaves.
	Token clusterauth.Token
	HTTP  *http.Client
}

// Node request timeouts are layered (docs/storage/ha.md §3): connection setup and
// response headers get fixed transport budgets — the only phases with no
// progress signal — while body streaming is governed by the caller's ctx
// alone. A whole-client Timeout would cap every body read: a multi-GB pack
// transfer would die at the 5-minute mark regardless of steady progress,
// and a stalled small read would wait the full budget for nothing.
var (
	nodeDialTimeout         = 10 * time.Second
	nodeResponseHeaderWait  = 60 * time.Second
	nodeTLSHandshakeTimeout = 10 * time.Second
)

func NewNodeClient(addr string) *NodeClient {
	n := &NodeClient{Addr: addr}
	n.HTTP = &http.Client{Transport: clusterauth.Transport(&n.Token, &http.Transport{
		DialContext:           (&net.Dialer{Timeout: nodeDialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   nodeTLSHandshakeTimeout,
		ResponseHeaderTimeout: nodeResponseHeaderWait,
		IdleConnTimeout:       90 * time.Second,
	})}
	return n
}

// --- the one request path every call takes ---

// StatusError is an answer the node gave that the call did not want. The
// text names the node, the call and the status; Code lets a caller tell
// one refusal from another — a 404 on the idx endpoint is a node that
// predates it, a 409 is a refused rename.
type StatusError struct {
	Addr   string
	Op     string
	Code   int
	Reason string
}

func (e *StatusError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("storage %s %s: status %d: %s", e.Addr, e.Op, e.Code, e.Reason)
	}
	return fmt.Sprintf("storage %s %s: status %d", e.Addr, e.Op, e.Code)
}

// checked hands back the answer once its status is one of want; any other
// status becomes an error carrying what the node said. op names the call in
// that error: a bare 409 cannot be told apart from a vanished source and an
// occupied target, and the node already knows which.
func (n *NodeClient) checked(req *http.Request, op string, want ...int) (*http.Response, error) {
	resp, err := n.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	for _, code := range want {
		if resp.StatusCode == code {
			return resp, nil
		}
	}
	defer resp.Body.Close()
	reason, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	reason = bytes.TrimSpace(reason)
	return nil, &StatusError{Addr: n.Addr, Op: op, Code: resp.StatusCode, Reason: string(reason)}
}

// send is checked over a request built from its parts.
func (n *NodeClient) send(ctx context.Context, method, url, op string, body io.Reader, want ...int) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	return n.checked(req, op, want...)
}

// jsonCall is the warehouse endpoints' shape: in goes as a JSON body (nil
// sends nothing), the answer is decoded into out (nil discards it).
func (n *NodeClient) jsonCall(ctx context.Context, method, url, op string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := n.checked(req, op, http.StatusOK)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		io.Copy(io.Discard, resp.Body) // drained, so the connection is reused
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// --- the warehouse endpoints ---

// The request bodies as the node decodes them (internal/storenode).
type (
	renameBody struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	repoBody struct {
		Repo string `json:"repo"`
	}
	cleanTmpBody struct {
		Repo      string `json:"repo"`
		MinAgeSec int    `json:"min_age_sec"`
	}
)

// RenameRepo asks a node to move a repo directory between storage keys
// (named addressing, docs/storage/storage.md §6). A node without the source answers OK —
// the move is idempotent per node.
func (n *NodeClient) RenameRepo(ctx context.Context, from, to string) error {
	return n.jsonCall(ctx, http.MethodPost, n.Addr+"/internal/pack/rename", "rename "+from+"→"+to,
		renameBody{From: from, To: to}, nil)
}

// DeleteRepo asks a node to drop a repo's whole storage directory.
func (n *NodeClient) DeleteRepo(ctx context.Context, repo string) error {
	return n.jsonCall(ctx, http.MethodPost, n.Addr+"/internal/pack/delete-repo", "delete "+repo,
		repoBody{Repo: repo}, nil)
}

// ListKeys enumerates the storage keys present on the node (fleet sweep
// whole-key phase, docs/storage/ha.md §8.7).
func (n *NodeClient) ListKeys(ctx context.Context) ([]string, error) {
	var out struct {
		Keys []string `json:"keys"`
	}
	if err := n.jsonCall(ctx, http.MethodGet, n.Addr+"/internal/keys", "list keys", nil, &out); err != nil {
		return nil, err
	}
	return out.Keys, nil
}

// ListRepoPacks enumerates the pack files under one storage key with their
// mtimes (fleet sweep pack phase: diff against the central registry).
func (n *NodeClient) ListRepoPacks(ctx context.Context, repo string) ([]NodePackEntry, error) {
	var out struct {
		Packs []NodePackEntry `json:"packs"`
	}
	path := "/internal/pack/list?repo=" + url.QueryEscape(repo)
	if err := n.jsonCall(ctx, http.MethodGet, n.Addr+path, "list "+repo, nil, &out); err != nil {
		return nil, err
	}
	return out.Packs, nil
}

// CleanTmp removes crashed-landing tmp files older than minAge under one
// storage key; returns (removed, reclaimed bytes).
func (n *NodeClient) CleanTmp(ctx context.Context, repo string, minAge time.Duration) (int, int64, error) {
	var out struct {
		Removed int   `json:"removed"`
		Bytes   int64 `json:"bytes"`
	}
	err := n.jsonCall(ctx, http.MethodPost, n.Addr+"/internal/pack/clean-tmp", "clean "+repo,
		cleanTmpBody{Repo: repo, MinAgeSec: int(minAge / time.Second)}, &out)
	return out.Removed, out.Bytes, err
}

// --- the pack endpoints ---

func (n *NodeClient) packURL(repo string, packOID model.OID) string {
	return n.Addr + "/internal/pack?repo=" + url.QueryEscape(repo) + "&oid=" + url.QueryEscape(string(packOID))
}

func (n *NodeClient) PutPack(ctx context.Context, repo string, packOID model.OID, packBytes, idxBytes []byte) error {
	return n.put(ctx, repo, packOID, func() (io.Reader, error) { return bytes.NewReader(packBytes), nil }, 0, idxBytes)
}

// PutPackStream streams the pack body from open() (one pass, no buffering)
// with ContentLength set so the node can size-check the landing file.
func (n *NodeClient) PutPackStream(ctx context.Context, repo string, packOID model.OID, size int64, open func() (io.ReadCloser, error), idxBytes []byte) error {
	return n.put(ctx, repo, packOID, func() (io.Reader, error) { return open() }, size, idxBytes)
}

// The idx-building PUT's spelling. The gateway asks with a header value no
// idx ever decodes to; a node from before it builds idx files lands the pack
// without one, as it always did. Such a PUT answers its status before the
// pass over the bytes begins — it takes minutes for a large pack, and no
// status can wait that long on the wire — and the verdict rides the body.
const (
	IdxBuildHeader = "build"
	IdxBuildOK     = "ok\n"
)

// idxBuildBudget bounds how long one holder gets to write a pack's idx: a
// fixed allowance for the small packs and a byte rate for the large ones.
// The rate is well under what one goroutine indexes at, so a healthy node
// finishes in a fraction of it; the bound is for a node that died part way.
func idxBuildBudget(size int64) time.Duration {
	return 10*time.Minute + time.Duration(float64(size)/(2<<20)*float64(time.Second))
}

// PutPackBuild streams the pack and asks the node to write its own idx from
// the bytes it lands (docs/storage/distribution.md §4.2 step 2). The node
// answers ok once the idx is beside the pack; a pack it could not index it
// takes back before it says so, and the error names the reason. A node from
// before idx building ignores the request, lands the pack and says nothing
// more: an empty verdict is that, a landing without an idx.
func (n *NodeClient) PutPackBuild(ctx context.Context, repo string, packOID model.OID, size int64, open func() (io.Reader, error)) error {
	ctx, cancel := context.WithTimeout(ctx, idxBuildBudget(size))
	defer cancel()
	body, err := open()
	if err != nil {
		return err
	}
	if c, ok := body.(io.Closer); ok {
		defer c.Close()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, n.packURL(repo, packOID), body)
	if err != nil {
		return err
	}
	if size > 0 {
		req.ContentLength = size
	}
	req.Header.Set("X-Banyan-Idx", IdxBuildHeader)
	resp, err := n.checked(req, "put "+string(packOID), http.StatusOK)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	verdict, rerr := io.ReadAll(resp.Body)
	if rerr != nil {
		return fmt.Errorf("storage %s put %s: the idx verdict did not arrive: %w", n.Addr, packOID, rerr)
	}
	// A verdict that is neither ok nor empty is a node naming its refusal.
	if v := string(verdict); v != IdxBuildOK && bytes.TrimSpace(verdict) != nil {
		return fmt.Errorf("storage %s put %s: idx not written: %s", n.Addr, packOID, bytes.TrimSpace(verdict))
	}
	return nil
}

// idxHeaderMax is the largest idx still sent in the pack PUT's X-Banyan-Idx
// header. net/http refuses a request whose headers pass 1 MiB, and an idx
// v2 is 28 bytes an object before base64 — a pack of some 28,000 objects
// or more had its whole write refused.
const idxHeaderMax = 768 << 10

// put lands one pack and its idx on the node. An idx that fits the request
// header rides it, and one request carries both: the spelling every node
// has always understood. One that does not is sent as a body to
// /internal/pack/idx, after the pack. A node that predates that endpoint
// answers 404 to it; for such a node the pack is sent again with the
// header, the only transport it has.
func (n *NodeClient) put(ctx context.Context, repo string, packOID model.OID, open func() (io.Reader, error), size int64, idxBytes []byte) error {
	h := meta.EncodeIdxHeader(idxBytes)
	if len(h) <= idxHeaderMax {
		return n.putOnce(ctx, repo, packOID, open, size, h)
	}
	if err := n.putOnce(ctx, repo, packOID, open, size, ""); err != nil {
		return err
	}
	err := n.PutIdx(ctx, repo, packOID, idxBytes)
	var se *StatusError
	if err == nil || !errors.As(err, &se) || se.Code != http.StatusNotFound {
		return err
	}
	return n.putOnce(ctx, repo, packOID, open, size, h)
}

// putOnce sends one pack PUT. A size above zero is declared as
// Content-Length — the number the node checks its landing file against; a
// reader that knows its own length declares it for itself.
func (n *NodeClient) putOnce(ctx context.Context, repo string, packOID model.OID, open func() (io.Reader, error), size int64, idxHeader string) error {
	body, err := open()
	if err != nil {
		return err
	}
	if c, ok := body.(io.Closer); ok {
		defer c.Close()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, n.packURL(repo, packOID), body)
	if err != nil {
		return err
	}
	if size > 0 {
		req.ContentLength = size
	}
	if idxHeader != "" {
		req.Header.Set("X-Banyan-Idx", idxHeader)
	}
	resp, err := n.checked(req, "put "+string(packOID), http.StatusOK)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return nil
}

// PutIdx lands a pack's idx beside the pack, as a body. The pack is landed
// first; the node refuses an idx with no pack under it.
func (n *NodeClient) PutIdx(ctx context.Context, repo string, packOID model.OID, idxBytes []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, n.idxURL(repo, packOID), bytes.NewReader(idxBytes))
	if err != nil {
		return err
	}
	resp, err := n.checked(req, "put idx "+string(packOID), http.StatusOK)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return nil
}

// GetIdx reads a pack's idx from the node — the half of a pack a replica
// needs beside the bytes. A node without the idx answers ErrObjectNotFound.
func (n *NodeClient) GetIdx(ctx context.Context, repo string, packOID model.OID) ([]byte, error) {
	resp, err := n.send(ctx, http.MethodGet, n.idxURL(repo, packOID), "get idx "+string(packOID), nil,
		http.StatusOK, http.StatusNotFound)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		io.Copy(io.Discard, resp.Body)
		return nil, fmt.Errorf("%w: idx of %s on %s", model.ErrObjectNotFound, packOID, n.Addr)
	}
	return io.ReadAll(resp.Body)
}

// BuildIdx asks the node to write the idx for a pack it holds, from the
// bytes on its disk, and answers it. A node without the pack — or one from
// before the endpoint — answers ErrObjectNotFound.
func (n *NodeClient) BuildIdx(ctx context.Context, repo string, packOID model.OID) ([]byte, error) {
	url := n.Addr + "/internal/pack/idx/build?repo=" + url.QueryEscape(repo) + "&oid=" + url.QueryEscape(string(packOID))
	resp, err := n.send(ctx, http.MethodPost, url, "build idx "+string(packOID), nil,
		http.StatusOK, http.StatusNotFound)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		io.Copy(io.Discard, resp.Body)
		return nil, fmt.Errorf("%w: idx of %s on %s", model.ErrObjectNotFound, packOID, n.Addr)
	}
	return io.ReadAll(resp.Body)
}

func (n *NodeClient) idxURL(repo string, packOID model.OID) string {
	return n.Addr + "/internal/pack/idx?repo=" + url.QueryEscape(repo) + "&oid=" + url.QueryEscape(string(packOID))
}

// missing is the not-found answer for a pack: the sentinel the fallback
// paths and the gateway's miss handling look for.
func (n *NodeClient) missing(packOID model.OID) error {
	return fmt.Errorf("%w: pack %s on %s", model.ErrObjectNotFound, packOID, n.Addr)
}

func (n *NodeClient) GetPack(ctx context.Context, repo string, packOID model.OID) ([]byte, error) {
	resp, err := n.send(ctx, http.MethodGet, n.packURL(repo, packOID), "get "+string(packOID), nil,
		http.StatusOK, http.StatusNotFound)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		io.Copy(io.Discard, resp.Body)
		return nil, n.missing(packOID)
	}
	return io.ReadAll(resp.Body)
}

// OpenPack streams a pack GET: the node's response body is handed back
// unbuffered (disk → network → consumer), with Content-Length as size.
func (n *NodeClient) OpenPack(ctx context.Context, repo string, packOID model.OID) (io.ReadCloser, int64, error) {
	resp, err := n.send(ctx, http.MethodGet, n.packURL(repo, packOID), "get "+string(packOID), nil,
		http.StatusOK, http.StatusNotFound)
	if err != nil {
		return nil, 0, err
	}
	if resp.StatusCode == http.StatusNotFound {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return nil, 0, n.missing(packOID)
	}
	return resp.Body, resp.ContentLength, nil
}

// HeadPack probes a pack's size (Content-Length) without transferring it —
// the whole-pack memoize guard's size check.
func (n *NodeClient) HeadPack(ctx context.Context, repo string, packOID model.OID) (int64, error) {
	resp, err := n.send(ctx, http.MethodHead, n.packURL(repo, packOID), "head "+string(packOID), nil, http.StatusOK)
	if err != nil {
		return -1, err
	}
	defer resp.Body.Close()
	if resp.ContentLength < 0 {
		return -1, nil
	}
	return resp.ContentLength, nil
}

// VerifyPack streams the pack from the node and checks its trailer with a
// trailing hash window — full-content integrity at O(window) memory, the
// multi-GB replica-verify path (reconciler).
func (n *NodeClient) VerifyPack(ctx context.Context, repo string, packOID model.OID) error {
	rc, _, err := n.OpenPack(ctx, repo, packOID)
	if err != nil {
		return err
	}
	defer rc.Close()
	_, sum, ok, err := SpoolVerifiedCopy(io.Discard, rc, algoOfPackOID(packOID))
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("storage %s pack %s: checksum mismatch", n.Addr, packOID)
	}
	if sum != string(packOID) {
		return fmt.Errorf("storage %s pack %s: checksum/oid mismatch (got %s)", n.Addr, packOID, sum)
	}
	return nil
}

func (n *NodeClient) DeletePack(ctx context.Context, repo string, packOID model.OID) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, n.packURL(repo, packOID), nil)
	if err != nil {
		return err
	}
	resp, err := n.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return nil // every status is fine: 404 tolerated, CAS re-ingest may have skipped the write
}

// --- the object endpoint ---

func (n *NodeClient) objectURL(repo string, packOID, oid model.OID, algo model.HashAlgo) string {
	return n.Addr + "/internal/object?repo=" + url.QueryEscape(repo) +
		"&pack=" + url.QueryEscape(string(packOID)) +
		"&oid=" + url.QueryEscape(string(oid)) +
		"&algo=" + algoQuery(algo)
}

func algoQuery(algo model.HashAlgo) string {
	if algo == model.SHA256 {
		return "sha256"
	}
	return "sha1"
}

// AlgoFromQuery parses the algo parameter of /internal/object (storenode side).
func AlgoFromQuery(v string) model.HashAlgo {
	if v == "sha256" {
		return model.SHA256
	}
	return model.SHA1
}

// GetObject extracts one object on the node via its local idx (docs/operations/performance.md
// P1-1): the response body is the object, X-Banyan-Type carries its type.
func (n *NodeClient) GetObject(ctx context.Context, repo string, packOID, oid model.OID, algo model.HashAlgo) (model.ObjectType, []byte, error) {
	op := fmt.Sprintf("object %s/%s", packOID, oid)
	resp, err := n.send(ctx, http.MethodGet, n.objectURL(repo, packOID, oid, algo), op, nil, http.StatusOK)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", nil, err
	}
	return model.ObjectType(resp.Header.Get("X-Banyan-Type")), data, nil
}
