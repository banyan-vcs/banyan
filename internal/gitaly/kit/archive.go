package kit

import (
	"archive/zip"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/banyan-vcs/banyan/internal/gitalypb"
	"github.com/banyan-vcs/banyan/internal/model"
)

// renderArchive writes the archive bytes for one commit to w — the shared
// core of GetArchive and SSHUploadArchive's wire renderer (no path
// scoping: the upload-archive protocol archives whole trees).
func (s *Base) RenderArchive(ctx context.Context, name string,
	format gitalypb.GetArchiveRequest_Format, commitID, prefix string, w io.Writer) error {
	commitOID, err := s.ResolveRevision(ctx, name, commitID)
	if err != nil {
		return status.Errorf(codes.InvalidArgument, "gitaly: invalid commitId: %s", commitID)
	}
	rec, err := s.CommitRecord(ctx, name, commitOID)
	if err != nil {
		return status.Error(codes.InvalidArgument, "gitaly: invalid commitId")
	}
	entries, err := s.CollectArchiveEntries(ctx, name, rec.Tree, "", false, nil)
	if err != nil {
		return status.Error(codes.Internal, err.Error())
	}
	when := time.Unix(rec.When, 0).UTC()
	switch format {
	case gitalypb.GetArchiveRequest_ZIP:
		return WriteZipArchive(ctx, w, entries, prefix, when, name, s)
	case gitalypb.GetArchiveRequest_TAR_GZ:
		zw := gzip.NewWriter(w)
		zw.Header.OS = 3 // gzip -n matches git's compressor byte for byte
		if err := WriteTarArchive(ctx, zw, entries, prefix, when, commitOID, name, s); err != nil {
			return err
		}
		return zw.Close()
	default:
		return WriteTarArchive(ctx, w, entries, prefix, when, commitOID, name, s)
	}
}

// archiveEntry is one member of the snapshot: a file blob, a symlink, a
// directory marker or a gitlink (submodule pointer, presented as a
// directory like git does).
type archiveEntry struct {
	path  string // relative to the archive root, no leading prefix
	isDir bool
	mode  string // tree-entry mode ("" for synthesized directory markers)
	oid   model.OID
}

// collectArchiveEntries walks the tree depth-first in git's order. With
// elide the walk starts at the sub-tree root (paths relative to it);
// otherwise the sub-tree keeps its path prefix, matching `git archive
// <commit> -- <path>` pathspec behavior.
func (s *Base) CollectArchiveEntries(ctx context.Context, repo string, treeOID model.OID, base string, elide bool, excludes []string) ([]archiveEntry, error) {
	lookup := s.Objects.Lookup(repo)
	excluded := func(path string) bool {
		for _, ex := range excludes {
			if path == ex || strings.HasPrefix(path, ex+"/") {
				return true
			}
		}
		return false
	}
	var out []archiveEntry
	var walk func(tree model.OID, prefix string) error
	walk = func(tree model.OID, prefix string) error {
		t, err := lookup.Tree(tree)
		if err != nil {
			return nil // unreadable subtree: archive what is readable
		}
		for _, e := range t.Entries {
			path := prefix + e.Name
			if excluded(path) {
				continue
			}
			switch {
			case e.IsDir:
				out = append(out, archiveEntry{path: path + "/", isDir: true})
				if err := walk(e.Target, path+"/"); err != nil {
					return err
				}
			case e.Mode == "160000":
				out = append(out, archiveEntry{path: path + "/", isDir: true, mode: e.Mode, oid: e.Target})
			case e.Mode == "120000":
				out = append(out, archiveEntry{path: path, mode: e.Mode, oid: e.Target})
			default:
				out = append(out, archiveEntry{path: path, mode: e.Mode, oid: e.Target})
			}
		}
		return nil
	}
	if err := walk(treeOID, ""); err != nil {
		return nil, err
	}
	if !elide {
		// Pathspec form keeps the sub-tree's own path in member names.
		if base != "" {
			for i := range out {
				out[i].path = base + strings.TrimPrefix(out[i].path, "")
			}
		}
	}
	return out, nil
}

