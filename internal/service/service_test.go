package service

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// newService builds a full in-memory stack (meta + local shards + views).
func newService(t *testing.T) *Service {
	t.Helper()
	ms := meta.NewMemoryMetaStore()
	local := storage.NewLocalShardStore(t.TempDir())
	objects := storage.NewObjectService(ms, local, []storage.Node{{ID: "n1", Local: true}}, model.SHA1)
	return New(ms, objects, model.SHA1)
}

// commitRoot creates the repo, uploads the blobs and lands the first commit
// (path → content), returning the commit OID and its tree.
func commitRoot(t *testing.T, s *Service, repo string, files map[string]string) (model.OID, model.OID) {
	t.Helper()
	require.NoError(t, s.Meta.CreateRepo(context.Background(), repo, model.SHA1))
	putFiles(t, s, repo, files)
	res, err := s.CreateCommit(context.Background(), CommitRequest{
		Repo: repo, Base: "", Message: "seed",
		Changes: changesFor(files),
	})
	require.NoError(t, err, "seed commit 失败")
	return res.Head, res.Tree
}

func changesFor(files map[string]string) []Change {
	var cs []Change
	for path, content := range files {
		cs = append(cs, Change{Path: path, Blob: model.ObjectOID(model.BlobType, []byte(content), model.SHA1)})
	}
	return cs
}

// putFiles uploads the blobs referenced by a changes list.
func putFiles(t *testing.T, s *Service, repo string, files map[string]string) {
	t.Helper()
	objs := make([]PutObject, 0, len(files))
	for _, content := range files {
		raw := []byte(content)
		objs = append(objs, PutObject{OID: model.ObjectOID(model.BlobType, raw, model.SHA1), Type: "blob", Data: raw})
	}
	require.NoError(t, s.PutObjects(context.Background(), repo, objs))
}

// treeFiles walks a tree into path → blob content (test oracle).
func treeFiles(t *testing.T, s *Service, repo string, tree model.OID) map[string]string {
	t.Helper()
	out := map[string]string{}
	lookup := s.Objects.Lookup(repo)
	var walk func(oid model.OID, prefix string)
	walk = func(oid model.OID, prefix string) {
		tr, err := lookup.Tree(oid)
		require.NoError(t, err)
		for _, e := range tr.Entries {
			rel := e.Name
			if prefix != "" {
				rel = prefix + "/" + e.Name
			}
			if e.IsDir {
				walk(e.Target, rel)
				continue
			}
			b, err := lookup.Blob(e.Target)
			require.NoError(t, err)
			out[rel] = string(b)
		}
	}
	walk(tree, "")
	return out
}

func TestCreateCommitTreeRebuild(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	head1, tree := commitRoot(t, s, "r1", map[string]string{
		"README":            "readme-v1",
		"lib/a.txt":         "a-v1",
		"lib/nested/SHARED": "shared-v1",
		"docs/guide.md":     "guide",
	})

	// v2: modify, add (new nested dir), delete → empty dirs pruned (docs/ vanishes).
	putFiles(t, s, "r1", map[string]string{
		"lib/a.txt":     "a-v2",
		"top.txt":       "top",
		"new/dir/f.txt": "fresh",
	})
	head2, err := s.CreateCommit(ctx, CommitRequest{
		Repo: "r1", Base: head1, Message: "v2",
		Changes: []Change{
			{Path: "lib/a.txt", Blob: model.ObjectOID(model.BlobType, []byte("a-v2"), model.SHA1)},
			{Path: "top.txt", Blob: model.ObjectOID(model.BlobType, []byte("top"), model.SHA1)},
			{Path: "new/dir/f.txt", Blob: model.ObjectOID(model.BlobType, []byte("fresh"), model.SHA1)},
			{Path: "docs/guide.md", Delete: true},
		},
	})
	require.NoError(t, err, "第二次提交失败")

	assert.Equal(t, map[string]string{
		"README":            "readme-v1",
		"lib/a.txt":         "a-v2",
		"lib/nested/SHARED": "shared-v1",
		"top.txt":           "top",
		"new/dir/f.txt":     "fresh",
	}, treeFiles(t, s, "r1", head2.Tree), "重建树内容不符合预期（docs 空目录未剪枝或增删未生效）")

	// Parents/order: the commit's parent is the previous head, tree reachable.
	ci, err := s.Objects.CommitInfo("r1", head2.Head)
	require.NoError(t, err)
	require.Len(t, ci.Parents, 1)
	assert.Equal(t, head1, ci.Parents[0], "父提交应为 v1 head")
	assert.NotEqual(t, tree, head2.Tree, "树应已更新")
	_ = tree
}

func mustHead(t *testing.T, s *Service, repo string) model.OID {
	t.Helper()
	head, _, _, err := s.viewHead(context.Background(), repo, model.RootAnchor, "")
	require.NoError(t, err)
	return head
}

