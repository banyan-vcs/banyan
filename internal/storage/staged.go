package storage

import (
	"context"
	"errors"
	"sync"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// A StagedPack is a received pack placed on storage and readable by every
// request, but not yet one of the repository's: repack, replication and
// trimming do not see it until Commit. receive-pack stages the pack before
// the policy gates — hooks and platform checks read the new objects through
// requests of their own — commits it before the first ref lands, and drops
// it when none does. This is git's quarantine
// (docs/storage/distribution.md §5): a declined push leaves no bytes.
//
// What was received may have been cut into chunks (placeSpool). They are
// staged, committed and dropped together: the chunks are the pack.
type StagedPack struct {
	svc     *ObjectService
	repo    string
	key     string
	packOID model.OID // the received pack's checksum; a cut pack's chunks are named after it
	parts   []stagedPart
	cut     bool  // the parts are the chunks of a pack too large to store whole
	size    int64 // what was received

	mu sync.Mutex
}

// stagedPart is one placed pack of a staged push: the whole pack, or one of
// the chunks of a cut one.
type stagedPart struct {
	packOID model.OID
	objects []model.OID
	holders []string
	copies  []byte // a chunk's copy record, kept for the group registration at commit
	live    bool   // committed — or registered outright by a refs service from before staging
	gone    bool   // dropped, or owning no object row
}

// StagePackFile is IngestPackFile up to the registration: the spooled pack
// is placed on its holders — each writing its own idx (placeSpool) — and
// staged in the registry instead of becoming the repository's. What the
// placement costs is the same; what changes is that the bytes can still be
// taken back.
func (s *ObjectService) StagePackFile(ctx context.Context, repo, path string, size int64) (*StagedPack, error) {
	p, err := s.placeSpool(ctx, repo, path, size)
	if err != nil {
		return nil, err
	}
	sp := &StagedPack{svc: s, repo: repo, key: p.key, packOID: p.packOID, cut: p.cut, size: size}
	if p.empty {
		return sp, nil // nothing to place or register
	}
	sp.parts = make([]stagedPart, len(p.parts))
	for i, part := range p.parts {
		sp.parts[i] = stagedPart{packOID: part.packOID, objects: part.objects, holders: part.holders, copies: part.copies}
		staged, serr := s.Meta.StagePack(ctx, repo, part.packOID, part.objects, part.holders)
		if serr != nil {
			// The parts staged so far are taken back here. This one is on
			// the nodes with nothing vouching for it: the sweep collects it
			// (docs/storage/ha.md §8.7).
			for j := 0; j < i; j++ {
				_ = sp.dropPart(ctx, &sp.parts[j])
			}
			return nil, serr
		}
		if !staged {
			// Registered outright, by a refs from before staging: one of
			// the repository's from now on, whole-pack hits included.
			sp.parts[i].live = true
			s.packs.recordOrder(repo, part.packOID, part.objects)
		}
	}
	// A staged pack is readable by object and never served whole: no clone
	// may pick a pack a declined push is about to take back.
	mIngestPacks.With().Inc()
	mIngestBytes.With().Add(size)
	return sp, nil
}

// OID is the received pack's checksum.
func (p *StagedPack) OID() model.OID { return p.packOID }

// Live reports whether every part is settled — one of the repository's, or
// dropped.
func (p *StagedPack) Live() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.parts {
		if !p.parts[i].live && !p.parts[i].gone {
			return false
		}
	}
	return true
}

// PendingBytes is the size of what was received while it is staged and not
// yet one of the repository's: bytes on storage that RepoBytes does not
// count. Zero once the pack is the repository's, for a pack with nothing
// to place, and for nil — a push with no pack.
func (p *StagedPack) PendingBytes() int64 {
	if p == nil || p.Live() {
		return 0
	}
	return p.size
}

// Commit makes the pack one of the repository's, before a ref names any of
// its objects. Calling it again is nothing. A part that owns no object row
// afterwards — the repository already had all of them — is dropped instead
// of kept: it would be bytes without a purpose. A part whose staging was
// already taken back answers ErrPackNotFound, and the ref that needed it
// must not land.
func (p *StagedPack) Commit(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i := range p.parts {
		part := &p.parts[i]
		if part.live || part.gone {
			continue
		}
		owned, err := p.svc.Meta.CommitPack(ctx, p.repo, part.packOID, part.objects)
		if err != nil {
			return err
		}
		if !owned {
			if derr := p.dropPart(ctx, part); derr != nil {
				return derr
			}
			continue
		}
		part.live = true
		// packOrder feeds ExactPackHit from now on; the decoded-pack cache
		// stays cold, as IngestPackFile keeps it.
		p.svc.packs.recordOrder(p.repo, part.packOID, part.objects)
		if p.cut {
			p.svc.recordGroup(ctx, p.repo, part.packOID, p.packOID, i, part.copies)
		}
	}
	return nil
}

// Drop takes the pack back: its registration first, so that nothing
// locates it, then its files. A file a node does not remove is an
// unregistered orphan by then, and the sweep collects it. A part that was
// committed stays — a ref may name it. The parts are all dropped before
// the first failure is answered.
func (p *StagedPack) Drop(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var first error
	for i := range p.parts {
		if err := p.dropPart(ctx, &p.parts[i]); err != nil && first == nil {
			// The registry still stages it: the sweep's stale-staging pass
			// collects it (docs/storage/ha.md §8.7).
			first = err
		}
	}
	return first
}

// dropPart is Drop for one part that is not settled; a settled one is left
// as it is. The caller holds the lock.
func (p *StagedPack) dropPart(ctx context.Context, part *stagedPart) error {
	if part.live || part.gone {
		return nil
	}
	if err := p.svc.Meta.DropStagedPack(ctx, p.repo, part.packOID); err != nil {
		if !errors.Is(err, meta.ErrPackNotStaged) {
			return err
		}
		// Committed by another holder of these bytes: it stays.
		part.live = true
		return nil
	}
	part.gone = true
	p.svc.packs.forgetSize(p.repo, part.packOID)
	p.svc.packs.forgetDecoded(p.repo, part.packOID)
	p.svc.locs.invalidate(p.repo)
	p.svc.Backend.DeletePack(ctx, p.key, part.packOID, part.holders)
	return nil
}