// ---- tar writer: git archive-tar.c byte layout ----

const tarRecordSize = 512
const TarBlockSize = 10240 // git's blocking factor 20

type tarWriter struct {
	w       io.Writer
	written int
}

func (t *tarWriter) write(p []byte) error {
	n, err := t.w.Write(p)
	t.written += n
	return err
}

// octal renders n as a fixed-width zero-padded octal string with a trailing
// NUL, the shape xsnprintf("%0<width>o") leaves in the header field.
func octal(n int64, width int) []byte {
	s := fmt.Sprintf("%0*o", width, n)
	if len(s) > width { // overflow: git's xsnprintf would abort; clamp
		s = strings.Repeat("7", width)
	}
	return append([]byte(s), 0)
}

func (t *tarWriter) header(name string, mode int64, size int64, mtime int64, typeflag byte, linkname string) error {
	h := make([]byte, tarRecordSize)
	if len(name) > 100 {
		// ustar split: the last '/' that leaves a ≤155 prefix and a ≤100
		// name (get_path_prefix, archive-tar.c). Longer names are not
		// served — git would fall back to a pax path record.
		split := -1
		top := 155
		if len(name)-1 < top {
			top = len(name) - 1
		}
		for i := top; i >= 1 && i >= len(name)-101; i-- {
			if name[i] == '/' {
				split = i
				break
			}
		}
		if split < 0 || len(name)-split-1 > 100 {
			return fmt.Errorf("gitaly: archive path too long for ustar: %s", name)
		}
		copy(h[345:], name[:split])
		copy(h[0:], name[split+1:])
	} else {
		copy(h[0:], name)
	}
	copy(h[100:], octal(mode, 7))
	copy(h[108:], []byte("0000000\x00")) // uid
	copy(h[116:], []byte("0000000\x00")) // gid
	copy(h[124:], octal(size, 11))
	copy(h[136:], octal(mtime, 11))
	for i := 148; i < 156; i++ {
		h[i] = ' '
	}
	h[156] = typeflag
	if linkname != "" {
		copy(h[157:], linkname)
	}
	copy(h[257:], "ustar\x00")
	copy(h[263:], "00")
	copy(h[265:], "root")                // uname
	copy(h[297:], "root")                // gname
	copy(h[329:], []byte("0000000\x00")) // devmajor
	copy(h[337:], []byte("0000000\x00")) // devminor
	var chksum int
	for _, b := range h {
		chksum += int(b)
	}
	copy(h[148:], octal(int64(chksum), 7)) // 7 octal digits + NUL, git's %07o
	return t.write(h)
}

func (t *tarWriter) data(p []byte) error {
	if err := t.write(p); err != nil {
		return err
	}
	if pad := tarRecordSize - len(p)%tarRecordSize; pad != tarRecordSize {
		return t.write(make([]byte, pad))
	}
	return nil
}

// entryTarMode maps a tree-entry mode onto the archived file mode with git's
// tar_umask (002) applied, archive-tar.c write_tar_entry.
func entryTarMode(e archiveEntry) int64 {
	if e.isDir {
		return 0o775 // (mode | 0777) & ~002
	}
	m := ModeValue(e.mode)
	switch {
	case e.mode == "120000":
		return 0o777 // symlink: mode |= 0777
	case m&0o111 != 0:
		return 0o775 // executable: (mode | 0777) & ~002
	default:
		return 0o664 // regular: (mode | 0666) & ~002
	}
}

