package meta_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/refs"
)

// The meta RPC has two ends: the refs role serves every store method, and
// RemoteMeta mirrors each one for a gateway. The store-level batteries ran
// against every backend but never across that pair, so the two ends could
// agree only by convention — and an error the wire did not name came back as
// INTERNAL, unrecognizable to errors.Is at the caller. Here each battery runs
// over RemoteMeta against the real refs server, on every backend of the
// matrix (mysql and postgres included where their DSNs are set).
func TestWireMetaStoreConformance(t *testing.T) {
	for name, open := range meta.OpenersForTest() {
		for _, battery := range []struct {
			name string
			run  func(*testing.T, meta.MetaStore)
		}{
			{"store", meta.RunConformance},
			{"staged packs", meta.RunStagedPacks},
			{"branch rules", func(t *testing.T, m meta.MetaStore) { meta.RunBranchRules(t, m.(meta.BranchRuleStore)) }},
			{"repo hierarchy", meta.RunRepoHierarchy},
			{"rename fence", meta.RunRenameFence},
		} {
			t.Run(name+"/"+battery.name, func(t *testing.T) {
				store, done := open(t)
				defer done()
				srv := httptest.NewServer(refsMux(store))
				defer srv.Close()
				battery.run(t, &meta.RemoteMeta{Refs: meta.NewRefsClient(srv.URL)})
			})
		}
	}
}

// refsMux mounts the refs role the way banyand does, minus its listeners.
func refsMux(store meta.MetaStore) *http.ServeMux {
	mux := http.NewServeMux()
	refs.NewServer(store, refs.Options{}).Register(mux)
	return mux
}

// A repository without a blob is an answer, not a failure: the callers
// (custom hooks) read a miss as "none" and go on. The refs service words a
// miss as an error envelope; the one of an earlier release worded it as a
// plain 404. A gateway reads either as a miss, and any other failure stays
// a failure.
func TestRepoBlobMissIsAnAnswer(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"earlier release": func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "not found", http.StatusNotFound)
		},
		"envelope": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":"BLOB_NOT_FOUND","message":"not found"}}`))
		},
	} {
		srv := httptest.NewServer(h)
		m := &meta.RemoteMeta{Refs: meta.NewRefsClient(srv.URL)}
		if data, found, err := m.GetRepoBlob(t.Context(), "r", "k"); err != nil || found || data != nil {
			t.Errorf("%s: miss = %q, %v, %v; want nil, false, nil", name, data, found, err)
		}
		srv.Close()
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	m := &meta.RemoteMeta{Refs: meta.NewRefsClient(srv.URL)}
	if _, _, err := m.GetRepoBlob(t.Context(), "r", "k"); err == nil {
		t.Error("a failed read must stay a failure")
	}
}
