package storage

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"sort"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"

	"github.com/banyan-vcs/banyan/internal/model"
)

// Cutting a spooled pack into self-contained blocks
// (docs/storage/distribution.md §4.2 step 1).
//
// A pack above the chunk threshold is cut at entry boundaries into chunks
// under a byte budget. Each entry's compressed bytes are copied as they
// are. A delta whose base is not in its own chunk gets the base copied into
// the chunk — the whole chain back to the chunk or to a full object. An
// OFS_DELTA header is rewritten to point at the copy; a REF_DELTA names
// its base by OID and needs no rewrite. The compressed data is not touched.
// Every chunk is a pack of its own: a header, its entries, a trailer that
// names it.
//
// The boundary pass inflates each entry once, to find where the next
// begins, and hashes the full objects on the way; no delta is ever
// resolved. The hashes are what make a REF_DELTA placeable: its base is
// found among the full objects by name. A REF_DELTA whose base is itself a
// delta cannot be placed without resolving it, and a pack with one is left
// whole. Real packs carry REF_DELTA entries — the bases index-pack appends
// when it fixes a thin pack — and in the packs measured they all sit on
// full objects.
//
// The chunks are never written to disk: a chunk is a list of byte ranges
// of the spool plus a few rewritten header bytes, and each reader of it
// walks those ranges.

var errNotChunkable = errors.New("pack cannot be cut")

// The defaults of the two chunk settings (ObjectService.ChunkThreshold,
// ChunkBudget). A pack is cut once it is past the consolidation ceiling
// with a margin — below that the background merge can still bring a
// repository back to one pack — into blocks the size of the whole-pack
// memory ceiling, which a streaming read fetches in one go.
const (
	defaultChunkThreshold int64 = 2 << 30
	defaultChunkBudget    int64 = 32 << 20

	// minChunkBudget is the smallest budget the configuration takes. Under
	// it a repository of any size becomes thousands of blocks, and the
	// metadata calls that go by block cost more than the scan they save.
	minChunkBudget int64 = 1 << 20

	// chunkWorkers is how many chunks of one pack are placed at once; each
	// is fanned out to its holders inside that.
	chunkWorkers = 8
)

// chunker is one spooled pack prepared for cutting: one pass over the file
// has found where every entry begins and which full object is which.
// Memory is eight bytes an entry and the hash of every full object.
type chunker struct {
	f      *os.File
	size   int64
	algo   model.HashAlgo
	group  model.OID // the pack's own checksum: names the chunks it becomes
	starts []int64   // entry i begins at starts[i] and ends at starts[i+1]
	width  int       // the hash width

	// The full (non-delta) entries by name, in scan order: fullOIDs holds
	// width bytes each. fullOrder indexes them sorted by name, built when a
	// REF_DELTA first asks.
	fullOIDs  []byte
	fullAt    []int64
	fullOrder []int32
	sorted    bool
}

// newChunker makes the boundary pass over a spooled pack: every entry is
// inflated once — the only way to find where a zlib stream ends — and the
// full objects are hashed as they stream by. The pass is the shape gate
// too: the entries must end exactly at the trailer.
func newChunker(f *os.File, size int64, algo model.HashAlgo, packOID model.OID) (*chunker, error) {
	c := &chunker{f: f, size: size, algo: algo, group: packOID, width: algo.RawWidth()}
	sc := packfile.NewScanner(f)
	_, count, err := sc.Header()
	if err != nil {
		return nil, fmt.Errorf("pack %s: %w", packOID, err)
	}
	c.starts = make([]int64, 0, int(count))
	for i := uint32(0); i < count; i++ {
		h, err := sc.NextObjectHeader()
		if err != nil {
			return nil, fmt.Errorf("pack %s: entry %d header: %w", packOID, i, err)
		}
		c.starts = append(c.starts, h.Offset)
		var sink io.Writer = io.Discard
		var h2 hash.Hash
		if h.Type != plumbing.OFSDeltaObject && h.Type != plumbing.REFDeltaObject {
			h2 = algo.New()
			fmt.Fprintf(h2, "%s %d\x00", h.Type.Bytes(), h.Length) // the git object header
			sink = h2
		}
		if _, _, err := sc.NextObject(sink); err != nil {
			return nil, fmt.Errorf("pack %s: entry %d body: %w", packOID, i, err)
		}
		if h2 != nil {
			c.fullOIDs = append(c.fullOIDs, h2.Sum(nil)...)
			c.fullAt = append(c.fullAt, h.Offset)
		}
	}
	end, err := sc.SeekFromStart(0)
	if err != nil {
		return nil, fmt.Errorf("pack %s: %w", packOID, err)
	}
	if end != size-int64(c.width) {
		return nil, fmt.Errorf("pack %s: %d trailing bytes beyond the object stream", packOID, size-end)
	}
	return c, nil
}

