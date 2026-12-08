// Package gitdelta holds the two halves of git's delta format
// (pack-format.txt, "The delta data format"): Diff encodes a target
// against a base, Apply runs the result. The pack writer and extractor
// meet the thin CLI's downlink records here, so neither the storage
// engine nor the client owns the format alone.
package gitdelta

import "fmt"

// Git delta ENCODER (pack-format.txt "The delta data format"; the decoder
// is Apply, below). Mirrors diff-delta.c's structure: fixed
// 16-byte blocks of the base are hashed; the target walks forward, tries
// block candidates, extends matches (forward to the block-match limit and
// backward into the pending literal), and emits copy/insert opcodes.
//
//	<header: srcSize varint, dstSize varint>
//	*opcode: 0x80|bits → copy (bits 0-3 select offset bytes, 4-6 size bytes;
//	         size 0 means 0x10000); 1-127 → literal insert of that many bytes

const (
	deltaBlockSize = 16
	// deltaMinMatch: a copy shorter than a block is not worth its opcode.
	deltaMinMatch = 16
	// deltaMaxCopy caps one copy op (3 size bytes address 24 bits).
	deltaMaxCopy = 1 << 21
	// deltaMaxCandidates bounds hash-collision probing per position.
	deltaMaxCandidates = 16
)

func deltaHash(b []byte) uint64 {
	// FNV-1a over the block.
	var h uint64 = 14695981039346656037
	for _, c := range b {
		h ^= uint64(c)
		h *= 1099511628211
	}
	return h
}

func matchLen(a, b []byte, max int) int {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	if n > max {
		n = max
	}
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	return i
}

// deltaIndex is the base's block index: hash → block start offsets.
type deltaIndex map[uint64][]int32

func buildDeltaIndex(base []byte) deltaIndex {
	idx := deltaIndex{}
	for i := 0; i+deltaBlockSize <= len(base); i += deltaBlockSize {
		h := deltaHash(base[i : i+deltaBlockSize])
		idx[h] = append(idx[h], int32(i))
	}
	return idx
}

// Diff computes a git delta transforming base into target. It returns
// nil when the inputs cannot benefit (empty base, or the encoded delta is
// not smaller than the target) — the caller then stores the object whole.
func Diff(base, target []byte) []byte {
	if len(base) == 0 || len(target) == 0 {
		return nil
	}
	idx := buildDeltaIndex(base)

	out := make([]byte, 0, len(target)/2+16)
	out = appendDeltaVarint(out, uint64(len(base)))
	out = appendDeltaVarint(out, uint64(len(target)))

	litStart := 0
	pos := 0
	flushLit := func(end int) {
		for litStart < end {
			n := end - litStart
			if n > 127 {
				n = 127
			}
			out = append(out, byte(n))
			out = append(out, target[litStart:litStart+n]...)
			litStart += n
		}
	}
	for pos+deltaBlockSize <= len(target) {
		h := deltaHash(target[pos : pos+deltaBlockSize])
		cands := idx[h]
		if len(cands) > 0 {
			bestLen, bestOff := 0, 0
			for i := len(cands) - 1; i >= 0 && i >= len(cands)-deltaMaxCandidates; i-- {
				cand := int(cands[i])
				if l := matchLen(base[cand:], target[pos:], deltaMaxCopy); l > bestLen {
					bestLen, bestOff = l, cand
					if bestLen >= 4096 {
						break // good enough; stop probing
					}
				}
			}
			if bestLen >= deltaMinMatch {
				// Backward extension into the pending literal.
				back := 0
				for back < pos-litStart && bestOff-back > 0 &&
					base[bestOff-back-1] == target[pos-back-1] {
					back++
				}
				flushLit(pos - back)
				copyOff := bestOff - back
				copyLen := back + bestLen
				out = appendDeltaCopy(out, copyOff, copyLen)
				pos = pos - back + copyLen
				litStart = pos
				continue
			}
		}
		pos++
	}
	flushLit(len(target))

	// Not worth it if the delta is (nearly) the target's size.
	if len(out) >= len(target) {
		return nil
	}
	return out
}

func appendDeltaVarint(out []byte, v uint64) []byte {
	for v >= 0x80 {
		out = append(out, byte(v)|0x80)
		v >>= 7
	}
	return append(out, byte(v))
}

