package subtree

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// stackWith is the integration stack with the directory workflow switched
// on or off, and the meta store in hand.
func stackWith(t *testing.T, converge bool) (*support.Server, meta.MetaStore) {
	t.Helper()
	ms := meta.NewMemoryMetaStore()
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(support.TempDirQuiet(t)), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	mux := http.NewServeMux()
	gw := gitwire.NewServer(ms, objects, model.SHA1)
	gw.AdvertiseProjections = true
	gw.Convergence = converge
	gw.Register(mux)
	support.NewAPI(ms, objects).Register(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return &support.Server{Server: srv}, ms
}

// seedBranches seeds a repository with README.md, lib/a.txt and app/x.go.
func seedBranches(t *testing.T, s *support.Server, repo string) {
	t.Helper()
	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "README.md"), "readme-v1\n")
	support.Write(t, filepath.Join(src, "lib", "a.txt"), "a-v1\n")
	support.Write(t, filepath.Join(src, "app", "x.go"), "package app\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "seed")
	support.Git(t, src, "push", "-q", s.RepoURL(repo), "main")
}

// A branch the root does not have is the directory's own, and its first
// push in a subtree clone creates it (docs/design/subtree-parity.md §2).
// The push used to be refused — the view asked for the branch at the root
// and answered nothing — so a subtree could not grow a branch of its own.
// Nothing stands in the way of that first push: there was no content to
// roll back. The timeline's base is the default branch's root-local head
// at that moment. Two first pushes of one name race on the create, and the
// loser is told to fetch. Once the root grows a branch of the same name
// they are one branch: the directory's commits are in the root's view of it.
func TestASubtreesOwnBranchIsBornByAPush(t *testing.T) {
	support.NeedGit(t)
	for _, tc := range []struct {
		name     string
		converge bool
	}{{"adopt", false}, {"converge", true}} {
		t.Run(tc.name, func(t *testing.T) {
			s, ms := stackWith(t, tc.converge)
			ctx := context.Background()
			const repo = "born"
			seedBranches(t, s, repo)
			libURL := s.TreeURL(repo, "lib")
			lib := support.CloneRepo(t, s, libURL)
			rootMain := lsRemoteRef(t, s.RepoURL(repo), "refs/heads/main")

			support.Git(t, lib, "checkout", "-qb", "topic")
			support.AppendLine(t, filepath.Join(lib, "a.txt"), "born here\n")
			support.Git(t, lib, "commit", "-qam", "born in lib")
			out, err := support.GitTry(lib, "push", "-q", "origin", "topic")
			require.NoError(t, err, "the first push of a branch the root lacks must land:\n%s", out)
			assert.Equal(t, support.HeadOf(t, lib), lsRemoteRef(t, libURL, "refs/heads/topic"), "advertised at the directory")
			assert.NotContains(t, lsRemoteNames(t, s.RepoURL(repo)), "refs/heads/topic", "and not in the root")
			st, err := ms.Timeline(ctx, model.Timeline{Repo: repo, Anchor: "/lib", Name: "topic"})
			require.NoError(t, err)
			assert.Equal(t, model.OID(support.HeadOf(t, lib)), st.Head)
			assert.Equal(t, model.OID(rootMain), st.Base, "the base is the default branch's root-local head")

			// A fresh clone carries the branch with its content, and the next
			// push moves it like any other.
			fresh := support.CloneRepo(t, s, libURL)
			assert.Equal(t, "a-v1\nborn here\n", support.Git(t, fresh, "show", "origin/topic:a.txt"))
			support.Git(t, fresh, "checkout", "-q", "-b", "topic", "origin/topic")
			support.AppendLine(t, filepath.Join(fresh, "a.txt"), "and more\n")
			support.Git(t, fresh, "commit", "-qam", "more in lib")
			support.Git(t, fresh, "push", "-q", "origin", "topic")
			assert.Equal(t, support.HeadOf(t, fresh), lsRemoteRef(t, libURL, "refs/heads/topic"))

			// Another client that made a branch of the same name on its own
			// does not land over it.
			peer := support.CloneRepo(t, s, libURL)
			support.Git(t, peer, "checkout", "-qb", "topic", "origin/main")
			support.AppendLine(t, filepath.Join(peer, "a.txt"), "a peer's take\n")
			support.Git(t, peer, "commit", "-qam", "peer in lib")
			out, err = support.GitTry(peer, "push", "-q", "origin", "topic")
			require.Error(t, err, "a second branch of one name does not land:\n%s", out)
			assert.Contains(t, out, "non-fast-forward")
			assert.Equal(t, support.HeadOf(t, fresh), lsRemoteRef(t, libURL, "refs/heads/topic"), "the first one stands")

			// A branch with no history in common is born the same way.
			support.Git(t, peer, "checkout", "-q", "--orphan", "fresh")
			support.Git(t, peer, "commit", "-qm", "orphan in lib")
			out, err = support.GitTry(peer, "push", "-q", "origin", "fresh")
			require.NoError(t, err, "a branch with no history in common is born too:\n%s", out)
			assert.Equal(t, support.HeadOf(t, peer), lsRemoteRef(t, libURL, "refs/heads/fresh"))

			// The root grows a branch of that name: one branch from now on,
			// and the directory's commits show in the root's view of it.
			root := support.CloneRepo(t, s, s.RepoURL(repo))
			support.Git(t, root, "checkout", "-qb", "topic", "origin/main")
			support.Git(t, root, "push", "-q", "origin", "topic")
			support.Git(t, root, "fetch", "-q", "origin")
			assert.Equal(t, "a-v1\nborn here\nand more\n", support.Git(t, root, "show", "origin/topic:lib/a.txt"),
				"the directory's local segment weaves into the root's view of the branch")
		})
	}
}