func WriteTarArchive(ctx context.Context, w io.Writer, entries []archiveEntry, prefix string, when time.Time, commitOID model.OID, repo string, b *Base) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t := &tarWriter{w: w}
	// pax_global_header carries the commit id as a pax comment record, the
	// same "52 comment=<oid>\n" body git emits.
	pax := fmt.Sprintf("52 comment=%s\n", commitOID)
	if err := t.header("pax_global_header", 0o666, int64(len(pax)), when.Unix(), 'g', ""); err != nil {
		return err
	}
	if err := t.data([]byte(pax)); err != nil {
		return err
	}
	full := func(path string) string {
		if prefix == "" {
			return path
		}
		return strings.TrimSuffix(prefix, "/") + "/" + path
	}
	if prefix != "" {
		root := strings.TrimSuffix(prefix, "/") + "/"
		if err := t.header(root, entryTarMode(archiveEntry{isDir: true}), 0, when.Unix(), '5', ""); err != nil {
			return err
		}
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := full(e.path)
		mode := entryTarMode(e)
		switch {
		case e.isDir:
			if err := t.header(name, mode, 0, when.Unix(), '5', ""); err != nil {
				return err
			}
		case e.mode == "120000":
			_, raw, err := b.Objects.Raw(ctx, repo, e.oid)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				continue
			}
			if err := t.header(name, mode, 0, when.Unix(), '2', string(raw)); err != nil {
				return err
			}
		default:
			typ, blob, err := b.Objects.Raw(ctx, repo, e.oid)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				continue
			}
			if typ != model.BlobType {
				continue
			}
			if err := t.header(name, mode, int64(len(blob)), when.Unix(), '0', ""); err != nil {
				return err
			}
			if err := t.data(blob); err != nil {
				return err
			}
		}
	}
	// Two zero blocks end the archive; pad the stream to git's record size.
	if err := t.write(make([]byte, 2*tarRecordSize)); err != nil {
		return err
	}
	if pad := TarBlockSize - t.written%TarBlockSize; pad != TarBlockSize {
		return t.write(make([]byte, pad))
	}
	return nil
}

// ---- zip writer: entry-level git semantics on the standard library ----

func WriteZipArchive(ctx context.Context, w io.Writer, entries []archiveEntry, prefix string, when time.Time, repo string, b *Base) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	zw := zip.NewWriter(w)
	full := func(path string) string {
		if prefix == "" {
			return path
		}
		return strings.TrimSuffix(prefix, "/") + "/" + path
	}
	if prefix != "" {
		root := strings.TrimSuffix(prefix, "/") + "/"
		fh := &zip.FileHeader{Name: root, Modified: when, Method: zip.Store}
		fh.SetMode(0o755 | 0x80000000) // ModeDir
		if _, err := zw.CreateHeader(fh); err != nil {
			return err
		}
	}
	for _, e := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := full(e.path)
		switch {
		case e.isDir:
			fh := &zip.FileHeader{Name: name, Modified: when, Method: zip.Store}
			fh.SetMode(0o755 | 0x80000000)
			if _, err := zw.CreateHeader(fh); err != nil {
				return err
			}
		case e.mode == "120000":
			_, raw, err := b.Objects.Raw(ctx, repo, e.oid)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				continue
			}
			fh := &zip.FileHeader{Name: name, Modified: when, Method: zip.Deflate}
			fh.SetMode(0o777 | 0x80000000 | 0xa00000) // ModeSymlink
			fw, err := zw.CreateHeader(fh)
			if err != nil {
				return err
			}
			if _, err := fw.Write(raw); err != nil {
				return err
			}
		default:
			_, data, err := b.Objects.Raw(ctx, repo, e.oid)
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				continue
			}
			fh := &zip.FileHeader{Name: name, Modified: when, Method: zip.Deflate}
			if ModeValue(e.mode)&0o111 != 0 {
				fh.SetMode(0o755)
			} else {
				fh.SetMode(0o644)
			}
			fw, err := zw.CreateHeader(fh)
			if err != nil {
				return err
			}
			if _, err := fw.Write(data); err != nil {
				return err
			}
		}
	}
	return zw.Close()
}
