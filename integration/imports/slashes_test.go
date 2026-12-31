// slashes_test.go — T275 (docs/operations/testing.md): a remote whose
// branches carry slashes — most remotes — imports whole. The import lands
// every ref through the system ref write, which used to refuse a branch
// name with a slash at the root while the git wire took them.
package imports

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
)

func TestImportLandsSlashedBranches(t *testing.T) {
	support.NeedGit(t)
	src, _, _ := support.NewServerPlane(t)
	root := t.TempDir()
	support.Git(t, root, "init", "-q", "-b", "main", ".")
	support.Write(t, root+"/readme.md", "slashed\n")
	support.Git(t, root, "add", "-A")
	support.Git(t, root, "commit", "-qm", "c1")
	support.Git(t, root, "push", "-q", src.RepoURL("t275-src"), "main")
	support.Git(t, root, "checkout", "-q", "-b", "feature/x")
	support.Write(t, root+"/feature.txt", "feature\n")
	support.Git(t, root, "add", "-A")
	support.Git(t, root, "commit", "-qm", "feature work")
	support.Git(t, root, "tag", "release/v2")
	support.Git(t, root, "push", "-q", src.RepoURL("t275-src"), "feature/x", "release/v2")

	dst, _ := newAuthImportServer(t)
	code, body := callImport(t, dst, "alice", "a", map[string]any{"url": src.RepoURL("t275-src"), "name": "t275"})
	require.Equal(t, http.StatusOK, code, fmt.Sprint(body))
	assert.Equal(t, "main", body["defaultBranch"])
	assert.InDelta(t, body["refs"], float64(3), 0, "main, feature/x and the tag: %v", body)

	// It clones back as git left it: the branch at its own commit, the tag
	// on it.
	out := support.CloneRepo(t, dst, strings.Replace(dst.RepoURL("t275"), "http://", "http://alice:a@", 1))
	assert.Equal(t, "slashed\n", support.ReadFile(t, out+"/readme.md"))
	assert.Equal(t, "feature work", strings.TrimSpace(support.Git(t, out, "log", "-1", "--format=%s", "origin/feature/x")))
	assert.Equal(t, "release/v2", strings.TrimSpace(support.Git(t, out, "tag", "-l")))
}
