// A view names only objects that are stored.
package protocol

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// refusingPacks refuses PutPack while switched on and leaves pushes alone:
// every synthesized object takes PutPack, a pushed pack takes PutPackStream.
// It is the shape of an outage the weaves meet before the clients do.
type refusingPacks struct {
	storage.ShardBackend
	on atomic.Bool
}

func (b *refusingPacks) PutPack(ctx context.Context, repo string, packOID model.OID, packBytes, idxBytes []byte) ([]string, error) {
	if b.on.Load() {
		return nil, errors.New("storage unavailable")
	}
	return b.ShardBackend.PutPack(ctx, repo, packOID, packBytes, idxBytes)
}

func refusingServer(t *testing.T, convergence bool) (*support.Server, *gitwire.Server, *refusingPacks) {
	t.Helper()
	ms := meta.NewMemoryMetaStore()
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(support.TempDirQuiet(t)), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	refuse := &refusingPacks{ShardBackend: objects.Backend}
	objects.Backend = refuse
	mux := http.NewServeMux()
	gw := gitwire.NewServer(ms, objects, model.SHA1)
	gw.AdvertiseProjections = true
	gw.Convergence = convergence
	gw.Register(mux)
	support.NewAPI(ms, objects).Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &support.Server{Server: srv}, gw, refuse
}

// The root view folds a directory's commit in as a synthesized commit. A
// weave that cannot store it used to answer with the tip anyway and cache
// it: the advertisement then named a commit that existed only in that
// process, and the cache kept every later read on it. The read now fails
// until the objects are stored, and folds the same sources again after.
func TestAWovenViewIsNotAdvertisedBeforeItsObjectsAreStored(t *testing.T) {
	support.NeedGit(t)
	s, gw, refuse := refusingServer(t, false)
	support.SeedRepo(t, s, "woven")
	ctx := context.Background()
	anchor := model.Timeline{Repo: "woven", Anchor: "/.woven/", Name: "main"}

	// Woven once, while the storage takes packs.
	sub := support.CloneRepo(t, s, s.TreeURL("woven", "lib/nested"))
	support.AppendLine(t, filepath.Join(sub, "SHARED.txt"), "first\n")
	support.Git(t, sub, "commit", "-qam", "woven: first")
	support.Git(t, sub, "push", "-q", "origin", "main")
	require.Eventually(t, func() bool {
		st, err := gw.Meta.Timeline(ctx, anchor)
		return err == nil && !st.Head.IsZero()
	}, 10*time.Second, 50*time.Millisecond, "the warm-up folds the first push")

	// A second change while the storage refuses: the push itself lands — a
	// directory's own commits are its view — and the root view has a fold
	// to make that cannot be stored.
	support.AppendLine(t, filepath.Join(sub, "SHARED.txt"), "second\n")
	support.Git(t, sub, "commit", "-qam", "woven: second")
	refuse.on.Store(true)
	support.Git(t, sub, "push", "-q", "origin", "main")
	woven, err := gw.Meta.Timeline(ctx, anchor)
	require.NoError(t, err)

	out, err := support.GitTry("", "ls-remote", s.RepoURL("woven"))
	require.Error(t, err, "ls-remote must fail rather than name an unstored tip:\n%s", out)
	assert.Contains(t, out, "remote error", out)
	st, err := gw.Meta.Timeline(ctx, anchor)
	require.NoError(t, err)
	assert.Equal(t, woven.Head, st.Head, "the woven anchor waits with the tip")

	// Stored, then advertised. No reset in between: the read that failed
	// left nothing behind for the next one to trip over.
	refuse.on.Store(false)
	assert.Contains(t, support.Git(t, "", "ls-remote", s.RepoURL("woven")), "refs/heads/main")
	fresh := support.CloneRepo(t, s, s.RepoURL("woven"))
	support.FsckClean(t, fresh)
	assert.Equal(t, "base\nfirst\nsecond\n", support.ReadFile(t, filepath.Join(fresh, "lib", "nested", "SHARED.txt")))
}

// A converged push synthesizes the commits it CASes onto the directory's
// timeline. The flush that persists them was the batch's own, after the CAS
// and with its error dropped: a storage that refused packs left the head on
// commits nobody could fetch. The push now fails there and the timeline
// keeps its head; once the storage takes packs again the same push lands.
//
// The divergent push goes over the wire by hand (rawPush, as T42 does): a
// real git client refuses to send a non-fast-forward it can see.
func TestAConvergedPushFailsWhileItsChainCannotBeStored(t *testing.T) {
	support.NeedGit(t)
	s, gw, refuse := refusingServer(t, true)
	support.SeedRepo(t, s, "conv")
	ctx := context.Background()
	local := model.Timeline{Repo: "conv", Anchor: "/lib/nested", Name: "main"}

	alice := support.CloneRepo(t, s, s.TreeURL("conv", "lib/nested"))
	bob := support.CloneRepo(t, s, s.TreeURL("conv", "lib/nested"))
	t0 := strings.TrimSpace(support.Git(t, bob, "rev-parse", "origin/main"))
	support.Write(t, filepath.Join(alice, "alice.txt"), "from alice\n")
	support.Git(t, alice, "add", "-A")
	support.Git(t, alice, "commit", "-qm", "conv: alice")
	support.Git(t, alice, "push", "-q", "origin", "main")
	support.Write(t, filepath.Join(bob, "bob.txt"), "from bob\n")
	support.Git(t, bob, "add", "-A")
	support.Git(t, bob, "commit", "-qm", "conv: bob")
	bHead := support.HeadOf(t, bob)
	uploadObjects(t, s, "conv", bob, bHead)
	st, err := gw.Meta.Timeline(ctx, local)
	require.NoError(t, err)
	afterAlice := st.Head

	// Bob's push diverges from the tip; the server replays it onto Alice's.
	refuse.on.Store(true)
	report := rawPush(t, s, s.TreeURL("conv", "lib/nested"), t0, bHead, "refs/heads/main")
	assert.Contains(t, report, "ng refs/heads/main", "a chain that cannot be stored must not be reported as landed:\n%s", report)
	assert.Contains(t, report, "persist", "the refusal names the reason:\n%s", report)
	st, err = gw.Meta.Timeline(ctx, local)
	require.NoError(t, err)
	assert.Equal(t, afterAlice, st.Head, "the timeline keeps its head")

	refuse.on.Store(false)
	report = rawPush(t, s, s.TreeURL("conv", "lib/nested"), t0, bHead, "refs/heads/main")
	assert.NotContains(t, report, "ng", "the same push lands once its chain can be stored:\n%s", report)
	fresh := support.CloneRepo(t, s, s.TreeURL("conv", "lib/nested"))
	support.FsckClean(t, fresh)
	assert.Equal(t, "from alice\n", support.ReadFile(t, filepath.Join(fresh, "alice.txt")))
	assert.Equal(t, "from bob\n", support.ReadFile(t, filepath.Join(fresh, "bob.txt")))
}
