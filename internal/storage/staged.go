package storage

import (
	"context"
	"errors"
	"io"
	"os"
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
type StagedPack struct {
	svc     *ObjectService
	repo    string
	key     string
	packOID model.OID
	objects []model.OID
	holders []string
	size    int64

	mu   sync.Mutex
	live bool // committed — or registered outright by a refs service from before staging
	gone bool // dropped, or a pack with nothing in it
}

// StagePackFile is IngestPackFile up to the registration: the spooled pack
// is scanned once, placed on its holders, and staged in the registry
// instead of becoming the repository's. What the scan and the placement
// cost is the same; what changes is that the bytes can still be taken back.
func (s *ObjectService) StagePackFile(ctx context.Context, repo, path string, size int64) (*StagedPack, error) {
	scan, err := s.scanSpool(path, size)
	if err != nil {
		return nil, err
	}
	p := &StagedPack{svc: s, repo: repo, packOID: scan.packOID, size: size}
	if scan.empty {
		p.gone = true // nothing to place or register
		return p, nil
	}
	key, err := s.storeKey(ctx, repo)
	if err != nil {
		return nil, err
	}
	p.key = key
	open := func() (io.ReadCloser, error) { return os.Open(path) }
	confirmed, err := s.Backend.PutPackStream(ctx, key, scan.packOID, size, open, scan.idxBytes)
	if err != nil {
		return nil, err
	}
	s.packs.rememberSize(repo, scan.packOID, size)
	staged, err := s.Meta.StagePack(ctx, repo, scan.packOID, scan.order, confirmed)
	if err != nil {
		// The bytes are on the nodes and nothing vouches for them: the
		// sweep collects them (docs/storage/ha.md §8.7).
		s.packs.forgetSize(repo, scan.packOID)
		return nil, err
	}
	p.objects, p.holders = scan.order, confirmed
	p.live = !staged
	if p.live {
		// Registered outright, by a refs from before staging: one of the
		// repository's from now on, whole-pack hits included.
		s.packs.recordOrder(repo, scan.packOID, scan.order)
	}
	// A staged pack is readable by object and never served whole: no clone
	// may pick a pack a declined push is about to take back.
	mIngestPacks.With().Inc()
	mIngestBytes.With().Add(size)
	return p, nil
}

// OID is the pack's checksum.
func (p *StagedPack) OID() model.OID { return p.packOID }

// Live reports whether the pack is one of the repository's — committed, or
// nothing to settle.
func (p *StagedPack) Live() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.live || p.gone
}

// PendingBytes is the pack's size while it is staged and not yet one of the
// repository's: bytes on storage that RepoBytes does not count. Zero once
// the pack is the repository's, for a pack with nothing to place, and for
// nil — a push with no pack.
func (p *StagedPack) PendingBytes() int64 {
	if p == nil || p.Live() {
		return 0
	}
	return p.size
}

// Commit makes the pack one of the repository's, before a ref names any of
// its objects. Calling it again is nothing. A pack that owns no object row
// afterwards — the repository already had all of them — is dropped instead
// of kept: it would be bytes without a purpose. A pack whose staging was
// already taken back answers ErrPackNotFound, and the ref that needed it
// must not land.
func (p *StagedPack) Commit(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.live || p.gone {
		return nil
	}
	owned, err := p.svc.Meta.CommitPack(ctx, p.repo, p.packOID, p.objects)
	if err != nil {
		return err
	}
	if owned {
		p.live = true
		// packOrder feeds ExactPackHit from now on; the decoded-pack cache
		// stays cold, as IngestPackFile keeps it.
		p.svc.packs.recordOrder(p.repo, p.packOID, p.objects)
		return nil
	}
	return p.drop(ctx)
}

// Drop takes the pack back: its registration first, so that nothing
// locates it, then its files. A file a node does not remove is an
// unregistered orphan by then, and the sweep collects it. A pack that was
// committed stays — a ref may name it.
func (p *StagedPack) Drop(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.live || p.gone {
		return nil
	}
	return p.drop(ctx)
}

// drop is Drop without the state check. The caller holds the lock.
func (p *StagedPack) drop(ctx context.Context) error {
	if err := p.svc.Meta.DropStagedPack(ctx, p.repo, p.packOID); err != nil {
		if !errors.Is(err, meta.ErrPackNotStaged) {
			return err
		}
		// Committed by another holder of these bytes: it stays.
		p.live = true
		return nil
	}
	p.gone = true
	p.svc.packs.forgetSize(p.repo, p.packOID)
	p.svc.packs.forgetDecoded(p.repo, p.packOID)
	p.svc.locs.invalidate(p.repo)
	p.svc.Backend.DeletePack(ctx, p.key, p.packOID, p.holders)
	return nil
}
