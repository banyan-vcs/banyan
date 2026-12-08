package kit

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/service"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// BundleHeaderV2 is the v2 bundle magic line.
const BundleHeaderV2 = "# v2 git bundle"

// repoChecksum is the show-ref --head XOR over the allowed ref set — the
// same value praefect's replica checksums compare (docs/integration/gitaly-compat.md).
func RepoChecksum(ctx context.Context, s *Base, name string) string {
	refs, err := s.AdvertisedRefs(ctx, name)
	if err != nil {
		return ""
	}
	// Fixed-width XOR: big.Int.Bytes() drops leading zero bytes and the
	// checksum loses a hex char whenever the XOR's first byte is 0 (1/256
	// by content — a lurking flake the fixed-width oracle caught).
	var acc [sha1.Size]byte
	for _, r := range refs {
		if !checksumRefsAllowed.MatchString(r.Name) {
			continue
		}
		h := sha1.Sum([]byte(string(r.Head) + " " + r.Name))
		for i := range acc {
			acc[i] ^= h[i]
		}
	}
	return hex.EncodeToString(acc[:])
}

// checksumRefsAllowed mirrors upstream's git-show-ref filter: only HEAD and
// the well-known ref namespaces feed the checksum.
var checksumRefsAllowed = regexp.MustCompile(`\AHEAD|(refs/(heads|tags|keep-around|merge-requests|environments|notes)/)`)

// bundleRefsOf lists refs/heads and refs/tags of the advertised view, sorted
// by ref name with a trailing HEAD line — the exact shape `git bundle create
// --all` writes and clones guess their default branch from.
func (s *Base) BundleRefsOf(ctx context.Context, repo string) ([]BundleRef, error) {
	refs, err := s.AdvertisedRefs(ctx, repo)
	if err != nil {
		return nil, err
	}
	var out []BundleRef
	var headOID model.OID
	for _, r := range refs {
		switch {
		case r.Name == "HEAD":
			headOID = r.Head
		case strings.HasPrefix(r.Name, "refs/heads/"), strings.HasPrefix(r.Name, "refs/tags/"):
			out = append(out, BundleRef{OID: r.Head, Ref: r.Name})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ref < out[j].Ref })
	if !headOID.IsZero() {
		out = append(out, BundleRef{OID: headOID, Ref: "HEAD"})
	}
	return out, nil
}

// writeBundle streams a complete v2 bundle for the given refs.
func (s *Base) WriteBundle(ctx context.Context, repo string, refs []BundleRef, w io.Writer) error {
	if len(refs) == 0 {
		return status.Error(codes.InvalidArgument, "gitaly: refusing to create empty bundle")
	}
	var b strings.Builder
	b.WriteString(BundleHeaderV2 + "\n")
	for _, r := range refs {
		b.WriteString(string(r.OID) + " " + r.Ref + "\n")
	}
	b.WriteString("\n")
	if _, err := io.WriteString(w, b.String()); err != nil {
		return err
	}
	order, err := s.BundleClosure(ctx, repo, refs)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	i := 0
	return storage.StreamEncodePack(w, s.Algo, len(order), func(int) (model.ObjectType, []byte, error) {
		oid := order[i]
		i++
		typ, raw, err := s.Objects.Raw(ctx, repo, oid)
		return typ, raw, err
	})
}

// ingestBundle validates and applies a bundle into an existing repository.
func (s *Base) IngestBundle(ctx context.Context, name string, data []byte, updateHead bool) error {
	refs, prerequisites, pack, err := ParseBundleHeader(data)
	if err != nil {
		return status.Error(codes.InvalidArgument, "gitaly: "+err.Error())
	}
	for _, pre := range prerequisites {
		if _, _, perr := s.Objects.Raw(ctx, name, pre); perr != nil {
			return status.Errorf(codes.FailedPrecondition,
				"gitaly: repository lacks prerequisite commit %s", pre)
		}
	}
	if len(pack) == 0 {
		return status.Error(codes.InvalidArgument, "gitaly: bundle carries no pack")
	}
	dir, err := os.MkdirTemp("", "banyan-bundle-*")
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	defer os.RemoveAll(dir)
	packPath := filepath.Join(dir, "bundle.pack")
	if err := os.WriteFile(packPath, pack, 0o644); err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	if _, err := s.Objects.IngestPackFile(ctx, name, packPath, int64(len(pack))); err != nil {
		return status.Errorf(codes.InvalidArgument, "gitaly: bundle pack rejected: %v", err)
	}
	for _, r := range refs {
		if r.Ref == "HEAD" {
			continue
		}
		if !strings.HasPrefix(r.Ref, "refs/") {
			continue
		}
		if err := s.Svc.UpdateRef(ctx, service.RefUpdate{Repo: name, Name: r.Ref, New: r.OID}); err != nil {
			return status.Errorf(codes.FailedPrecondition, "gitaly: %v", err)
		}
	}
	if updateHead {
		for _, r := range refs {
			if r.Ref == "HEAD" {
				// The HEAD line's object id is the tip; the default branch
				// name comes from the heads we just wrote that point there.
				tip := r.OID
				for _, h := range refs {
					if strings.HasPrefix(h.Ref, "refs/heads/") && h.OID == tip {
						if err := s.Meta.SetDefaultBranch(ctx, name, strings.TrimPrefix(h.Ref, "refs/heads/")); err != nil {
							return status.Error(codes.Internal, err.Error())
						}
						break
					}
				}
			}
		}
	}
	return nil
}

