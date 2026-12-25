package storage

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"sort"

	"github.com/banyan-vcs/banyan/internal/model"
)

// Splicing a block group back into the pack it was cut from
// (docs/storage/distribution.md §4.2 step 3).
//
// A clone that wants most of a block group's pack can be served that pack:
// each chunk's own entries in order, byte for byte, with the entries copied
// in from other chunks left out. Every own entry lands at the offset it had
// in the source pack — the header is the same twelve bytes, and nothing else
// is written in between — so a delta header rewritten at the cut is
// rewritten back to the distance it had, and a clone that wants nothing
// else receives the source pack itself, trailer included. Objects the clone
// wants from other packs follow as whole entries.
//
// What the splice needs of a chunk is its idx — where each entry begins —
// and its copy record: which entries are copies, and where each one's own
// entry sits in the source pack. The idx is read one chunk at a time, once
// to plan and once to write: nothing is held per object of the pack beyond
// the chunk being walked.
//
// The copies cannot simply be left in. git's strict indexer — a fetch with
// transfer.fsckObjects — refuses a pack that lists an object twice ("the
// same object appears twice in the pack"); the plain indexer and
// unpack-objects take it. A pack this server writes has to pass both. For
// the same reason a response splices one group: an object can be own in
// two pushed packs, and two spliced groups would carry it twice.

// spliceMinWanted is the share of a group's own entries a closure must
// want for the group to be spliced: below it the response would carry more
// the clone did not ask for than what it did, and the streaming re-encode —
// which sends the closure and nothing else — is the better serve.
const spliceMinWanted = 2

// spliceGroup is one block group as the splice walks it: every chunk, in
// the order the registry gives.
type spliceGroup struct {
	oid    model.OID
	chunks []*spliceChunk
	own    int // the group's entries that are not copies
	wanted int // of them, the ones the closure asks for
}

// spliceChunk is one chunk of a group. The plan keeps the registry's part
// of every chunk — its holders and its copy record — and the idx is loaded
// for the chunk being walked, then let go.
type spliceChunk struct {
	packOID model.OID
	nodes   []string
	copies  map[int64]int64 // a copy's offset → its own entry's offset in the source pack
	idx     []byte          // the chunk's idx v2, while loaded
	n       int             // its entries, while loaded
	offs    []int64         // every entry's offset in the chunk, ascending, while loaded
	width   int
}

// SpliceClosure writes the pack for a closure, leading with a block group
// the closure falls in, served as the pack it was cut from. typed is the
// closure — oid → type — and placements where each of its objects is
// stored. It answers false, and writes nothing, when no group can be
// spliced or none is worth it: the caller serves the closure its own way,
// with typed as it was. Otherwise what remains in typed afterwards is
// exactly what was written as whole entries after the group. A true answer
// with an error means the response broke with bytes on the wire.
func (s *ObjectService) SpliceClosure(ctx context.Context, out io.Writer, repo string, typed map[model.OID]model.ObjectType, placements map[model.OID]model.OID) (bool, error) {
	sg, ok := s.planSplice(ctx, repo, typed, placements)
	if !ok {
		return false, nil
	}
	return true, s.writeSplice(ctx, out, repo, sg, typed)
}

