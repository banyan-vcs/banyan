package storage

import (
	"bytes"
	"context"
	"encoding/json"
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
	if reason = bytes.TrimSpace(reason); len(reason) > 0 {
		return nil, fmt.Errorf("storage %s %s: status %d: %s", n.Addr, op, resp.StatusCode, reason)
	}
	return nil, fmt.Errorf("storage %s %s: status %d", n.Addr, op, resp.StatusCode)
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
	return n.put(ctx, repo, packOID, bytes.NewReader(packBytes), 0, idxBytes)
}

// PutPackStream streams the pack body from open() (one pass, no buffering)
// with ContentLength set so the node can size-check the landing file.
func (n *NodeClient) PutPackStream(ctx context.Context, repo string, packOID model.OID, size int64, open func() (io.ReadCloser, error), idxBytes []byte) error {
	src, err := open()
	if err != nil {
		return err
	}
	defer src.Close()
	return n.put(ctx, repo, packOID, src, size, idxBytes)
}

// put lands one pack body on the node. A size above zero is declared as
// Content-Length — the number the node checks its landing file against; a
// reader that knows its own length declares it for itself.
func (n *NodeClient) put(ctx context.Context, repo string, packOID model.OID, body io.Reader, size int64, idxBytes []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, n.packURL(repo, packOID), body)
	if err != nil {
		return err
	}
	if size > 0 {
		req.ContentLength = size
	}
	if h := meta.EncodeIdxHeader(idxBytes); h != "" {
		req.Header.Set("X-Banyan-Idx", h)
	}
	resp, err := n.checked(req, "put "+string(packOID), http.StatusOK)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return nil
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
