package storage

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"

	"github.com/go-git/go-git/v5/plumbing/format/packfile"

	"github.com/banyan-vcs/banyan/internal/model"
)

// A pack's idx from its bytes (docs/storage/distribution.md §4.2 step 2).
// The holders of a pack write the idx for the copy they land; the gateway
// reads one back and registers what it names. The same pass is the gateway's
// own fallback for a holder from before it built idx files.

// packIndex is what one pass over a pack file yields.
type packIndex struct {
	packOID  model.OID
	order    []model.OID // the objects, in the order the pass resolved them
	idxBytes []byte      // idx v2; nil when the pass could not index the pack
}

// indexPackFile makes the one pass over a pack file that writes its idx v2:
// every entry is inflated, its deltas resolved and its object hash taken,
// and the offsets and crcs the idx carries are collected on the way. The
// pass is the shape gate too (VerifyPackShape): a stream whose entries
// overshoot its header is refused here, before anything is registered on it.
func indexPackFile(path string, size int64, algo model.HashAlgo) (packIndex, error) {
	f, err := os.Open(path)
	if err != nil {
		return packIndex{}, err
	}
	defer f.Close()
	obs := &idxObserver{}
	parser, err := packfile.NewParser(packfile.NewScanner(f), obs)
	if err != nil {
		return packIndex{}, err
	}
	checksum, err := parser.Parse()
	if err != nil {
		return packIndex{}, fmt.Errorf("index pack: %w", err)
	}
	// One more sequential pass over the file — page-cache hot, inflate
	// only — because the Parser stops at the header's count and never sees
	// what follows the last entry.
	if serr := VerifyPackShapeStream(f, size); serr != nil {
		return packIndex{}, fmt.Errorf("index pack: %w", serr)
	}
	out := packIndex{packOID: model.OID(checksum.String()), order: obs.order}
	if len(obs.order) == 0 {
		return out, nil
	}
	if len(obs.offsets) != len(obs.order) {
		return out, nil
	}
	b, err := EncodeIdx(algo, out.packOID, obs.offsets, obs.crcs)
	if err != nil {
		log.Printf("index pack %s: idx encode failed (skip): %v", path, err)
		return out, nil
	}
	out.idxBytes = b
	return out, nil
}

// spoolOID reads a spooled pack's identity off its two ends: the header's
// count says whether there is anything in it, and the trailer is its
// checksum — the OID a pack is addressed by. No pass over the bytes: the
// holder verifies the body against the trailer before it lands anything, so
// a spool whose trailer does not match its body is refused there, by every
// holder, and nothing is registered on it.
func spoolOID(path string, size int64, algo model.HashAlgo) (oid model.OID, empty bool, err error) {
	width := algo.RawWidth()
	if size < int64(12+width) {
		return "", false, fmt.Errorf("pack %s: %d bytes is no pack", filepath.Base(path), size)
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false, err
	}
	defer f.Close()
	var head [12]byte
	if _, err := io.ReadFull(f, head[:]); err != nil {
		return "", false, err
	}
	if string(head[:4]) != "PACK" || binary.BigEndian.Uint32(head[4:8]) != 2 {
		return "", false, fmt.Errorf("pack %s: not a version 2 pack", filepath.Base(path))
	}
	trailer := make([]byte, width)
	if _, err := f.ReadAt(trailer, size-int64(width)); err != nil {
		return "", false, err
	}
	count := binary.BigEndian.Uint32(head[8:12])
	return model.OID(hex.EncodeToString(trailer)), count == 0, nil
}

// idxOIDs lists the objects an idx v2 names, in the order the idx keeps
// them (sorted), and nothing else of it: the offsets and crcs stay on the
// holder that wrote them. An idx that is not one, or that does not name the
// pack it was asked for, is refused.
func idxOIDs(idx []byte, algo model.HashAlgo, packOID model.OID) ([]model.OID, error) {
	width := algo.RawWidth()
	if len(idx) < 8+256*4+2*width || string(idx[:4]) != idxMagic {
		return nil, fmt.Errorf("pack %s: idx is not an idx v2", packOID)
	}
	if v := binary.BigEndian.Uint32(idx[4:8]); v != 2 {
		return nil, fmt.Errorf("pack %s: idx version %d", packOID, v)
	}
	n := int(binary.BigEndian.Uint32(idx[8+255*4:]))
	if len(idx) < 8+256*4+n*(width+8)+2*width {
		return nil, fmt.Errorf("pack %s: idx truncated", packOID)
	}
	if !IdxNamesPack(idx, algo, packOID) {
		return nil, fmt.Errorf("pack %s: idx names another pack", packOID)
	}
	pos := 8 + 256*4
	out := make([]model.OID, n)
	for i := range out {
		out[i] = model.OID(hex.EncodeToString(idx[pos : pos+width]))
		pos += width
	}
	return out, nil
}