// parseBundleHeader splits a bundle into header refs, prerequisites and the
// pack payload offset.
func ParseBundleHeader(data []byte) (refs []BundleRef, prerequisites []model.OID, pack []byte, err error) {
	nl := bytes.IndexByte(data, '\n')
	if nl < 0 || string(data[:nl]) != BundleHeaderV2 {
		if bytes.HasPrefix(data, []byte("# v3 git bundle")) {
			return nil, nil, nil, fmt.Errorf("v3 bundles (capabilities/filters) are not supported")
		}
		return nil, nil, nil, fmt.Errorf("not a v2 git bundle")
	}
	rest := data[nl+1:]
	for {
		nl := bytes.IndexByte(rest, '\n')
		if nl < 0 {
			return nil, nil, nil, fmt.Errorf("bundle header missing blank line")
		}
		line := string(rest[:nl])
		rest = rest[nl+1:]
		if line == "" {
			return refs, prerequisites, rest, nil
		}
		if strings.HasPrefix(line, "-") {
			fields := strings.Fields(line[1:])
			if len(fields) > 0 {
				prerequisites = append(prerequisites, model.OID(fields[0]))
			}
			continue
		}
		fields := strings.SplitN(line, " ", 2)
		if len(fields) != 2 || !IsHexOID(fields[0]) {
			return nil, nil, nil, fmt.Errorf("malformed bundle ref line %q", line)
		}
		refs = append(refs, BundleRef{OID: model.OID(fields[0]), Ref: fields[1]})
	}
}

// walkCommitClosure visits every unique commit, tree, and non-gitlink blob
// reachable from heads in commit-time-descending, tree-DFS order. seen may
// be pre-seeded (e.g., with annotated tag objects). Returning false from
// visit stops the walk.
func (s *Base) walkCommitClosure(ctx context.Context, repo string, heads []model.OID, seen map[model.OID]bool, visit func(model.OID) bool) error {
	lookup := s.Objects.Lookup(repo)
	if seen == nil {
		seen = map[model.OID]bool{}
	}
	emit := func(oid model.OID) bool {
		if seen[oid] {
			return true
		}
		seen[oid] = true
		return visit(oid)
	}
	var walkTree func(tree model.OID) bool
	walkTree = func(tree model.OID) bool {
		if seen[tree] {
			return true
		}
		t, err := lookup.Tree(tree)
		if err != nil {
			return true
		}
		if !emit(tree) {
			return false
		}
		for _, e := range t.Entries {
			if e.IsDir {
				if !walkTree(e.Target) {
					return false
				}
				continue
			}
			if e.Mode != "160000" {
				if !emit(e.Target) {
					return false
				}
			}
		}
		return true
	}
	return s.WalkParents(ctx, repo, heads, &WalkFilter{}, func(oid model.OID, rec *CommitRecord) bool {
		if !emit(oid) {
			return false
		}
		return walkTree(rec.Tree)
	})
}

// copyClosure walks the tip's commit/tree/blob closure in the source
// repository and persists every object into the target repository.
func (s *Base) CopyClosure(ctx context.Context, source, target string, tip model.OID) error {
	var batch []service.PutObject
	if err := s.walkCommitClosure(ctx, source, []model.OID{tip}, nil, func(oid model.OID) bool {
		typ, raw, err := s.Objects.Raw(ctx, source, oid)
		if err != nil {
			return false
		}
		batch = append(batch, service.PutObject{OID: oid, Type: string(typ), Data: raw})
		return true
	}); err != nil {
		return err
	}
	if len(batch) == 0 {
		return nil
	}
	return s.Svc.PutObjects(ctx, target, batch)
}