// fullOffset answers where the full object of this name begins.
func (c *chunker) fullOffset(oid []byte) (int64, bool) {
	if len(oid) != c.width {
		return 0, false
	}
	if !c.sorted {
		c.fullOrder = make([]int32, len(c.fullAt))
		for i := range c.fullOrder {
			c.fullOrder[i] = int32(i)
		}
		sort.Slice(c.fullOrder, func(x, y int) bool {
			return c.fullName(int(c.fullOrder[x])) < c.fullName(int(c.fullOrder[y]))
		})
		c.sorted = true
	}
	i := sort.Search(len(c.fullOrder), func(k int) bool {
		return c.fullName(int(c.fullOrder[k])) >= string(oid)
	})
	if i == len(c.fullOrder) || c.fullName(int(c.fullOrder[i])) != string(oid) {
		return 0, false
	}
	return c.fullAt[c.fullOrder[i]], true
}

func (c *chunker) fullName(i int) string {
	return string(c.fullOIDs[i*c.width : (i+1)*c.width])
}

func (c *chunker) end(i int) int64 {
	if i+1 < len(c.starts) {
		return c.starts[i+1]
	}
	return c.size - int64(c.width)
}

// entryAt finds the entry that begins at off; ok is false when none does.
func (c *chunker) entryAt(off int64) (int, bool) {
	i := sort.Search(len(c.starts), func(k int) bool { return c.starts[k] >= off })
	return i, i < len(c.starts) && c.starts[i] == off
}

// entryHeader is the start of one entry as the cutter reads it.
type entryHeader struct {
	typ     byte  // on-wire type (packobj.go)
	hdrLen  int   // bytes of the type and size varint: the part a rewritten delta keeps
	ofsLen  int   // OFS_DELTA: bytes the original offset took; the rewritten one replaces them
	baseOff int64 // where the base entry begins, once it is placed
}

// header reads and parses the leading bytes of entry i and places its
// base, when it is a delta. It is a page-cache read of at most 64 bytes;
// the cutter makes two for every delta it writes. A REF_DELTA whose base
// is not a full object of this pack cannot be placed: the pack stays whole.
func (c *chunker) header(i int) (entryHeader, error) {
	var buf [64]byte
	n, err := c.f.ReadAt(buf[:], c.starts[i])
	if n == 0 && err != nil {
		return entryHeader{}, fmt.Errorf("pack %s: entry %d: %w", c.group, i, err)
	}
	h := entryHeader{baseOff: -1}
	typ, l, perr := parseEntryType(buf[:n])
	if perr != nil {
		return h, fmt.Errorf("pack %s: entry %d: %w", c.group, i, perr)
	}
	h.typ, h.hdrLen = typ, l
	switch typ {
	case packObjOfs:
		rel, rl, oerr := parseEntryOffset(buf[l:n])
		if oerr != nil {
			return h, fmt.Errorf("pack %s: entry %d: %w", c.group, i, oerr)
		}
		h.baseOff, h.ofsLen = c.starts[i]-rel, rl
	case packObjRef:
		if n-l < c.width {
			return h, fmt.Errorf("pack %s: entry %d: truncated ref-delta base", c.group, i)
		}
		off, ok := c.fullOffset(buf[l : l+c.width])
		if !ok {
			return h, fmt.Errorf("pack %s: entry %d: its base is not a full object of this pack: %w", c.group, i, errNotChunkable)
		}
		h.baseOff = off
	}
	return h, nil
}

// parseEntryType reads the first byte and the rest of the size varint and
// answers the on-wire type and how many bytes the two took.
func parseEntryType(b []byte) (typ byte, n int, err error) {
	if len(b) == 0 {
		return 0, 0, errors.New("empty entry header")
	}
	typ = (b[0] >> 4) & 7
	for n < len(b) {
		cont := b[n]&0x80 != 0
		n++
		if !cont {
			return typ, n, nil
		}
	}
	return 0, 0, errors.New("truncated size varint")
}

