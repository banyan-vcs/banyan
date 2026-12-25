package storage

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/banyan-vcs/banyan/internal/model"
)

// ShardBackend abstracts where pack bytes physically live (docs/storage/ha.md §2-3):
//
//   - all-in-one: this process's local disk (LocalBackend);
//   - gateway (cluster): the scattered storage fleet (ScatteredStore) —
//     random multi-replica placement, quorum-confirmed writes, holder
//     fallback reads.
//
// PutPack applies the placement policy and returns the CONFIRMED holder IDs —
// the exact set the caller must register in metadata. Registration is the
// fact: readers only ever trust the holder set recorded in MetaStore.
type ShardBackend interface {
	PutPack(ctx context.Context, repo string, packOID model.OID, packBytes, idxBytes []byte) ([]string, error)
	// PutPackStream persists a pack from a stream (the large-push ingest
	// path): open() hands each writer an independent reader of the same
	// bytes, so no copy of the pack ever sits in memory. size feeds
	// Content-Length on the wire.
	PutPackStream(ctx context.Context, repo string, packOID model.OID, size int64, open func() (io.ReadCloser, error), idxBytes []byte) ([]string, error)
	// PutPackIndexed persists a pack from a stream with no idx in hand:
	// each holder writes its own from the bytes it lands
	// (docs/storage/distribution.md §4.2 step 2) and the backend answers
	// one of them — nil when no holder did (a node from before idx
	// building), leaving the idx to the caller. The pack is on its holders
	// either way once this answers without an error.
	PutPackIndexed(ctx context.Context, repo string, packOID model.OID, size int64, open func() (io.ReadCloser, error)) (holders []string, idx []byte, err error)
	// PutPackIdx lands an idx the caller wrote on the given holders. A
	// holder that keeps no idx for it is logged and left as it is: the
	// pack reads whole from such a copy, as it always did.
	PutPackIdx(ctx context.Context, repo string, packOID model.OID, holders []string, idx []byte) error
	// PackIdx reads a pack's idx v2 from one of its holders — the entry
	// offsets of a stored chunk, which a clone that splices a block group
	// back together walks (docs/storage/distribution.md §4.2 step 3). The
	// pack must have been placed by a release that builds idx files.
	PackIdx(ctx context.Context, repo string, packOID model.OID, holders []string) ([]byte, error)
	// GetPack reads one pack, trying the given holders in order (docs/storage/ha.md §3:
	// any holder may serve — the OID trailer checksum proves integrity).
	GetPack(ctx context.Context, repo string, packOID model.OID, holders []string) ([]byte, error)
	// OpenPack streams one whole pack without buffering it (exact-pack
	// verbatim serve, docs/storage/storage.md §5): node disk → network → consumer in a small
	// window. The caller owns closing the reader; size is the byte length
	// when known (-1 otherwise).
	OpenPack(ctx context.Context, repo string, packOID model.OID, holders []string) (io.ReadCloser, int64, error)
	// PackSize reports a pack's byte size without transferring it (-1 when
	// unknown): the whole-pack memoize guard — big packs never ride the
	// decode-and-cache ladder.
	PackSize(ctx context.Context, repo string, packOID model.OID, holders []string) (int64, error)
	// CheapPack reports whole-pack bytes available WITHOUT a network round
	// trip — a gateway disk-cache hit (docs/operations/performance.md P2-1). Object reads prefer
	// this path: one decode memoizes the whole pack in memory, so a
	// restarted gateway's first clone stops paying per-object RPCs for
	// every pack it already holds on disk. (nil, false) keeps the
	// single-object path.
	CheapPack(ctx context.Context, repo string, packOID model.OID, holders []string) ([]byte, bool)
	// GetObject extracts one object from a pack (docs/operations/performance.md P1-1): the holder
	// resolves it via its local idx without transferring or decoding the
	// whole pack — the wire carries one object, not megabytes. Errors fall
	// back to the whole-pack path at the caller.
	GetObject(ctx context.Context, repo string, packOID, oid model.OID, holders []string, algo model.HashAlgo) (model.ObjectType, []byte, error)
	// PrefersWholePack reports whether batched single-object reads should
	// escalate to one whole-pack fetch + decode + memoize. The cluster wire
	// answers true — every GetObject there is an RPC round trip, so a
	// closure walk of a pack the gateway already holds on disk (CheapPack)
	// pays one fetch instead of thousands. The local backend answers false:
	// extraction is a file read, and escalating would park the entire pack
	// in memory for what sparse reads need.
	PrefersWholePack() bool
	// DeletePack removes the pack from the given holders (repack old-shard
	// cleanup / replica trim). Missing files are tolerated.
	DeletePack(ctx context.Context, repo string, packOID model.OID, holders []string)
	// RenameRepo moves every pack between two storage keys (named
	// addressing only — hashed keys are immutable, docs/storage/storage.md §6). Idempotent:
	// a holder without the source answers OK. The registry flip happens at
	// the caller AFTER this succeeds.
	RenameRepo(ctx context.Context, from, to string) error
	// DeleteRepo removes every pack of one storage key (repository
	// deletion). Idempotent per node: a holder without the key answers OK;
	// the registry drop at the caller happens AFTER this succeeds.
	DeleteRepo(ctx context.Context, repo string) error
}

