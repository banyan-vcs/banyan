package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/clusterauth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// The node client's timeout layering (docs/storage/ha.md §3): fixed budgets for the
// phases without progress signal (dial, response headers), ctx alone for
// body streaming. A global client Timeout used to kill multi-GB pack
// transfers at the 5-minute mark mid-body; these tests pin the new contract.

func TestNodeClientHeaderBudgetIsBounded(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond) // headers never arrive in time
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(slow.Close)

	restore := nodeResponseHeaderWait
	nodeResponseHeaderWait = 80 * time.Millisecond
	t.Cleanup(func() { nodeResponseHeaderWait = restore })

	n := NewNodeClient(slow.URL)
	start := time.Now()
	_, err := n.GetPack(t.Context(), "r", "0123456789012345678901234567890123456789")
	require.Error(t, err, "stalled headers must fail at the transport budget")
	assert.Less(t, time.Since(start), 400*time.Millisecond,
		"the failure must arrive at the header budget, not the old 5-minute Timeout")
}

func TestNodeClientBodyFollowsContextOnly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK) // headers fine, body stalls forever
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	n := NewNodeClient(srv.URL)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := n.GetPack(ctx, "r", "0123456789012345678901234567890123456789")
	require.Error(t, err, "a stalled body must fail when the caller's ctx gives up")
	assert.Less(t, time.Since(start), 2*time.Second,
		"body reads answer to the ctx, not to any whole-client timeout")
}

func TestNodeClientStillTransfersLongBodies(t *testing.T) {
	// A body longer than the OLD 5-minute budget would take too long to
	// prove here; the meaningful pin is that a slow-but-flowing body far
	// past the header budget streams to completion.
	payload := make([]byte, 4<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "4194304")
		for i := 0; i < len(payload); i += 64 << 10 {
			end := i + 64<<10
			if end > len(payload) {
				end = len(payload)
			}
			w.Write(payload[i:end])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			time.Sleep(5 * time.Millisecond)
		}
	}))
	t.Cleanup(srv.Close)

	n := NewNodeClient(srv.URL)
	got, err := n.GetPack(t.Context(), "r", model.OID("0123456789012345678901234567890123456789"))
	require.NoError(t, err)
	require.Len(t, got, len(payload),
		"a flowing body must stream to completion — progress, not elapsed time, is what counts")
}

// TestNodeClientCarriesTheToken (T221): the node's /internal/* surface
// answers the cluster token alone (docs/storage/ha.md §9), and the client
// carries it whichever method sends the request — set after the client is
// built, as the stores that build clients do.
func TestNodeClientCarriesTheToken(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/pack", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("PACK"))
	})
	mux.HandleFunc("/internal/keys", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"keys":[]}`))
	})
	srv := httptest.NewServer(clusterauth.Token("cluster-secret").Guard(mux))
	t.Cleanup(srv.Close)

	n := NewNodeClient(srv.URL)
	_, err := n.GetPack(t.Context(), "r", model.OID("0123456789012345678901234567890123456789"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "status 401", "refused at the surface")

	n.Token = "cluster-secret"
	raw, err := n.GetPack(t.Context(), "r", model.OID("0123456789012345678901234567890123456789"))
	require.NoError(t, err)
	assert.Equal(t, "PACK", string(raw))
	keys, err := n.ListKeys(t.Context())
	require.NoError(t, err)
	assert.Empty(t, keys)
}

// TestNodeClientSpeaksThroughOnePath (T225): every call rides one request
// path. The warehouse bodies are JSON the node decodes, the two PUT
// spellings arrive with the idx header and a declared length, and a status
// the call did not want comes back naming the call and what the node
// answered — the reason a bare 409 used to lose.
func TestNodeClientSpeaksThroughOnePath(t *testing.T) {
	const oid = model.OID("0123456789012345678901234567890123456789")
	var seen []string
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/pack/rename", func(w http.ResponseWriter, r *http.Request) {
		var body renameBody
		_ = json.NewDecoder(r.Body).Decode(&body)
		seen = append(seen, "rename "+body.From+"→"+body.To)
		http.Error(w, "rename alpha: target beta already exists", http.StatusConflict)
	})
	mux.HandleFunc("/internal/pack/clean-tmp", func(w http.ResponseWriter, r *http.Request) {
		var body cleanTmpBody
		_ = json.NewDecoder(r.Body).Decode(&body)
		seen = append(seen, fmt.Sprintf("clean %s after %ds", body.Repo, body.MinAgeSec))
		_, _ = w.Write([]byte(`{"removed":2,"bytes":4096}`))
	})
	mux.HandleFunc("/internal/pack", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		seen = append(seen, fmt.Sprintf("%s %s len=%d body=%q idx=%v",
			r.Method, r.URL.Query().Get("oid"), r.ContentLength, raw, r.Header.Get("X-Banyan-Idx")))
	})
	mux.HandleFunc("/internal/pack/list", func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, "list repo="+r.URL.Query().Get("repo"))
		_, _ = w.Write([]byte(`{"packs":[{"oid":"abc","mtime":7}]}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	n := NewNodeClient(srv.URL)

	// A refused rename: the node's reason travels with the status.
	err := n.RenameRepo(t.Context(), "alpha", "beta")
	require.Error(t, err)
	assert.Equal(t, "storage "+srv.URL+" rename alpha→beta: status 409: rename alpha: target beta already exists", err.Error())

	// The JSON endpoints: bodies the node decodes, answers the client decodes.
	removed, reclaimed, err := n.CleanTmp(t.Context(), "demo", 90*time.Second)
	require.NoError(t, err)
	assert.Equal(t, 2, removed)
	assert.Equal(t, int64(4096), reclaimed)
	packs, err := n.ListRepoPacks(t.Context(), "a/b c")
	require.NoError(t, err)
	assert.Equal(t, []NodePackEntry{{OID: "abc", ModUnix: 7}}, packs)
	assert.Equal(t, []string{"rename alpha→beta", "clean demo after 90s", "list repo=a/b c"}, seen)

	// The two PUT spellings land the same request: idx header, declared length.
	idx := []byte("idx-bytes")
	seen = nil
	require.NoError(t, n.PutPack(t.Context(), "r", oid, []byte("PACK"), idx))
	require.NoError(t, n.PutPackStream(t.Context(), "r", oid, 4, func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader([]byte("PACK"))), nil
	}, idx))
	want := fmt.Sprintf("PUT %s len=4 body=%q idx=%v", oid, "PACK", meta.EncodeIdxHeader(idx))
	assert.Equal(t, []string{want, want}, seen)
}

