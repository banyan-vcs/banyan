package kit

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// CustomHooksKey is the metadata blob key under which a repository's
// custom-hooks archive rides.
const CustomHooksKey = "custom-hooks.tar"

// writeSnapshot renders the bare-repo TAR (HEAD, packed-refs, pack + idx)
// to w — the shared core of GetSnapshot and the partition backup.
func (s *Base) WriteSnapshot(ctx context.Context, name string, w io.Writer) error {
	refs, err := s.AdvertisedRefs(ctx, name)
	if err != nil {
		return err
	}
	def, _ := s.DefaultBranch(ctx, name)

	// One full-closure pack (heads + tags + aux refs, HEAD included).
	brefs := make([]BundleRef, 0, len(refs))
	for _, r := range refs {
		brefs = append(brefs, BundleRef{Ref: r.Name, OID: r.Head})
	}
	order, err := s.BundleClosure(ctx, name, brefs)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	var pack bytes.Buffer
	i := 0
	if err := storage.StreamEncodePack(&pack, s.Algo, len(order), func(int) (model.ObjectType, []byte, error) {
		oid := order[i]
		i++
		return s.Objects.Raw(ctx, name, oid)
	}); err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	idx, err := writePackIdxV2(pack.Bytes(), s.Algo)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	// A pack is named by its trailing checksum — the 20 bytes git's index
	// also carries as the pack checksum — not by a whole-file digest.
	packSum := pack.Bytes()[len(pack.Bytes())-s.Algo.New().Size():]
	packName := "pack-" + hex.EncodeToString(packSum)

	// packed-refs: "<oid> <ref>" sorted; annotated tags carry their peeled
	// commit as a "^<oid>" row directly beneath.
	type refRow struct {
		line string
		peel string
	}
	rows := make([]refRow, 0, len(refs))
	for _, r := range refs {
		if r.Name == "HEAD" {
			continue
		}
		row := refRow{line: fmt.Sprintf("%s %s\n", r.Head, r.Name)}
		if typ, _, terr := s.Objects.Raw(ctx, name, r.Head); terr == nil && typ == model.TagType {
			if peeled, perr := s.PeelToCommit(ctx, name, r.Head); perr == nil {
				row.peel = fmt.Sprintf("^%s\n", peeled)
			}
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].line < rows[j].line })
	var refRows strings.Builder
	for _, row := range rows {
		refRows.WriteString(row.line)
		refRows.WriteString(row.peel)
	}

	tw := tar.NewWriter(w)
	addFile := func(path string, body []byte) {
		_ = tw.WriteHeader(&tar.Header{
			Name: path, Mode: 0o644, Size: int64(len(body)),
			ModTime: time.Now(), Format: tar.FormatUSTAR,
		})
		_, _ = tw.Write(body)
	}
	addDir := func(path string) {
		_ = tw.WriteHeader(&tar.Header{
			Name: path, Mode: 0o755, Typeflag: tar.TypeDir,
			ModTime: time.Now(), Format: tar.FormatUSTAR,
		})
	}
	// git requires the standard bare skeleton: HEAD, config, objects/ and
	// refs/ directories (packed-refs alone does not create refs/).
	for _, d := range []string{"objects", "objects/pack", "objects/info", "refs", "refs/heads", "refs/tags"} {
		addDir(d)
	}
	addFile("HEAD", []byte("ref: refs/heads/"+def+"\n"))
	addFile("packed-refs", []byte(refRows.String()))
	addFile("objects/info/packs", []byte("P "+packName+".pack\n"))
	addFile("objects/pack/"+packName+".pack", pack.Bytes())
	addFile("objects/pack/"+packName+".idx", idx)
	addFile("config", []byte("[core]\n\trepositoryformatversion = 0\n\tfilemode = true\n\tbare = true\n"))
	if err := tw.Close(); err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	return nil
}

// writePackIdxV2 renders the idx v2 file for an already-encoded pack. The
// offsets and CRCs come from the pack decoder's observer — the
// authoritative mapping, identical to what go-git's index writer consumes.
func writePackIdxV2(packBytes []byte, algo model.HashAlgo) ([]byte, error) {
	dp, err := storage.DecodePack(packBytes)
	if err != nil {
		return nil, err
	}
	oids := make([]model.OID, 0, len(dp.Offsets))
	for oid := range dp.Offsets {
		oids = append(oids, oid)
	}
	sort.Slice(oids, func(i, j int) bool { return oids[i] < oids[j] })

	width := 20
	if algo == model.SHA256 {
		width = 32
	}
	_ = width
	var buf bytes.Buffer
	buf.Write([]byte{0xff, 't', 'O', 'c'})
	var v [4]byte
	binary.BigEndian.PutUint32(v[:], 2)
	buf.Write(v[:])

	// Fanout: cumulative counts by first byte of the binary object name
	// (oids are lowercase hex strings here).
	fan := [256]uint32{}
	for _, oid := range oids {
		b, _ := strconv.ParseUint(string(oid[:2]), 16, 8)
		fan[byte(b)]++
	}
	var run uint32
	for i := 0; i < 256; i++ {
		run += fan[i]
		binary.BigEndian.PutUint32(v[:], run)
		buf.Write(v[:])
	}
	for _, oid := range oids {
		raw, _ := hex.DecodeString(string(oid))
		buf.Write(raw)
	}
	for _, oid := range oids {
		var c [4]byte
		binary.BigEndian.PutUint32(c[:], dp.CRCs[oid])
		buf.Write(c[:])
	}
	var large []uint64
	for _, oid := range oids {
		off := dp.Offsets[oid]
		if off < 0x80000000 {
			binary.BigEndian.PutUint32(v[:], uint32(off))
			buf.Write(v[:])
			continue
		}
		binary.BigEndian.PutUint32(v[:], uint32(0x80000000|len(large)))
		buf.Write(v[:])
		large = append(large, off)
	}
	var big [8]byte
	for _, off := range large {
		binary.BigEndian.PutUint64(big[:], off)
		buf.Write(big[:])
	}
	// The pack-checksum field mirrors the pack's trailing checksum (the
	// same bytes the pack is named by), then the idx closes with its own
	// digest over everything above.
	buf.Write(packBytes[len(packBytes)-algo.New().Size():])
	idxSum := algo.New()
	idxSum.Write(buf.Bytes())
	buf.Write(idxSum.Sum(nil))
	return buf.Bytes(), nil
}