// planSplice picks the group to splice — of the groups the closure's packs
// belong to, the one the closure leans on most — and checks that it is
// whole and worth serving. typed is left as it was.
func (s *ObjectService) planSplice(ctx context.Context, repo string, typed map[model.OID]model.ObjectType, placements map[model.OID]model.OID) (*spliceGroup, bool) {
	packs, err := s.Meta.ListPacks(ctx, repo)
	if err != nil {
		return nil, false
	}
	groups := make(map[model.OID]model.OID, len(packs)) // chunk → its group
	for _, p := range packs {
		if p.GroupOID != "" {
			groups[p.PackOID] = p.GroupOID
		}
	}
	lean := map[model.OID]int{} // group → closure objects placed at its chunks
	for _, p := range placements {
		if g := groups[p]; g != "" {
			lean[g]++
		}
	}
	if len(lean) == 0 {
		return nil, false
	}
	var best model.OID
	most := -1
	for g, n := range lean {
		if n > most || (n == most && g < best) {
			best, most = g, n
		}
	}
	key, err := s.storeKey(ctx, repo)
	if err != nil {
		return nil, false
	}
	sg, gerr := s.spliceGroup(ctx, repo, key, best, typed)
	if gerr != nil {
		log.Printf("splice %s: group %s is served the usual way: %v", repo, best, gerr)
		return nil, false
	}
	if sg.wanted*spliceMinWanted < sg.own {
		return nil, false // more of the pack is not wanted than is
	}
	return sg, true
}

// spliceGroup loads a group for the plan: every chunk of it, in order,
// with the idx read to count what the closure wants from it. A group a
// chunk is missing from — its last chunk was never registered, the
// repository already had all of it — is not one to splice: the deltas of
// the chunks there point at bases only the missing one holds whole.
func (s *ObjectService) spliceGroup(ctx context.Context, repo, key string, group model.OID, typed map[model.OID]model.ObjectType) (*spliceGroup, error) {
	rows, err := s.Meta.PackGroup(ctx, repo, group)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("the registry has no such group")
	}
	sg := &spliceGroup{oid: group}
	size := 0
	for i, r := range rows {
		if r.Seq != i {
			return nil, fmt.Errorf("chunk %s claims place %d, not %d", r.PackOID, r.Seq, i)
		}
		n, copies, cerr := decodeCopies(r.Copies)
		if cerr != nil {
			return nil, fmt.Errorf("chunk %s: %w", r.PackOID, cerr)
		}
		if size == 0 {
			size = n
		} else if size != n {
			return nil, fmt.Errorf("its chunks disagree on how many they are")
		}
		ch := &spliceChunk{packOID: r.PackOID, nodes: r.Nodes, width: s.Algo.RawWidth(), copies: make(map[int64]int64, len(copies))}
		for _, cp := range copies {
			ch.copies[cp.at] = cp.src
		}
		if lerr := ch.load(ctx, s, key); lerr != nil {
			return nil, lerr
		}
		sg.own += ch.n - len(ch.copies)
		for i, off := range ch.offs {
			if _, copy := ch.copies[off]; copy {
				continue
			}
			if _, ok := typed[ch.name(i)]; ok {
				sg.wanted++
			}
		}
		ch.release()
		sg.chunks = append(sg.chunks, ch)
	}
	if len(sg.chunks) != size {
		return nil, fmt.Errorf("%d of %d chunks are the repository's", len(sg.chunks), size)
	}
	return sg, nil
}

// idxFanoutEnd is where an idx v2's object names begin: magic, version,
// fanout.
const idxFanoutEnd = 8 + 256*4

// load reads the chunk's idx and lays its entries out by offset. The idx
// has to name this chunk: a holder answering with another pack's idx is
// not a splice to build on.
func (c *spliceChunk) load(ctx context.Context, s *ObjectService, key string) error {
	idx, err := s.Backend.PackIdx(ctx, key, c.packOID, c.nodes)
	if err != nil {
		return fmt.Errorf("chunk %s: %w", c.packOID, err)
	}
	if !IdxNamesPack(idx, s.Algo, c.packOID) {
		return fmt.Errorf("chunk %s: its idx names another pack", c.packOID)
	}
	c.idx = idx
	if err := c.layout(); err != nil {
		return fmt.Errorf("chunk %s: %w", c.packOID, err)
	}
	return nil
}

// release lets the chunk's idx go: its bytes and offsets are the one
// per-object cost of a splice, paid for the chunk being walked only.
func (c *spliceChunk) release() {
	c.idx, c.n, c.offs = nil, 0, nil
}