// putPackStreamFromBytes adapts an in-memory pack to the streaming interface
// (small packs: synthetics, repack output, tests).
func putPackStreamFromBytes(ctx context.Context, b ShardBackend, key string, packOID model.OID, packBytes, idxBytes []byte) ([]string, error) {
	open := func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(packBytes)), nil
	}
	return b.PutPackStream(ctx, key, packOID, int64(len(packBytes)), open, idxBytes)
}

// LocalBackend is the all-in-one shard backend: one local store, one node ID.
type LocalBackend struct {
	Local  *LocalShardStore
	NodeID string
}

func (b *LocalBackend) PutPack(_ context.Context, repo string, packOID model.OID, packBytes, idxBytes []byte) ([]string, error) {
	if err := b.Local.PutPack(repo, packOID, packBytes, idxBytes); err != nil {
		return nil, err
	}
	return []string{b.NodeID}, nil
}

// PutPackStream lands the pack with one streaming copy — the whole pack
// never materializes in memory (large-push ingest path).
func (b *LocalBackend) PutPackStream(_ context.Context, repo string, packOID model.OID, size int64, open func() (io.ReadCloser, error), idxBytes []byte) ([]string, error) {
	if err := b.Local.PutPackStream(repo, packOID, size, open, idxBytes); err != nil {
		return nil, err
	}
	return []string{b.NodeID}, nil
}

// PutPackIndexed: this process is the holder, so the idx is written here.
func (b *LocalBackend) PutPackIndexed(_ context.Context, repo string, packOID model.OID, size int64, open func() (io.ReadCloser, error)) ([]string, []byte, error) {
	if err := b.Local.PutPackStream(repo, packOID, size, open, nil); err != nil {
		return nil, nil, err
	}
	idx, err := b.Local.BuildIdx(repo, packOID)
	if err != nil {
		b.Local.DeletePack(repo, packOID)
		return nil, nil, err
	}
	return []string{b.NodeID}, idx, nil
}

func (b *LocalBackend) PutPackIdx(_ context.Context, repo string, packOID model.OID, _ []string, idx []byte) error {
	return landAtomic(b.Local.idxPath(repo, packOID), idx)
}

func (b *LocalBackend) PackIdx(_ context.Context, repo string, packOID model.OID, _ []string) ([]byte, error) {
	return b.Local.ReadIdx(repo, packOID)
}

func (b *LocalBackend) GetPack(_ context.Context, repo string, packOID model.OID, _ []string) ([]byte, error) {
	return b.Local.GetPackBytes(repo, packOID)
}

func (b *LocalBackend) OpenPack(_ context.Context, repo string, packOID model.OID, _ []string) (io.ReadCloser, int64, error) {
	return b.Local.OpenPack(repo, packOID)
}

func (b *LocalBackend) PackSize(_ context.Context, repo string, packOID model.OID, _ []string) (int64, error) {
	return b.Local.PackFileSize(repo, packOID)
}

// CheapPack is false for the local backend: packs live on this machine, but
// the single-object idx extraction (B2) is already network-free and cheaper
// for sparse reads — only a gateway benefits from steering into whole-pack
// decode + memoize.
func (b *LocalBackend) CheapPack(_ context.Context, _ string, _ model.OID, _ []string) ([]byte, bool) {
	return nil, false
}

func (b *LocalBackend) GetObject(_ context.Context, repo string, packOID, oid model.OID, _ []string, algo model.HashAlgo) (model.ObjectType, []byte, error) {
	return b.Local.GetObject(repo, packOID, oid, algo)
}

// PrefersWholePack is false: single-object idx extraction is already
// network-free here (see CheapPack), so escalation would only park the
// whole pack in memory.
func (b *LocalBackend) PrefersWholePack() bool { return false }

func (b *LocalBackend) DeletePack(_ context.Context, repo string, packOID model.OID, _ []string) {
	b.Local.DeletePack(repo, packOID)
}

func (b *LocalBackend) RenameRepo(_ context.Context, from, to string) error {
	return b.Local.RenameRepo(from, to)
}

func (b *LocalBackend) DeleteRepo(_ context.Context, repo string) error {
	return b.Local.DeleteRepo(repo)
}

// nodeClientFor adapts a holder address to a NodeClient (ScatteredStore and
// the reconciler both need this; the map lives with the cluster pieces).
func errNoHolder(packOID model.OID, holders []string) error {
	return fmt.Errorf("%w: pack %s on %v", model.ErrObjectNotFound, packOID, holders)
}