// TestTheIdxTakesTheHeaderOrTheBody (T231): the pack PUT carries its idx
// in the header while the idx fits there, and one request lands both. Past
// idxHeaderMax the header is left out and the idx follows as a body. A
// node that predates the idx endpoint answers 404 to the body; for it the
// pack is sent again with the header, the only transport it has.
func TestTheIdxTakesTheHeaderOrTheBody(t *testing.T) {
	const oid = model.OID("0123456789012345678901234567890123456789")
	var knowsIdx bool
	var seen []string
	mux := http.NewServeMux()
	mux.HandleFunc("/internal/pack", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		seen = append(seen, fmt.Sprintf("PUT %q idx=%d", raw, len(r.Header.Get("X-Banyan-Idx"))))
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/internal/pack/idx", func(w http.ResponseWriter, r *http.Request) {
		if !knowsIdx {
			http.NotFound(w, r) // a node that predates the endpoint
			return
		}
		raw, _ := io.ReadAll(r.Body)
		seen = append(seen, fmt.Sprintf("IDX %q", raw))
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	n := NewNodeClient(srv.URL)
	big := bytes.Repeat([]byte("i"), idxHeaderMax) // base64 grows it past the cap

	// An idx that fits rides the header: one request, both landed.
	small := bytes.Repeat([]byte("i"), 1024)
	require.NoError(t, n.PutPack(t.Context(), "r", oid, []byte("PACK"), small))
	assert.Equal(t, []string{fmt.Sprintf("PUT %q idx=%d", "PACK", len(meta.EncodeIdxHeader(small)))}, seen)

	// One that does not: the pack without it, then the idx as a body.
	seen, knowsIdx = nil, true
	require.NoError(t, n.PutPack(t.Context(), "r", oid, []byte("PACK"), big))
	assert.Equal(t, []string{`PUT "PACK" idx=0`, fmt.Sprintf("IDX %q", big)}, seen)

	// A node without the idx endpoint: the pack again, header and all.
	seen, knowsIdx = nil, false
	require.NoError(t, n.PutPackStream(t.Context(), "r", oid, 4, func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader([]byte("PACK"))), nil
	}, big))
	assert.Equal(t, []string{`PUT "PACK" idx=0`, fmt.Sprintf("PUT %q idx=%d", "PACK", len(meta.EncodeIdxHeader(big)))}, seen)
}