// parseEntryOffset reads git's offset encoding: 7 bits a byte, +1 on every
// continuation (the decoder in packobj.go is the same one).
func parseEntryOffset(b []byte) (off int64, n int, err error) {
	if len(b) == 0 {
		return 0, 0, errors.New("truncated ofs-delta offset")
	}
	off = int64(b[0] & 0x7f)
	n = 1
	for b[n-1]&0x80 != 0 {
		if n >= len(b) {
			return 0, 0, errors.New("truncated ofs-delta offset")
		}
		off = ((off + 1) << 7) | int64(b[n]&0x7f)
		n++
	}
	return off, n, nil
}

// encodeEntryOffset is git's offset encoding, the write side of
// parseEntryOffset: the distance from a delta back to its base.
func encodeEntryOffset(off int64) []byte {
	var buf [10]byte
	pos := len(buf) - 1
	buf[pos] = byte(off & 127)
	for off >>= 7; off != 0; off >>= 7 {
		off--
		pos--
		buf[pos] = 128 | byte(off&127)
	}
	return buf[pos:]
}

// A chunk is written as a short list of units, in order. A unit is an
// optional type/size header copied from one entry, a few literal bytes —
// the rewritten offset of a delta — and a byte range of the source pack.
type chunkUnit struct {
	hdrOf  int    // entry whose type/size varint is copied first; -1 for none
	hdrLen int    // how many bytes of it
	lit    []byte // literal bytes after the header
	from   int64  // a source range [from, to) after those
	to     int64
}

type chunk struct {
	seq    int   // the chunk's place in the source pack
	own    []int // the entries that are the chunk's own, in source order
	units  []chunkUnit
	copies []copyRef // what was copied in, in the order it was written
	count  int
	size   int64
	oid    model.OID
	tail   []byte // the trailer: the raw bytes of oid
}

// copyRef names one entry copied into a chunk: where it sits in the chunk,
// and where its own entry sits in the pack the chunk was cut from. A clone
// that splices the group back together skips the copy and needs the source
// offset to point a delta at the original (docs/storage/distribution.md
// §4.2 step 3).
type copyRef struct {
	at  int64 // the copy's offset in the chunk
	src int64 // the own entry's offset in the source pack
}

// chunkCut is a spooled pack cut into chunks.
type chunkCut struct {
	group  model.OID
	chunks []*chunk
	// copied is the byte volume of the bases copied across boundaries, the
	// price of self-containment.
	copied int64
}

// cut lays the chunks out under the byte budget: a chunk takes entries
// until the next would pass the budget, and grows by the bases its deltas
// need from elsewhere in the pack. The copies of one chunk may add at most
// copyCap bytes — past that the pack has a base too heavy to carry around,
// and it is left whole (errNotChunkable). So is a pack that fits one chunk.
func (c *chunker) cut(budget, copyCap int64) (*chunkCut, error) {
	cut := &chunkCut{group: c.group}
	n := len(c.starts)
	for a := 0; a < n; {
		b, bytes := a, int64(0)
		for b < n {
			l := c.end(b) - c.starts[b]
			if b > a && bytes+l > budget {
				break
			}
			bytes += l
			b++
		}
		ch, copied, err := c.layout(len(cut.chunks), a, b)
		if err != nil {
			return nil, fmt.Errorf("pack %s: %w", c.group, err)
		}
		if copied > copyCap {
			return nil, fmt.Errorf("pack %s: chunk %d carries %d copied bytes: %w", c.group, ch.seq, copied, errNotChunkable)
		}
		cut.copied += copied
		cut.chunks = append(cut.chunks, ch)
		a = b
	}
	if len(cut.chunks) < 2 {
		return nil, fmt.Errorf("pack %s: fits one chunk: %w", c.group, errNotChunkable)
	}
	return cut, nil
}