// layout reads the idx v2: how many entries there are and where each one
// begins, resolving the large-offset table where the 4-byte column points
// at it (the table follows the column).
func (c *spliceChunk) layout() error {
	idx := c.idx
	if len(idx) < idxFanoutEnd || string(idx[:4]) != idxMagic {
		return fmt.Errorf("bad idx")
	}
	if v := binary.BigEndian.Uint32(idx[4:8]); v != 2 {
		return fmt.Errorf("idx version %d", v)
	}
	n := int(binary.BigEndian.Uint32(idx[8+255*4:]))
	if n == 0 || len(idx) < idxFanoutEnd+n*(c.width+8)+2*c.width {
		return fmt.Errorf("idx of %d entries is truncated", n)
	}
	c.n = n
	c.offs = make([]int64, n)
	col := idxFanoutEnd + n*(c.width+4) // names, then crcs, then offsets
	for i := range c.offs {
		v := binary.BigEndian.Uint32(idx[col+i*4:])
		if v&0x80000000 == 0 {
			c.offs[i] = int64(v)
			continue
		}
		c.offs[i] = int64(binary.BigEndian.Uint64(idx[col+n*4+int(v&0x7fffffff)*8:]))
	}
	sort.Slice(c.offs, func(i, j int) bool { return c.offs[i] < c.offs[j] })
	return nil
}

// name is entry i's object name as the registry spells it.
func (c *spliceChunk) name(i int) model.OID {
	return model.OID(hex.EncodeToString(c.idx[idxFanoutEnd+i*c.width : idxFanoutEnd+(i+1)*c.width]))
}

// writeSplice writes the response: the group's own entries in order, then
// what is left of the closure as whole objects, under one header and one
// trailer. The header's count is the plan's: the objects the group carries
// come out of typed as the chunks are walked, and what is left at the end
// has to be what the plan said would be.
func (s *ObjectService) writeSplice(ctx context.Context, out io.Writer, repo string, sg *spliceGroup, typed map[model.OID]model.ObjectType) error {
	rest := len(typed) - sg.wanted
	count := sg.own + rest
	if rest < 0 || uint64(count) > 0xFFFFFFFF {
		return fmt.Errorf("splice: object count %d is out of a pack's range", count)
	}
	key, err := s.storeKey(ctx, repo)
	if err != nil {
		return err
	}
	p := newPackWriter(out, s.Algo)
	p.write([]byte("PACK"))
	var hdr [8]byte
	binary.BigEndian.PutUint32(hdr[0:4], 2)
	binary.BigEndian.PutUint32(hdr[4:8], uint32(count))
	p.write(hdr[:])
	pos := int64(12)
	for _, ch := range sg.chunks {
		if lerr := ch.load(ctx, s, key); lerr != nil {
			return lerr
		}
		// Every object of the group is written, from the chunk it is own
		// in: the closure asks for none of them a second time.
		for i := range ch.offs {
			delete(typed, ch.name(i))
		}
		if werr := s.writeChunkEntries(ctx, p, key, ch, &pos); werr != nil {
			return fmt.Errorf("chunk %s: %w", ch.packOID, werr)
		}
		ch.release()
	}
	if len(typed) != rest {
		return fmt.Errorf("splice: %d objects are left of the closure, %d planned", len(typed), rest)
	}
	names := make([]model.OID, 0, len(typed))
	for oid := range typed {
		names = append(names, oid)
	}
	sort.Slice(names, func(i, j int) bool { return names[i] < names[j] })
	for _, oid := range names {
		typ, data, rerr := s.Raw(ctx, repo, oid)
		if rerr != nil {
			return rerr
		}
		var wire byte
		switch typ {
		case model.CommitType:
			wire = writeTypeCommit
		case model.TreeType:
			wire = writeTypeTree
		case model.BlobType:
			wire = writeTypeBlob
		case model.TagType:
			wire = writeTypeTag
		default:
			return fmt.Errorf("splice: unsupported object type %q", typ)
		}
		p.object(wire, len(data), nil, data)
	}
	if ferr := p.finish(); ferr != nil {
		return ferr
	}
	if rest == 0 {
		// The one shape whose output is the source pack. The bytes are on
		// the wire by now, but a group that does not hash to the pack it was
		// cut from is corruption worth a line of its own, before the
		// client's own check finds it.
		if want, derr := hex.DecodeString(string(sg.oid)); derr != nil || !bytes.Equal(p.h.Sum(nil), want) {
			log.Printf("splice %s: the pack assembled from group %s does not hash to it", repo, sg.oid)
		}
	}
	return nil
}

