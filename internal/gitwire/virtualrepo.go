package gitwire

import (
	"fmt"
	"strings"

	"github.com/banyan-vcs/banyan/internal/model"
)

// VirtualRepo is the (virtual) repo location parsed from a repository path
// (docs/gateway/git-compat.md §1) — transport-neutral: the HTTP URL, the SSH
// exec payload and the gitaly RPC all resolve to it.
//
//	/r/demo                 → {Repo: demo, Sub: "/"}          root repo
//	/r/demo/tree/src/lib    → {Repo: demo, Sub: "/src/lib"}   subtree repo
//	/r/demo//src/lib        → same as above (server tolerates the legacy "//" form; note standard
//	                          git clients normalize "//" in URLs to "/",
//	                          so /tree/ is the canonical external form)
type VirtualRepo struct {
	Repo        string
	Sub         model.AnchorPath
	RepoDir     string     // repo segment of the request path (incl. subtree suffix), for endpoint matching
	GL          GLIdentity // GitLab push identity (gitaly bridge sets it); zero = not platform-mediated
	PushOptions []string   // negotiated -o push options (receive-pack wire), reported through the adapter
}

// ParseVirtualRepo parses a /r/... request path (without the endpoint suffix).
func ParseVirtualRepo(p string) (VirtualRepo, error) {
	if !strings.HasPrefix(p, "/r/") {
		return VirtualRepo{}, fmt.Errorf("not a repo path: %q", p)
	}
	rest := strings.TrimPrefix(p, "/r/")
	vr := VirtualRepo{}
	var subRaw string
	switch {
	case strings.Contains(rest, "//"):
		i := strings.Index(rest, "//")
		vr.Repo = strings.TrimSuffix(rest[:i], ".git")
		subRaw = "/" + rest[i+2:]
	case strings.Contains(rest, "/tree/"):
		i := strings.Index(rest, "/tree/")
		vr.Repo = strings.TrimSuffix(rest[:i], ".git")
		subRaw = "/" + strings.TrimPrefix(rest[i+len("/tree/"):], "/")
	default:
		vr.Repo = strings.TrimSuffix(rest, ".git")
		subRaw = "/"
	}
	vr.RepoDir = rest
	sub, err := model.ParseAnchorPath(subRaw)
	if err != nil {
		return VirtualRepo{}, err
	}
	vr.Sub = sub
	if vr.Repo == "" || strings.Contains(vr.Repo, "/") {
		return VirtualRepo{}, fmt.Errorf("bad repo name in %q", p)
	}
	return vr, nil
}
