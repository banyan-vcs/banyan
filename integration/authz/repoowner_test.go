// Goal: the first push that creates a repository names its author as the
// repository owner (docs/design/branch-protection.md §6), over smart HTTP
// and over SSH; a later push by somebody else does not take it over.
package authz

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/meta"
)

func repoOwner(t *testing.T, ms *meta.MemoryMetaStore, repo string) string {
	t.Helper()
	info, err := ms.GetRepo(context.Background(), repo)
	require.NoError(t, err)
	return info.Owner
}

func TestFirstPushRecordsTheOwner(t *testing.T) {
	support.NeedGit(t)
	s, _, ms := newAuthServerMeta(t)

	src := t.TempDir()
	support.Git(t, src, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(src, "README.md"), "born\n")
	support.Git(t, src, "add", "-A")
	support.Git(t, src, "commit", "-qm", "born")

	// Smart HTTP: bob's push creates the repository, bob owns it.
	support.Git(t, src, "push", "-q", credURL(s, "bob", "b", "/r/t161http.git"), "main")
	assert.Equal(t, "bob", repoOwner(t, ms, "t161http"))

	// Somebody else's later push is just a push.
	support.Git(t, src, "branch", "-q", "wip")
	support.Git(t, src, "push", "-q", credURL(s, "alice", "a", "/r/t161http.git"), "wip")
	assert.Equal(t, "bob", repoOwner(t, ms, "t161http"), "a later push took the repository over")

	// SSH: the same recording through the key-authenticated transport.
	needSSH(t)
	url, keyEnv, sshMeta := newSSHServerMeta(t)
	sshGit(t, keyEnv, "alice", src, "push", "-q", url("alice", "/r/t161ssh.git"), "wip")
	assert.Equal(t, "alice", repoOwner(t, sshMeta, "t161ssh"))
}
