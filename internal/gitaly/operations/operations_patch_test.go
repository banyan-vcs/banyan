package operations

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/banyan-vcs/banyan/internal/gitalypb"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/service"
)

type fakeApplyPatchStream struct {
	grpc.ServerStream
	ctx      context.Context
	msgs     []*gitalypb.UserApplyPatchRequest
	idx      int
	finalErr error
	resp     *gitalypb.UserApplyPatchResponse
}

func (f *fakeApplyPatchStream) Context() context.Context { return f.ctx }

func (f *fakeApplyPatchStream) Recv() (*gitalypb.UserApplyPatchRequest, error) {
	if f.idx < len(f.msgs) {
		m := f.msgs[f.idx]
		f.idx++
		return m, nil
	}
	return nil, f.finalErr
}

func (f *fakeApplyPatchStream) SendAndClose(r *gitalypb.UserApplyPatchResponse) error {
	f.resp = r
	return nil
}

func TestUserApplyPatchStreamRecvError(t *testing.T) {
	base, _, svc, _ := startServer(t)
	ctx := context.Background()

	repoName := "patch-recv-err"
	require.NoError(t, svc.Meta.CreateRepo(ctx, repoName, model.SHA1))
	blob := model.ObjectOID(model.BlobType, []byte("hello\n"), model.SHA1)
	require.NoError(t, svc.PutObjects(ctx, repoName, []service.PutObject{
		{OID: blob, Type: "blob", Data: []byte("hello\n")},
	}))
	seed, err := svc.CreateCommit(ctx, service.CommitRequest{
		Repo:    repoName,
		Branch:  "main",
		Message: "seed\n",
		Changes: []service.Change{{Path: "hello.txt", Blob: blob}},
	})
	require.NoError(t, err)

	patch := "From 0000000000000000000000000000000000000000 Mon Sep 17 00:00:00 2001\n" +
		"From: Alice <alice@example.com>\n" +
		"Date: Mon, 1 Jan 2024 00:00:00 +0000\n" +
		"Subject: [PATCH] add note\n" +
		"\n" +
		"---\n" +
		"diff --git a/note.txt b/note.txt\n" +
		"new file mode 100644\n" +
		"--- /dev/null\n" +
		"+++ b/note.txt\n" +
		"@@ -0,0 +1 @@\n" +
		"+first patch\n"

	recvErr := status.Error(codes.Canceled, "client disconnected mid-stream")
	stream := &fakeApplyPatchStream{
		ctx: ctx,
		msgs: []*gitalypb.UserApplyPatchRequest{
			{
				UserApplyPatchRequestPayload: &gitalypb.UserApplyPatchRequest_Header_{
					Header: &gitalypb.UserApplyPatchRequest_Header{
						Repository:   repoRef(repoName),
						TargetBranch: []byte("main"),
						User:         &gitalypb.User{Name: []byte("Alice"), Email: []byte("alice@example.com")},
						Timestamp:    timestamppb.New(time.Unix(1700000000, 0)),
					},
				},
			},
			{
				UserApplyPatchRequestPayload: &gitalypb.UserApplyPatchRequest_Patches{
					Patches: []byte(patch),
				},
			},
		},
		finalErr: recvErr,
	}

	op := &operationService{Base: base}
	err = op.UserApplyPatch(stream)
	require.Error(t, err, "non-EOF stream.Recv error must propagate, not be treated as EOF")
	assert.Equal(t, codes.Canceled, status.Code(err))
	assert.Nil(t, stream.resp, "must not send a response on recv error")

	adv, _, ok := op.branchState(ctx, repoName, "main")
	require.True(t, ok)
	assert.Equal(t, seed.Head, adv, "truncated patch series must not advance branch")
}