// layout writes one chunk's entries into a unit list. Its own entries are
// the source range [a, b); each is written once everything it needs has
// been written — its base, and whatever the base needs, deepest first — so
// that an offset in the chunk always points backwards. An entry outside
// the range comes along as a copy, once. It answers the chunk and the
// bytes it copied.
func (c *chunker) layout(seq, a, b int) (*chunk, int64, error) {
	ch := &chunk{seq: seq}
	at := map[int]int64{} // source entry → its offset in the chunk
	var pos = int64(12)
	var copied int64

	// write puts entry i after its base, and the base after its own.
	var write func(i int, depth int) error
	write = func(i int, depth int) error {
		if _, done := at[i]; done {
			return nil
		}
		if depth > deltaChainLimit {
			return fmt.Errorf("pack %s: a delta chain deeper than %d: %w", c.group, deltaChainLimit, errNotChunkable)
		}
		h, err := c.header(i)
		if err != nil {
			return err
		}
		u := chunkUnit{hdrOf: -1}
		switch h.typ {
		case packObjCommit, packObjTree, packObjBlob, packObjTag:
			u.from, u.to = c.starts[i], c.end(i)
		case packObjRef:
			base, ok := c.entryAt(h.baseOff)
			if !ok {
				return fmt.Errorf("entry %d: base offset %d is not an entry: %w", i, h.baseOff, errNotChunkable)
			}
			if err := write(base, depth+1); err != nil {
				return err
			}
			// Whole, as it is: a REF_DELTA names its base, so its header
			// needs no rewrite wherever in the chunk the base sits.
			u.from, u.to = c.starts[i], c.end(i)
		case packObjOfs:
			base, ok := c.entryAt(h.baseOff)
			if !ok || base >= i {
				return fmt.Errorf("entry %d: base offset %d is not an entry before it: %w", i, h.baseOff, errNotChunkable)
			}
			if err := write(base, depth+1); err != nil {
				return err
			}
			// The type and size stay; the offset is new, in place of the old.
			u.hdrOf, u.hdrLen, u.lit = i, h.hdrLen, encodeEntryOffset(pos-at[base])
			u.from, u.to = c.starts[i]+int64(h.hdrLen+h.ofsLen), c.end(i)
		default:
			return fmt.Errorf("entry %d: type %d cannot be copied: %w", i, h.typ, errNotChunkable)
		}
		if i < a || i >= b {
			copied += int64(u.hdrLen+len(u.lit)) + (u.to - u.from)
			ch.copies = append(ch.copies, copyRef{at: pos, src: c.starts[i]})
		}
		at[i] = pos
		ch.units = append(ch.units, u)
		ch.count++
		pos += int64(u.hdrLen) + int64(len(u.lit)) + (u.to - u.from)
		return nil
	}
	for i := a; i < b; i++ {
		if err := write(i, 0); err != nil {
			return nil, 0, err
		}
		ch.own = append(ch.own, i)
	}
	ch.size = pos + int64(c.width)
	return ch, copied, nil
}

// headerOf is the chunk's 12-byte pack header.
func (c *chunker) headerOf(ch *chunk) []byte {
	h := make([]byte, 12)
	copy(h, "PACK")
	binary.BigEndian.PutUint32(h[4:8], 2)
	binary.BigEndian.PutUint32(h[8:12], uint32(ch.count))
	return h
}

// encodeCopies writes a chunk's copy list for the registry: how many chunks
// the pack was cut into, then each copy as its chunk offset and the source
// offset of its own entry, as varints — the chunk offsets differing from
// the one before. The group's size is what tells a clone whether it holds
// every chunk: one whose last chunk was never registered — the repository
// already had all of it — is not a pack it can splice back together.
func encodeCopies(ch *chunk, groupSize int) []byte {
	out := binary.AppendUvarint(nil, uint64(groupSize))
	out = binary.AppendUvarint(out, uint64(len(ch.copies)))
	var prev int64
	for _, cp := range ch.copies {
		out = binary.AppendUvarint(out, uint64(cp.at-prev))
		out = binary.AppendUvarint(out, uint64(cp.src))
		prev = cp.at
	}
	return out
}

// decodeCopies is encodeCopies read back.
func decodeCopies(b []byte) (groupSize int, copies []copyRef, err error) {
	size, n := binary.Uvarint(b)
	if n <= 0 || size == 0 {
		return 0, nil, errors.New("copy record: bad group size")
	}
	count, m := binary.Uvarint(b[n:])
	if m <= 0 || count > uint64(len(b)) { // a copy is two varints: at least two bytes
		return 0, nil, errors.New("copy record: bad copy count")
	}
	n += m
	copies = make([]copyRef, 0, count)
	var prev int64
	for i := uint64(0); i < count; i++ {
		at, a := binary.Uvarint(b[n:])
		src, s := binary.Uvarint(b[n+a:])
		if a <= 0 || s <= 0 {
			return 0, nil, errors.New("copy record: truncated")
		}
		n += a + s
		prev += int64(at)
		copies = append(copies, copyRef{at: prev, src: int64(src)})
	}
	if n != len(b) {
		return 0, nil, fmt.Errorf("copy record: %d trailing bytes", len(b)-n)
	}
	return int(size), copies, nil
}