// appendDeltaCopy emits one copy opcode: flag bits select WHICH byte
// positions of the offset (bits 0-3) and size (bits 4-6) are present; each
// present byte is shifted by its position on decode (see Apply).
// Zero-valued positions are skipped; at least one offset byte is always
// present.
func appendDeltaCopy(out []byte, off, size int) []byte {
	var op byte = 0x80
	var payload []byte
	for i := 0; i < 4; i++ {
		b := byte((off >> (8 * i)) & 0xff)
		if b != 0 || i == 0 {
			op |= 1 << i
			payload = append(payload, b)
		}
	}
	for i := 0; i < 3; i++ {
		b := byte((size >> (8 * i)) & 0xff)
		if b != 0 {
			op |= 0x10 << i
			payload = append(payload, b)
		}
	}
	out = append(out, op)
	return append(out, payload...)
}

// Apply runs a git delta buffer against its base (pack-format.txt "The
// delta data format"): two size varints, then a program of copy-from-base
// (opcode MSB set; present bits select offset/size bytes) and
// insert-literal opcodes. The pack extractor and the thin CLI's
// downlink delta records (docs/operations/performance.md §9 C) run the
// same program.
func Apply(base, delta []byte) ([]byte, error) {
	pos := 0
	need := func(n int) error {
		if pos+n > len(delta) {
			return fmt.Errorf("delta: truncated at %d", pos)
		}
		return nil
	}
	readVarint := func() (int64, error) {
		var v int64
		var shift uint
		for {
			if err := need(1); err != nil {
				return 0, err
			}
			b := delta[pos]
			pos++
			v |= int64(b&0x7f) << shift
			shift += 7
			if b&0x80 == 0 {
				return v, nil
			}
		}
	}
	srcSize, err := readVarint()
	if err != nil {
		return nil, err
	}
	if srcSize != int64(len(base)) {
		return nil, fmt.Errorf("delta: base size %d != actual %d", srcSize, len(base))
	}
	dstSize, err := readVarint()
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, dstSize)
	for pos < len(delta) {
		op := delta[pos]
		pos++
		if op&0x80 != 0 { // copy from base: offset bytes bits 0-3, size bytes bits 4-6
			var cpOff, cpSize int64
			if op&0x01 != 0 {
				if err := need(1); err != nil {
					return nil, err
				}
				cpOff = int64(delta[pos])
				pos++
			}
			if op&0x02 != 0 {
				if err := need(1); err != nil {
					return nil, err
				}
				cpOff |= int64(delta[pos]) << 8
				pos++
			}
			if op&0x04 != 0 {
				if err := need(1); err != nil {
					return nil, err
				}
				cpOff |= int64(delta[pos]) << 16
				pos++
			}
			if op&0x08 != 0 {
				if err := need(1); err != nil {
					return nil, err
				}
				cpOff |= int64(delta[pos]) << 24
				pos++
			}
			if op&0x10 != 0 {
				if err := need(1); err != nil {
					return nil, err
				}
				cpSize = int64(delta[pos])
				pos++
			}
			if op&0x20 != 0 {
				if err := need(1); err != nil {
					return nil, err
				}
				cpSize |= int64(delta[pos]) << 8
				pos++
			}
			if op&0x40 != 0 {
				if err := need(1); err != nil {
					return nil, err
				}
				cpSize |= int64(delta[pos]) << 16
				pos++
			}
			if cpSize == 0 {
				cpSize = 0x10000
			}
			if cpOff < 0 || cpSize < 0 || cpOff+cpSize > int64(len(base)) {
				return nil, fmt.Errorf("delta: copy [%d,%d) out of base (%d)", cpOff, cpOff+cpSize, len(base))
			}
			out = append(out, base[cpOff:cpOff+cpSize]...)
		} else if op != 0 { // insert literal
			if err := need(int(op)); err != nil {
				return nil, err
			}
			out = append(out, delta[pos:pos+int(op)]...)
			pos += int(op)
		} else {
			return nil, fmt.Errorf("delta: reserved opcode 0")
		}
	}
	if int64(len(out)) != dstSize {
		return nil, fmt.Errorf("delta: result size %d != declared %d", len(out), dstSize)
	}
	return out, nil
}