// writeChunkEntries writes one chunk's own entries and skips its copies.
// pos is where the spliced pack has reached; it answers advanced past the
// chunk's own entries.
func (s *ObjectService) writeChunkEntries(ctx context.Context, p *packWriter, key string, ch *spliceChunk, pos *int64) error {
	rc, size, err := s.Backend.OpenPack(ctx, key, ch.packOID, ch.nodes)
	if err != nil {
		return err
	}
	defer rc.Close()
	if size < int64(12+2*ch.width) {
		return fmt.Errorf("chunk is %d bytes", size)
	}
	if _, err := io.CopyN(io.Discard, rc, 12); err != nil { // the chunk's own header
		return err
	}
	end := size - int64(ch.width)
	own := make(map[int64]int64, ch.n) // an own entry's chunk offset → where it landed
	for i, off := range ch.offs {
		next := end
		if i+1 < ch.n {
			next = ch.offs[i+1]
		}
		if off < 12 || next <= off || next > end {
			return fmt.Errorf("entry %d spans [%d, %d) in a chunk of %d bytes", i, off, next, size)
		}
		length := next - off
		if _, copy := ch.copies[off]; copy {
			// Its own entry is written from the chunk it belongs to.
			if _, err := io.CopyN(io.Discard, rc, length); err != nil {
				return err
			}
			continue
		}
		var head [64]byte
		hn := min(int64(len(head)), length)
		if _, err := io.ReadFull(rc, head[:hn]); err != nil {
			return err
		}
		typ, hl, terr := parseEntryType(head[:hn])
		if terr != nil {
			return fmt.Errorf("entry %d: %w", i, terr)
		}
		p.write(head[:hl])
		// consumed is what of the entry has been read and dealt with: the
		// header, and for an offset delta the varint after it, which gives
		// way to the source pack's.
		var consumed int64 = int64(hl)
		emitted := consumed
		if typ == packObjOfs {
			// The header the delta has here points at a copy of its base, or
			// at the base's own entry when that is in this chunk. Either way
			// the base's own entry was written already, at the offset the
			// source pack gave it — so this is the distance the source pack
			// had, and the varint is the same length as the one it replaces.
			// That is what lands the next own entry at its own source
			// offset, where a later chunk's deltas expect to find it.
			rel, ol, oerr := parseEntryOffset(head[hl:hn])
			if oerr != nil {
				return fmt.Errorf("entry %d: %w", i, oerr)
			}
			baseAt := off - rel
			basePos, ok := ch.copies[baseAt]
			if !ok {
				basePos, ok = own[baseAt]
			}
			if !ok || basePos >= *pos {
				return fmt.Errorf("entry %d: its base is not an entry before it", i)
			}
			dist := encodeEntryOffset(*pos - basePos)
			p.write(dist)
			consumed += int64(ol)
			emitted += int64(len(dist))
		}
		emitted += length - consumed
		// What was read past the header is the entry's data; write it, then
		// the rest of the data from the stream.
		if rest := hn - consumed; rest > 0 {
			p.write(head[consumed:hn])
		}
		if _, err := io.CopyN(p, rc, length-int64(hn)); err != nil {
			return err
		}
		own[off] = *pos
		*pos += emitted
	}
	return nil
}