// seal streams a chunk's header and entries once and names it by the
// trailer they earn: the checksum of everything before it, the OID of the
// pack it is. One pass over page-cache-hot ranges; nothing is held.
func (c *chunker) seal(ch *chunk) error {
	f, err := os.Open(c.f.Name())
	if err != nil {
		return err
	}
	defer f.Close()
	r := &chunkReader{c: c, ch: ch, f: f}
	h := c.algo.New()
	if _, err := io.Copy(h, r); err != nil {
		return fmt.Errorf("pack %s: chunk %d: %w", c.group, ch.seq, err)
	}
	ch.tail = h.Sum(nil)
	ch.oid = model.OID(hex.EncodeToString(ch.tail))
	return nil
}

// open answers a reader over a chunk: its header, its units, its trailer.
// Every reader draws its own handle of the spool, so the holders of a
// chunk each stream it at their own pace.
func (c *chunker) open(ch *chunk) (io.ReadCloser, error) {
	f, err := os.Open(c.f.Name())
	if err != nil {
		return nil, err
	}
	return &chunkReader{c: c, ch: ch, f: f, whole: true}, nil
}

// chunkReader serves a chunk in pieces — a literal (the pack header, a
// copied entry header, a rewritten offset, the trailer) or a byte range of
// the spool. The unit list is shared by every reader of the chunk and is
// never written to.
type chunkReader struct {
	c     *chunker
	ch    *chunk
	f     *os.File
	whole bool   // serve the trailer too (a holder's read; seal stops before it)
	lit   []byte // literal bytes still to serve
	from  int64  // the range still to serve; empty when from == to
	to    int64
	i     int // the unit being served
	part  int // 0 its copied header, 1 its literals, 2 its range
	stage int // 0 the pack header, 1 the units, 2 the trailer, 3 the end
	err   error
}

func (r *chunkReader) Read(p []byte) (int, error) {
	for {
		if r.err != nil {
			return 0, r.err
		}
		if len(r.lit) > 0 {
			n := copy(p, r.lit)
			r.lit = r.lit[n:]
			return n, nil
		}
		if r.from < r.to {
			// Never past the range's end: the next bytes in the spool are
			// another entry's.
			if int64(len(p)) > r.to-r.from {
				p = p[:r.to-r.from]
			}
			n, err := r.f.ReadAt(p, r.from)
			r.from += int64(n)
			if err != nil && r.from < r.to {
				r.err = fmt.Errorf("pack %s: chunk %d: %w", r.c.group, r.ch.seq, err)
			}
			return n, nil // a short read is the range's end, not the stream's
		}
		if !r.next() {
			return 0, io.EOF
		}
	}
}

// next moves on to the next piece of the chunk that has bytes, and reports
// whether there was one.
func (r *chunkReader) next() bool {
	for {
		switch {
		case r.stage == 0:
			r.stage = 1
			r.lit = r.c.headerOf(r.ch)
			return true
		case r.stage == 1 && r.i < len(r.ch.units):
			u := r.ch.units[r.i]
			switch r.part {
			case 0:
				r.part = 1
				if u.hdrOf >= 0 {
					r.lit = make([]byte, u.hdrLen)
					if _, err := r.f.ReadAt(r.lit, r.c.starts[u.hdrOf]); err != nil {
						r.err = fmt.Errorf("pack %s: entry %d header: %w", r.c.group, u.hdrOf, err)
					}
					return true
				}
			case 1:
				r.part = 2
				if len(u.lit) > 0 {
					r.lit = u.lit
					return true
				}
			default:
				r.part, r.i = 0, r.i+1
				if u.to > u.from {
					r.from, r.to = u.from, u.to
					return true
				}
			}
		case r.stage == 1:
			r.stage = 2
			if r.whole {
				r.lit = r.ch.tail
				return true
			}
		default:
			return false
		}
	}
}

func (r *chunkReader) Close() error { return r.f.Close() }
