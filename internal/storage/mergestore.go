package storage

import (
	"github.com/banyan-vcs/banyan/internal/merge"
	"github.com/banyan-vcs/banyan/internal/model"
)

// mergeStore is one repo's object plane as the tree-merge engine's store
// (merge.Store): trees are read and written through the repo's TreeStore,
// blob writes land in the synthetic-object layer.
type mergeStore struct {
	model.TreeStore
	objects *ObjectService
	repo    string
}

func (m *mergeStore) PutBlob(data []byte) model.OID {
	oid := (&model.Blob{Content: data}).OID(m.objects.Algo)
	m.objects.PutSynthetic(m.repo, oid, model.BlobType, data)
	return oid
}

var _ merge.Store = (*mergeStore)(nil)

// MergeStoreFor is the merge.Store over one repo's object plane — the one
// every tree-merge caller uses (service sync and merge requests, gitwire
// convergence, gitaly operations).
func (s *ObjectService) MergeStoreFor(repo string) merge.Store {
	return &mergeStore{TreeStore: s.TreeStoreFor(repo), objects: s, repo: repo}
}
