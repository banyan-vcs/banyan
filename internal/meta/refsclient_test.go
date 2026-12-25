package meta

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/clusterauth"
	"github.com/banyan-vcs/banyan/internal/model"
)

// The refs client carries the cluster token on both of its surfaces — the
// meta RPC and the health view (docs/storage/ha.md §9) — and a bare
// refusal, one without an error envelope, comes back as the status it was.
func TestRefsClientCarriesTheToken(t *testing.T) {
	mux := http.NewServeMux()
	MountRPC(mux, NewMemoryMetaStore())
	mux.HandleFunc("/internal/health/nodes", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"nodes":[]}`))
	})
	hs := httptest.NewServer(clusterauth.Token("cluster-secret").Guard(mux))
	t.Cleanup(hs.Close)

	bare := &RemoteMeta{Refs: NewRefsClient(hs.URL)}
	_, err := bare.ListRepos(t.Context())
	require.Error(t, err)
	assert.True(t, answered(err, http.StatusUnauthorized), "a bare refusal crosses as its status: %v", err)
	_, err = bare.Refs.HealthyNodes(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "status 401")

	// Set after the client was built, the way the gateway role sets it.
	bare.Refs.Token = "cluster-secret"
	repos, err := bare.ListRepos(t.Context())
	require.NoError(t, err)
	assert.Empty(t, repos)
	nodes, err := bare.Refs.HealthyNodes(t.Context())
	require.NoError(t, err)
	assert.Empty(t, nodes)
}

// A gateway upgrades before the refs service does (docs/storage/ha.md §9),
// so the tips listing meets a refs that has never heard of its endpoint.
// The bare 404 of an earlier release sends the client the long way — name
// every timeline, then read each one — and the answer is the same one. Any
// other failure stays a failure.
func TestTimelineTipsFallBackToAnOlderRefs(t *testing.T) {
	back := NewMemoryMetaStore()
	ctx := t.Context()
	require.NoError(t, back.CreateRepo(ctx, "r", model.SHA1))
	root := model.Timeline{Repo: "r", Anchor: model.RootAnchor, Name: "main"}
	require.NoError(t, back.EnsureTimeline(ctx, root, "h1", ""))
	sub := model.Timeline{Repo: "r", Anchor: "/lib", Name: "main"}
	require.NoError(t, back.EnsureTimeline(ctx, sub, "s1", "h1"))
	want := []model.TimelineTip{
		{Timeline: root, Head: "h1"},
		{Timeline: sub, Head: "s1", Base: "h1"},
	}

	full := http.NewServeMux()
	MountRPC(full, back)
	for name, limited := range map[string]bool{"this release": false, "earlier release": true} {
		var calls sync.Map // path → times asked
		inner := full
		if limited {
			inner = http.NewServeMux() // the two endpoints an earlier release had
			inner.Handle(epListAllTimelines.path, full)
			inner.Handle(epTimeline.path, full)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n, _ := calls.LoadOrStore(r.URL.Path, new(atomic.Int32))
			n.(*atomic.Int32).Add(1)
			inner.ServeHTTP(w, r)
		}))
		m := &RemoteMeta{Refs: NewRefsClient(srv.URL)}
		tips, err := m.ListTimelineTips(ctx, "r")
		require.NoError(t, err, name)
		assert.ElementsMatch(t, want, tips, name)
		asked := func(path string) int {
			if n, ok := calls.Load(path); ok {
				return int(n.(*atomic.Int32).Load())
			}
			return 0
		}
		if limited {
			assert.Equal(t, 1, asked(epListAllTimelines.path), "one listing")
			assert.Equal(t, 2, asked(epTimeline.path), "one read per timeline")
		} else {
			assert.Equal(t, 1, asked(epListTimelineTips.path), "one call answers every tip")
			assert.Zero(t, asked(epListAllTimelines.path))
			assert.Zero(t, asked(epTimeline.path))
		}
		srv.Close()
	}

	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer broken.Close()
	if _, err := (&RemoteMeta{Refs: NewRefsClient(broken.URL)}).ListTimelineTips(ctx, "r"); err == nil {
		t.Fatal("a failed listing must stay a failure, not read the long way")
	}
}

// A gateway upgrades before the refs service does here too: the block
// group is recorded by an endpoint that release does not have. Its bare
// 404 costs the pack its group — the chunks stay packs of their own — and
// the caller goes on. A pack the registry does not know is still an error.
func TestPackGroupOnAnOlderRefs(t *testing.T) {
	ctx := t.Context()
	// Each case gets a registry of its own: what an earlier case recorded
	// must not be read as this one's doing.
	fresh := func() *MemoryMetaStore {
		back := NewMemoryMetaStore()
		require.NoError(t, back.CreateRepo(ctx, "r", model.SHA1))
		require.NoError(t, back.PutPack(ctx, "r", "c1", []model.OID{"a1"}, []string{"n1"}))
		return back
	}
	for _, c := range []struct {
		name  string
		older bool
	}{{"this release", false}, {"earlier release", true}} {
		back := fresh()
		full := http.NewServeMux()
		MountRPC(full, back)
		mux := full
		if c.older {
			mux = http.NewServeMux() // a release without the group endpoint
			mux.Handle(epListPacks.path, full)
		}
		srv := httptest.NewServer(mux)
		m := &RemoteMeta{Refs: NewRefsClient(srv.URL)}
		copies := []byte{3, 0, 42, 7}
		require.NoError(t, m.SetPackGroup(ctx, "r", "c1", "g1", 0, copies), c.name)
		packs, err := back.ListPacks(ctx, "r")
		require.NoError(t, err)
		require.Len(t, packs, 1)
		// The group reads back as it was written, with its copy record; a
		// refs that never heard of groups knows none.
		chunks, err := m.PackGroup(ctx, "r", "g1")
		require.NoError(t, err, c.name)
		want := model.OID("g1")
		if c.older {
			want = "" // nothing recorded it; the push is not the worse for it
			require.Empty(t, chunks, c.name)
		} else {
			require.Len(t, chunks, 1, c.name)
			require.Equal(t, copies, chunks[0].Copies, c.name)
			require.Equal(t, []string{"n1"}, chunks[0].Nodes, c.name)
		}
		require.Equal(t, want, packs[0].GroupOID, c.name)
		srv.Close()
	}

	back := fresh()
	full := http.NewServeMux()
	MountRPC(full, back)
	srv := httptest.NewServer(full)
	defer srv.Close()
	m := &RemoteMeta{Refs: NewRefsClient(srv.URL)}
	if err := m.SetPackGroup(ctx, "r", "pX", "g1", 0, nil); !errors.Is(err, ErrPackNotFound) {
		t.Fatalf("a missing pack across the wire = %v, want ErrPackNotFound", err)
	}
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer broken.Close()
	if err := (&RemoteMeta{Refs: NewRefsClient(broken.URL)}).SetPackGroup(ctx, "r", "c1", "g1", 0, nil); err == nil {
		t.Fatal("a failed write must stay a failure")
	}
	if _, err := (&RemoteMeta{Refs: NewRefsClient(broken.URL)}).PackGroup(ctx, "r", "g1"); err == nil {
		t.Fatal("a failed read must stay a failure")
	}
}