func TestFetchTreesDiff(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	files := map[string]string{"README": "v1", "lib/a.txt": "a", "lib/nested/s.txt": "s"}
	head1, tree1 := commitRoot(t, s, "r2", files)

	full, err := s.FetchTrees(ctx, FetchRequest{Repo: "r2"})
	require.NoError(t, err, "全量 fetch 失败")
	assert.Equal(t, head1, full.Head)
	assert.Equal(t, tree1, full.Tree)
	assert.Len(t, full.Blobs, 3, "全量应内联 3 个 blob")
	assert.GreaterOrEqual(t, len(full.Trees), 3, "README 根树 + lib + nested")

	// Change one file: diff fetch returns only the touched chain.
	putFiles(t, s, "r2", map[string]string{"lib/nested/s.txt": "s2"})
	head2, err := s.CreateCommit(ctx, CommitRequest{
		Repo: "r2", Base: head1, Message: "touch nested",
		Changes: []Change{{Path: "lib/nested/s.txt", Blob: model.ObjectOID(model.BlobType, []byte("s2"), model.SHA1)}},
	})
	require.NoError(t, err)

	diff, err := s.FetchTrees(ctx, FetchRequest{Repo: "r2", HaveTree: tree1})
	require.NoError(t, err, "增量 fetch 失败")
	assert.Equal(t, head2.Head, diff.Head)
	assert.False(t, diff.Full, "旧树可读时不应退化为全量")
	assert.Len(t, diff.Blobs, 1, "增量只应带 1 个新 blob")
	assert.Contains(t, diff.Blobs, string(model.ObjectOID(model.BlobType, []byte("s2"), model.SHA1)))
	assert.Len(t, diff.Trees, 3, "增量树 = 根 + lib + nested（README 链不变）")

	// Degradation: an unknown haveTree falls back to a full walk.
	weird, err := s.FetchTrees(ctx, FetchRequest{Repo: "r2", HaveTree: model.OID("0123456789012345678901234567890123456789")})
	require.NoError(t, err)
	assert.True(t, weird.Full, "未知 haveTree 应退化为全量")
	assert.Len(t, weird.Blobs, 3)
}

// TestFetchTreesSparseIncludesNestedDirs verifies cone semantics for sparse
// Paths: the filter applies only at the view root's top level, so nested
// directories inside an included top-level directory materialize in full
// (both full fetch and diff fetch), while excluded top-level directories do
// not.
func TestFetchTreesSparseIncludesNestedDirs(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	files := map[string]string{
		"README":             "root-file",
		"lib/a.txt":          "lib-a",
		"lib/nested/s.txt":   "lib-nested-s",
		"lib/nested/d/x.txt": "lib-deep-x",
		"docs/guide.md":      "docs-guide",
		"docs/sub/extra.md":  "docs-sub-extra",
	}
	head1, tree1 := commitRoot(t, s, "r-sparse", files)
	blobOID := func(content string) string {
		return string(model.ObjectOID(model.BlobType, []byte(content), model.SHA1))
	}

	full, err := s.FetchTrees(ctx, FetchRequest{Repo: "r-sparse", Paths: []string{"lib"}})
	require.NoError(t, err)
	assert.Contains(t, full.Blobs, blobOID("root-file"), "root-level file must materialize")
	assert.Contains(t, full.Blobs, blobOID("lib-a"), "direct child of included dir must materialize")
	assert.Contains(t, full.Blobs, blobOID("lib-nested-s"), "nested dir under included dir must materialize")
	assert.Contains(t, full.Blobs, blobOID("lib-deep-x"), "deeply nested dir under included dir must materialize")
	assert.NotContains(t, full.Blobs, blobOID("docs-guide"), "excluded top-level dir must be skipped")
	assert.NotContains(t, full.Blobs, blobOID("docs-sub-extra"), "nested files in excluded dir must be skipped")
	assert.Len(t, full.Blobs, 4)

	// Diff fetch with sparse Paths: new nested dir under lib materializes,
	// edits under excluded docs are skipped.
	putFiles(t, s, "r-sparse", map[string]string{
		"lib/added/deep/new.txt": "lib-added-new",
		"docs/changed.md":        "docs-changed",
	})
	_, err = s.CreateCommit(ctx, CommitRequest{
		Repo: "r-sparse", Base: head1, Message: "update both",
		Changes: changesFor(map[string]string{
			"lib/added/deep/new.txt": "lib-added-new",
			"docs/changed.md":        "docs-changed",
		}),
	})
	require.NoError(t, err)

	diff, err := s.FetchTrees(ctx, FetchRequest{Repo: "r-sparse", HaveTree: tree1, Paths: []string{"lib"}})
	require.NoError(t, err)
	assert.Contains(t, diff.Blobs, blobOID("lib-added-new"), "new nested dir under included dir must materialize on diff")
	assert.NotContains(t, diff.Blobs, blobOID("docs-changed"), "excluded top-level dir must be skipped on diff")
	assert.Len(t, diff.Blobs, 1)
}

