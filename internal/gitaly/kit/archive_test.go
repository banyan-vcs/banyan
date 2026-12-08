package kit

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/gitalypb"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/service"
	"github.com/banyan-vcs/banyan/internal/storage"
)

type cancelOnFirstWrite struct {
	buf      bytes.Buffer
	cancel   context.CancelFunc
	canceled bool
}

func (w *cancelOnFirstWrite) Write(p []byte) (int, error) {
	if !w.canceled {
		w.canceled = true
		w.cancel()
	}
	return w.buf.Write(p)
}

func seedArchiveRepo(t *testing.T) (*Base, string, model.OID) {
	t.Helper()
	ctx := context.Background()
	ms := meta.NewMemoryMetaStore()
	local := storage.NewLocalShardStore(t.TempDir())
	objects := storage.NewObjectService(ms, local, []storage.Node{{ID: "local-1", Local: true}}, model.SHA1)
	svc := service.New(ms, objects, model.SHA1)
	b := &Base{
		Meta:    ms,
		Objects: objects,
		Algo:    model.SHA1,
		Svc:     svc,
		Opts:    Options{StorageName: "default", ReportedVersion: ProtoVersion},
		Git:     gitwire.NewServer(ms, objects, model.SHA1),
	}
	repo := "arch-ctx"
	require.NoError(t, ms.CreateRepo(ctx, repo, model.SHA1))

	// Make blobA incompressible and larger than zip.Writer's 4 KiB bufio
	// buffer so the first entry flushes to the underlying writer before the
	// second entry is read.
	blobA := make([]byte, 16<<10)
	var x uint32 = 0x12345678
	for i := range blobA {
		x = x*1664525 + 1013904223
		blobA[i] = byte(x >> 24)
	}
	blobB := []byte("file b contents\n")
	link := []byte("a.txt")
	oidA := model.ObjectOID(model.BlobType, blobA, model.SHA1)
	oidB := model.ObjectOID(model.BlobType, blobB, model.SHA1)
	oidL := model.ObjectOID(model.BlobType, link, model.SHA1)
	require.NoError(t, svc.PutObjects(ctx, repo, []service.PutObject{
		{OID: oidA, Type: string(model.BlobType), Data: blobA},
		{OID: oidB, Type: string(model.BlobType), Data: blobB},
		{OID: oidL, Type: string(model.BlobType), Data: link},
	}))
	res, err := svc.CreateCommit(ctx, service.CommitRequest{
		Repo:    repo,
		Branch:  "main",
		Message: "seed\n",
		Author:  &service.Identity{Name: "test", Email: "test@example.com"},
		When:    time.Unix(1700000000, 0).Unix(),
		Changes: []service.Change{
			{Path: "a.txt", Blob: oidA, Mode: "100644"},
			{Path: "b.txt", Blob: oidB, Mode: "100644"},
			{Path: "link.txt", Blob: oidL, Mode: "120000"},
		},
	})
	require.NoError(t, err)
	return b, repo, res.Head
}

func TestRenderArchiveAbortsOnCancel(t *testing.T) {
	b, repo, head := seedArchiveRepo(t)
	formats := []struct {
		name   string
		format gitalypb.GetArchiveRequest_Format
	}{
		{"tar", gitalypb.GetArchiveRequest_TAR},
		{"zip", gitalypb.GetArchiveRequest_ZIP},
	}
	for _, tc := range formats {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			w := &cancelOnFirstWrite{cancel: cancel}
			err := b.RenderArchive(ctx, repo, tc.format, head.String(), "proj", w)
			require.ErrorIs(t, err, context.Canceled,
				"archive writer must abort once caller context is canceled")
		})
	}
}

func TestWriteArchiveCanceledContext(t *testing.T) {
	b, repo, head := seedArchiveRepo(t)
	rec, err := b.CommitRecord(context.Background(), repo, head)
	require.NoError(t, err)
	entries, err := b.CollectArchiveEntries(context.Background(), repo, rec.Tree, "", false, nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var tarBuf bytes.Buffer
	err = WriteTarArchive(ctx, &tarBuf, entries, "proj", time.Unix(1700000000, 0).UTC(), head, repo, b)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, tarBuf.Len())

	var zipBuf bytes.Buffer
	err = WriteZipArchive(ctx, &zipBuf, entries, "proj", time.Unix(1700000000, 0).UTC(), repo, b)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, zipBuf.Len())
}
