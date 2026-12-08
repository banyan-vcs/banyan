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
