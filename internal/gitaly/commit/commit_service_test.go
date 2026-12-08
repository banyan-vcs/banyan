package commit

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/banyan-vcs/banyan/internal/gitaly/kit"
	"github.com/banyan-vcs/banyan/internal/gitalypb"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/service"
	"github.com/banyan-vcs/banyan/internal/storage"
)

type fakeFindCommitsStream struct {
	grpc.ServerStream
	ctx     context.Context
	commits []*gitalypb.GitCommit
	sendErr error
}

func (f *fakeFindCommitsStream) Context() context.Context { return f.ctx }

func (f *fakeFindCommitsStream) Send(r *gitalypb.FindCommitsResponse) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	f.commits = append(f.commits, r.GetCommits()...)
	return nil
}

type fakeListCommitsStream struct {
	grpc.ServerStream
	ctx     context.Context
	commits []*gitalypb.GitCommit
	sendErr error
}

func (f *fakeListCommitsStream) Context() context.Context { return f.ctx }

func (f *fakeListCommitsStream) Send(r *gitalypb.ListCommitsResponse) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	f.commits = append(f.commits, r.GetCommits()...)
	return nil
}

type fakeCommitsByMessageStream struct {
	grpc.ServerStream
	ctx     context.Context
	commits []*gitalypb.GitCommit
	sendErr error
}

func (f *fakeCommitsByMessageStream) Context() context.Context { return f.ctx }

func (f *fakeCommitsByMessageStream) Send(r *gitalypb.CommitsByMessageResponse) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	f.commits = append(f.commits, r.GetCommits()...)
	return nil
}

func seedCommitRepo(t *testing.T) (*commitService, string, []model.OID) {
	t.Helper()
	ctx := context.Background()
	ms := meta.NewMemoryMetaStore()
	local := storage.NewLocalShardStore(t.TempDir())
	objects := storage.NewObjectService(ms, local, []storage.Node{{ID: "local-1", Local: true}}, model.SHA1)
	svc := service.New(ms, objects, model.SHA1)
	b := &kit.Base{
		Meta:    ms,
		Objects: objects,
		Algo:    model.SHA1,
		Svc:     svc,
		Opts:    kit.Options{StorageName: "default", ReportedVersion: kit.ProtoVersion},
		Git:     gitwire.NewServer(ms, objects, model.SHA1),
	}
	repo := "commit-unit"
	require.NoError(t, ms.CreateRepo(ctx, repo, model.SHA1))

	var heads []model.OID
	var base model.OID
	specs := []struct {
		path, body, msg string
		when            int64
	}{
		{"a.txt", "v1\n", "first commit\n", 1700000001},
		{"b.txt", "v1\n", "second alpha commit\n", 1700000002},
		{"a.txt", "v2\n", "third alpha commit\n", 1700000003},
	}
	for _, sp := range specs {
		oid := model.ObjectOID(model.BlobType, []byte(sp.body), model.SHA1)
		require.NoError(t, svc.PutObjects(ctx, repo, []service.PutObject{
			{OID: oid, Type: string(model.BlobType), Data: []byte(sp.body)},
		}))
		res, err := svc.CreateCommit(ctx, service.CommitRequest{
			Repo:    repo,
			Branch:  "main",
			Base:    base,
			Message: sp.msg,
			Author:  &service.Identity{Name: "Alice", Email: "alice@example.com"},
			When:    time.Unix(sp.when, 0).Unix(),
			Changes: []service.Change{{Path: sp.path, Blob: oid}},
		})
		require.NoError(t, err)
		base = res.Head
		heads = append(heads, res.Head)
	}
	return &commitService{Base: b}, repo, heads
}

func TestFindCommitsGitCommitError(t *testing.T) {
	cs, repo, heads := seedCommitRepo(t)
	ctx := context.Background()
	repoPB := &gitalypb.Repository{StorageName: "default", RelativePath: repo}

	// Prime the commit-info index for heads[0] so WalkParents visits it via
	// CommitRecord, then corrupt the raw commit bytes so GitCommit fails.
	_, err := cs.Objects.CommitInfo(repo, heads[0])
	require.NoError(t, err)
	cs.Objects.PutSynthetic(repo, heads[0], model.CommitType, []byte("corrupt commit bytes"))

	stream := &fakeFindCommitsStream{ctx: ctx}
	err = cs.FindCommits(&gitalypb.FindCommitsRequest{
		Repository: repoPB,
		Revision:   []byte("main"),
	}, stream)
	require.Error(t, err, "FindCommits must not silently skip a commit whose GitCommit fails")
	assert.Equal(t, codes.Internal, status.Code(err))
}

func TestCommitWalkPaginationAndSendError(t *testing.T) {
	cs, repo, heads := seedCommitRepo(t)
	ctx := context.Background()
	repoPB := &gitalypb.Repository{StorageName: "default", RelativePath: repo}

	t.Run("ListCommits pagination", func(t *testing.T) {
		stream := &fakeListCommitsStream{ctx: ctx}
		err := cs.ListCommits(&gitalypb.ListCommitsRequest{
			Repository: repoPB,
			Revisions:  []string{"main"},
			PaginationParams: &gitalypb.PaginationParameter{
				Limit:     1,
				PageToken: "1",
			},
		}, stream)
		require.NoError(t, err)
		require.Len(t, stream.commits, 1)
		assert.Equal(t, heads[1].String(), stream.commits[0].GetId())
	})

	t.Run("FindCommits path filter and pagination", func(t *testing.T) {
		stream := &fakeFindCommitsStream{ctx: ctx}
		err := cs.FindCommits(&gitalypb.FindCommitsRequest{
			Repository: repoPB,
			Revision:   []byte("main"),
			Paths:      [][]byte{[]byte("a.txt")},
			Offset:     1,
			Limit:      1,
		}, stream)
		require.NoError(t, err)
		require.Len(t, stream.commits, 1)
		assert.Equal(t, heads[0].String(), stream.commits[0].GetId())
	})

	t.Run("CommitsByMessage query pagination and send error", func(t *testing.T) {
		stream := &fakeCommitsByMessageStream{ctx: ctx}
		err := cs.CommitsByMessage(&gitalypb.CommitsByMessageRequest{
			Repository: repoPB,
			Revision:   []byte("main"),
			Query:      "alpha",
			Offset:     1,
			Limit:      1,
		}, stream)
		require.NoError(t, err)
		require.Len(t, stream.commits, 1)
		assert.Equal(t, heads[1].String(), stream.commits[0].GetId())

		wantErr := errors.New("stream send boom")
		failStream := &fakeCommitsByMessageStream{ctx: ctx, sendErr: wantErr}
		err = cs.CommitsByMessage(&gitalypb.CommitsByMessageRequest{
			Repository: repoPB,
			Revision:   []byte("main"),
			Query:      "alpha",
		}, failStream)
		require.ErrorIs(t, err, wantErr)
	})
}
