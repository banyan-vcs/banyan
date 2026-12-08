package kit

import (
	"bytes"
	"context"
	"regexp"
	"strconv"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/banyan-vcs/banyan/internal/model"
)

// containsLFSPointer reports whether any blob in the tree (recursively) is
// an LFS pointer — the GetArchive gate for include_lfs_blobs: the flag is
// a no-op for pointer-free trees (what GitLab's unconditional default
// sends) and would alter bytes otherwise.
func (s *Base) ContainsLFSPointer(ctx context.Context, repo string, treeOID model.OID) (bool, error) {
	lookup := s.Objects.Lookup(repo)
	var walk func(model.OID) (bool, error)
	walk = func(oid model.OID) (bool, error) {
		t, err := lookup.Tree(oid)
		if err != nil {
			return false, status.Errorf(codes.NotFound, "gitaly: tree %s not found", oid)
		}
		for _, e := range t.Entries {
			if e.IsDir {
				hit, err := walk(e.Target)
				if err != nil || hit {
					return hit, err
				}
				continue
			}
			if e.Mode == "160000" {
				continue // gitlink, not a blob
			}
			if _, raw, err := s.Objects.Raw(ctx, repo, e.Target); err == nil &&
				len(raw) <= LFSPointerMaxSize {
				if _, _, ok := ParseLFSPointer(raw); ok {
					return true, nil
				}
			}
		}
		return false, nil
	}
	return walk(treeOID)
}

const LFSPointerMaxSize = 200

// parseLFSPointer mirrors gitaly's git.IsLFSPointer: spec-version prefix plus
// multiline oid/size lines; fileOid is the bare hex digest (no "sha256:").
func ParseLFSPointer(b []byte) (fileOid []byte, fileSize int64, ok bool) {
	if !bytes.HasPrefix(b, []byte("version https://git-lfs.github.com/spec")) {
		return nil, 0, false
	}
	oid := lfsOIDRe.FindSubmatch(b)
	if len(oid) != 2 {
		return nil, 0, false
	}
	sz := lfsSizeRe.FindSubmatch(b)
	if len(sz) != 2 {
		return nil, 0, false
	}
	n, err := strconv.ParseInt(string(sz[1]), 10, 64)
	if err != nil {
		return nil, 0, false
	}
	out := make([]byte, len(oid[1]))
	copy(out, oid[1])
	return out, n, true
}

var (
	lfsOIDRe  = regexp.MustCompile(`(?m)^oid sha256:([0-9a-f]{64})$`)
	lfsSizeRe = regexp.MustCompile(`(?m)^size ([0-9]+)$`)
)
