package storage

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"os"
	"sync/atomic"

	"github.com/banyan-vcs/banyan/internal/model"
)

// spoolDir is the directory the receiving pipeline parks unregistered pack
// bytes in (docs/storage/distribution.md §4.3): the push spool, an import's
// download, a whole-pack read on a gateway without a disk cache. It is
// deployment-wide, so it is set once at startup rather than threaded through
// every caller; empty is the system temporary directory.
var spoolDir atomic.Value

// SetSpoolDir names the spool directory. Empty returns to the system default.
// The configuration creates it; the spools make sure it is still there, so a
// directory removed under a running process costs no restart.
func SetSpoolDir(dir string) { spoolDir.Store(dir) }

// spoolRoot is the configured directory, created on demand.
func spoolRoot() (string, error) {
	dir, _ := spoolDir.Load().(string)
	if dir == "" {
		return "", nil // os.CreateTemp reads the system default itself
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("spool dir %s: %w", dir, err)
	}
	return dir, nil
}

// CreateSpool is os.CreateTemp in the spool directory.
func CreateSpool(pattern string) (*os.File, error) {
	dir, err := spoolRoot()
	if err != nil {
		return nil, err
	}
	return os.CreateTemp(dir, pattern)
}

// SpoolTempDir is os.MkdirTemp in the spool directory.
func SpoolTempDir(pattern string) (string, error) {
	dir, err := spoolRoot()
	if err != nil {
		return "", err
	}
	return os.MkdirTemp(dir, pattern)
}

// SpoolVerifiedCopy streams r into dst while hashing everything except the
// trailing hash-width bytes (the pack trailer): a trailing window stays out
// of the hasher, so at EOF the hasher holds the checksum of the body and the
// window holds the trailer — the pack integrity check without ever holding
// the pack. Returns the total bytes written, the hex body checksum and
// whether the trailer matched it. Memory is O(window + read buffer).
func SpoolVerifiedCopy(dst io.Writer, r io.Reader, algo model.HashAlgo) (n int64, sum string, trailerOK bool, err error) {
	width := 20
	var h hash.Hash = sha1.New()
	if algo == model.SHA256 {
		width = 32
		h = sha256.New()
	}
	pending := make([]byte, 0, width+64*1024)
	buf := make([]byte, 64*1024)
	var total int64
	for {
		rn, rerr := r.Read(buf)
		if rn > 0 {
			wn, werr := dst.Write(buf[:rn])
			total += int64(wn)
			if werr != nil {
				return total, "", false, werr
			}
			if wn != rn {
				return total, "", false, io.ErrShortWrite
			}
			pending = append(pending, buf[:rn]...)
			if len(pending) > width {
				h.Write(pending[:len(pending)-width])
				copy(pending, pending[len(pending)-width:])
				pending = pending[:width]
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return total, "", false, rerr
		}
	}
	if total < int64(width)+12 { // pack header (12) + trailer
		return total, "", false, fmt.Errorf("pack too short (%d bytes)", total)
	}
	trailer := h.Sum(nil)
	ok := len(pending) == width
	for i := 0; ok && i < width; i++ {
		ok = pending[i] == trailer[i]
	}
	return total, hex.EncodeToString(trailer), ok, nil
}

// algoOfPackOID derives the hash algo from the pack OID itself (40 hex = sha1,
// 64 hex = sha256): the landing path has no algo channel of its own, and the
// OID width is unambiguous.
func algoOfPackOID(oid model.OID) model.HashAlgo {
	if len(oid) == 64 {
		return model.SHA256
	}
	return model.SHA1
}

// checkPackTrailer verifies both that the pack's body matched its trailer
// checksum and that the verified checksum equals the requested packOID.
func checkPackTrailer(packOID model.OID, sum string, trailerOK bool) error {
	if !trailerOK {
		return fmt.Errorf("pack %s: trailer checksum mismatch", packOID)
	}
	if sum != string(packOID) {
		return fmt.Errorf("pack %s: trailer/oid mismatch (got %s)", packOID, sum)
	}
	return nil
}

// verifyPackBytes checks a fully-buffered pack against its trailer
// checksum AND the requested pack OID: the digest over everything but the
// trailing hash-width bytes must equal both the trailer and packOID. The read
// path uses it to detect a corrupted or mismatched replica and fall through to
// the next holder instead of serving or caching bad bytes.
func verifyPackBytes(packOID model.OID, raw []byte) error {
	algo := algoOfPackOID(packOID)
	w := algo.RawWidth()
	if len(raw) < 12+w {
		return fmt.Errorf("pack %s: %d bytes is no pack", packOID, len(raw))
	}
	h := algo.New()
	h.Write(raw[:len(raw)-w])
	sum := h.Sum(nil)
	return checkPackTrailer(packOID, hex.EncodeToString(sum), bytes.Equal(sum, raw[len(raw)-w:]))
}