func TestCreateCommitBaseMoved(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	files := map[string]string{"a": "1"}
	head1, _ := commitRoot(t, s, "r3", files)

	// A peer commits first; the stale client's base no longer matches.
	putFiles(t, s, "r3", map[string]string{"a": "2"})
	_, err := s.CreateCommit(ctx, CommitRequest{
		Repo: "r3", Base: head1, Message: "peer",
		Changes: []Change{{Path: "a", Blob: model.ObjectOID(model.BlobType, []byte("2"), model.SHA1)}},
	})
	require.NoError(t, err)

	putFiles(t, s, "r3", map[string]string{"a": "3"})
	_, err = s.CreateCommit(ctx, CommitRequest{
		Repo: "r3", Base: head1, Message: "stale",
		Changes: []Change{{Path: "a", Blob: model.ObjectOID(model.BlobType, []byte("3"), model.SHA1)}},
	})
	require.Error(t, err, "过期 base 必须被拒绝")
	var moved *ErrBaseMoved
	require.ErrorAs(t, err, &moved, "错误应为 ErrBaseMoved（CLI 据此映射 409/退出码 1）")

	code, _ := Translate(err)
	assert.Equal(t, "CONFLICT_BASE_MOVED", code)
}

func TestPutObjectsHashVerify(t *testing.T) {
	s := newService(t)
	require.NoError(t, s.Meta.CreateRepo(context.Background(), "r4", model.SHA1))
	oid := model.ObjectOID(model.BlobType, []byte("x"), model.SHA1)
	err := s.PutObjects(context.Background(), "r4", []PutObject{{OID: oid, Type: "blob", Data: []byte("y")}})
	require.Error(t, err, "内容与 OID 不符必须拒绝")
	code, _ := Translate(err)
	assert.Equal(t, "INVALID_ARG", code)
}

// A comment that is not there, or a reply named where a thread head is
// wanted, is the caller's mistake. It answered INTERNAL — a server fault
// in the envelope — until the CLI drove the route.
func TestTranslateCommentUnknown(t *testing.T) {
	code, _ := Translate(fmt.Errorf("%w: demo!1 c3", meta.ErrCommentUnknown))
	assert.Equal(t, "INVALID_ARG", code)
}

// A repository name that is taken, or one a rename retired, was picked by
// the caller. It answered INTERNAL — as plain text no table knew.
func TestTranslateTakenRepoName(t *testing.T) {
	code, _ := Translate(fmt.Errorf("%w: demo", meta.ErrRepoExists))
	assert.Equal(t, "CONFLICT_REPO_NAME", code)
	code, _ = Translate(fmt.Errorf("%w: old was renamed to new", meta.ErrRepoRenamedAway))
	assert.Equal(t, "CONFLICT_REPO_NAME", code)
}

// A rename fence over the name is a state that passes: the write is a
// conflict to retry. It answered INTERNAL.
func TestTranslateRenameFence(t *testing.T) {
	code, _ := Translate(fmt.Errorf("%w: demo", meta.ErrRepoRenaming))
	assert.Equal(t, "CONFLICT_REPO_RENAMING", code)
}

// A removal that names no entry of the base is the caller's mistake. It
// was dropped in silence, and the commit landed empty.
func TestCreateCommitRefusesAbsentRemoval(t *testing.T) {
	s := newService(t)
	ctx := context.Background()
	head1, _ := commitRoot(t, s, "r5", map[string]string{"README": "v1", "lib/a.txt": "a", "lib/nested/s.txt": "s"})

	for _, path := range []string{"nope", "lib/nope", "lib/a.txt/under", "lib/nested/s.txt/deeper.txt"} {
		_, err := s.CreateCommit(ctx, CommitRequest{
			Repo: "r5", Base: head1, Message: "rm " + path,
			Changes: []Change{{Path: path, Delete: true}},
		})
		var bad *ErrInvalidArg
		require.ErrorAs(t, err, &bad, "%s", path)
		assert.Equal(t, "change "+path+": no such path", bad.Reason)
		code, _ := Translate(err)
		assert.Equal(t, "INVALID_ARG", code)
	}

	// Nothing landed: no commit was published over the one that stands.
	tip, err := s.Views.RootTip(ctx, "r5", "main")
	require.NoError(t, err)
	assert.Equal(t, head1, tip)

	// What is there goes: a file, a directory with it, and a nested one.
	head2, err := s.CreateCommit(ctx, CommitRequest{
		Repo: "r5", Base: head1, Message: "real removals",
		Changes: []Change{{Path: "lib/nested", Delete: true}, {Path: "README", Delete: true}},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"lib/a.txt": "a"}, treeFiles(t, s, "r5", head2.Tree))
}
