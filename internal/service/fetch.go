package service

import (
	"context"

	"github.com/banyan-vcs/banyan/internal/gitdelta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// TreeService.Fetch: the thin client's one-shot materialization primitive
// (docs/client/cli.md §4.1, docs/gateway/service-api.md §3.3). Unlike git's have/want pack negotiation the
// client requests immutable content-addressed trees directly:
//
//   - no haveTree   → full recursive walk (clone);
//   - haveTree set  → tree-diff walk: only changed/new trees and blobs —
//     the download equals the difference of the two checkouts, independent
//     of history depth (pull);
//   - an unloadable haveTree silently degrades to a full walk (the old tree
//     may have fallen out of a rewritten view).
//
// Blobs ≤ inlineLimit travel inline; larger ones are listed in Pending for
// per-object GETs (resumable, cache-friendly).
const inlineLimit = 256 * 1024

// deltaMinBytes is the payload threshold at which a pull's changed blob is
// worth delta-encoding against the version the client provably holds (the
// haveTree diff saw the old entry) — git's serve-delta threshold in spirit;
// below it the v2 frame's zlib already carries the win (docs/operations/
// performance.md §9 C).
const deltaMinBytes = 64 << 10 // 64 KiB

type FetchRequest struct {
	Repo     string    `json:"repo"`
	Sub      string    `json:"sub,omitempty"`      // subtree view (clone URL /tree/<path>)
	Rev      string    `json:"rev,omitempty"`      // branch; "" = repo default
	HaveTree model.OID `json:"haveTree,omitempty"` // client's cached view tree (pull)
	Paths    []string  `json:"paths,omitempty"`    // sparse: top-level names to include
	Format   string    `json:"format,omitempty"`   // "bin": binary framing response (docs/gateway/service-api.md §3.3); "binz": v2 — zlib records + delta records
}

// DeltaRecord is one REF_DELTA-style downlink record: the changed blob's
// delta against a base the client provably holds. Only the v2 binary
// framing carries them; JSON/v1 consumers always get whole blobs.
type DeltaRecord struct {
	Base  model.OID `json:"base"`
	Size  int       `json:"size"`
	Delta []byte    `json:"delta"`
}

type FetchResult struct {
	Branch  string                 `json:"branch"`
	Head    model.OID              `json:"head"`
	Tree    model.OID              `json:"tree"` // the view's root tree (manifest anchor)
	Full    bool                   `json:"full"` // true when the diff degraded to a full walk
	Trees   map[string][]byte      `json:"trees"`
	Blobs   map[string][]byte      `json:"blobs"`
	Deltas  map[string]DeltaRecord `json:"deltas,omitempty"` // format "binz" only
	Pending []string               `json:"pending"`
}

func (s *Service) FetchTrees(ctx context.Context, req FetchRequest) (*FetchResult, error) {
	sub, err := parseSub(req.Sub)
	if err != nil {
		return nil, err
	}
	branch := req.Rev
	if branch == "" {
		if branch, err = s.defaultBranchOf(ctx, req.Repo); err != nil {
			return nil, err
		}
	}
	head, tree, _, err := s.viewHead(ctx, req.Repo, sub, branch)
	if err != nil {
		return nil, err
	}
	res := &FetchResult{
		Branch: branch,
		Head:   head,
		Tree:   tree,
		Trees:  map[string][]byte{},
		Blobs:  map[string][]byte{},
	}
	if req.Format == "binz" {
		res.Deltas = map[string]DeltaRecord{}
	}
	if tree.IsZero() {
		return res, nil // empty repo: nothing to materialize
	}

	sparse := map[string]bool{}
	for _, p := range req.Paths {
		sparse[p] = true
	}
	lookup := s.Objects.Lookup(req.Repo)
	needBlob := func(oid model.OID) {
		t, data, err := s.Objects.Raw(ctx, req.Repo, oid)
		if err != nil || t != model.BlobType {
			return // broken reference: skip, the walk stays best-effort
		}
		if len(data) <= inlineLimit {
			res.Blobs[string(oid)] = data
		} else {
			res.Pending = append(res.Pending, string(oid))
		}
	}
	emitTree := func(oid model.OID) bool {
		if _, done := res.Trees[string(oid)]; done {
			return true
		}
		t, raw, err := s.Objects.Raw(ctx, req.Repo, oid)
		if err != nil || t != model.TreeType {
			return false
		}
		res.Trees[string(oid)] = raw
		return true
	}

	// included: sparse filter at the view root's top level (docs/client/cli.md clone --sparse).
	included := func(name string, isDir bool) bool {
		if len(sparse) == 0 {
			return true
		}
		if !isDir {
			return true // root-level files always materialize (cone semantics)
		}
		return sparse[name]
	}

	var walk func(oid model.OID, topLevel bool)
	walk = func(oid model.OID, topLevel bool) {
		if !emitTree(oid) {
			return
		}
		t, err := lookup.Tree(oid)
		if err != nil {
			return
		}
		// Tree expansion is the batching point (docs/operations/performance.md P0-1): children
		// locate in one Meta round trip.
		children := make([]model.OID, 0, len(t.Entries))
		for _, e := range t.Entries {
			if !topLevel || included(e.Name, e.IsDir) {
				children = append(children, e.Target)
			}
		}
		s.Objects.Prefetch(ctx, req.Repo, children)
		for _, e := range t.Entries {
			if topLevel && !included(e.Name, e.IsDir) {
				continue
			}
			if e.IsDir {
				walk(e.Target, false)
			} else {
				needBlob(e.Target)
			}
		}
	}

	var diff func(oldOID, newOID model.OID, topLevel bool)
	diff = func(oldOID, newOID model.OID, topLevel bool) {
		if oldOID == newOID {
			return
		}
		if oldOID.IsZero() {
			walk(newOID, topLevel) // newly created subtree: full walk
			return
		}
		if !emitTree(newOID) {
			return
		}
		oldTree, oerr := lookup.Tree(oldOID)
		if oerr != nil {
			res.Full = true
			walk(newOID, topLevel) // old tree unreadable here: degrade to full
			return
		}
		newTree, nerr := lookup.Tree(newOID)
		if nerr != nil {
			return
		}
		oldEntries := map[string]model.TreeEntry{}
		for _, e := range oldTree.Entries {
			oldEntries[e.Name] = e
		}
		for _, e := range newTree.Entries {
			if topLevel && !included(e.Name, e.IsDir) {
				continue
			}
			old, had := oldEntries[e.Name]
			if e.IsDir {
				var oldSub model.OID
				if had && old.IsDir {
					oldSub = old.Target
				}
				diff(oldSub, e.Target, false)
				continue
			}
			if !had || old.Target != e.Target {
				// Changed (not merely new): the client provably holds the old
				// blob — answer big edits as a delta against it before falling
				// back to the whole blob (docs/operations/performance.md §9 C).
				if had && old.Target != e.Target && s.tryDelta(ctx, req, res, old.Target, e.Target) {
					continue
				}
				needBlob(e.Target)
			}
		}
	}

	if req.HaveTree.IsZero() {
		walk(tree, true)
	} else {
		diff(req.HaveTree, tree, true)
	}
	return res, nil
}

// tryDelta answers a changed blob as a REF_DELTA-style record against the
// version the client provably holds. Worth it only past deltaMinBytes (the
// v2 frame's zlib already carries smaller payloads) and only when the delta
// genuinely shrinks the transfer (≤ 3/4 of the whole, the thin-pack rule);
// every miss falls back to the inline/pending whole-blob path unchanged.
func (s *Service) tryDelta(ctx context.Context, req FetchRequest, res *FetchResult, baseOID, newOID model.OID) bool {
	if res.Deltas == nil {
		return false
	}
	t, fresh, err := s.Objects.Raw(ctx, req.Repo, newOID)
	if err != nil || t != model.BlobType || len(fresh) < deltaMinBytes {
		return false
	}
	_, old, err := s.Objects.Raw(ctx, req.Repo, baseOID)
	if err != nil {
		return false
	}
	d := gitdelta.Diff(old, fresh)
	if d == nil || len(d)*4 >= len(fresh)*3 {
		return false
	}
	res.Deltas[string(newOID)] = DeltaRecord{Base: baseOID, Size: len(fresh), Delta: d}
	return true
}
