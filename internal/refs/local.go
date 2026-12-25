package refs

import (
	"context"
	"time"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// The fleet sweep for a process that holds the warehouse itself — the
// all-in-one role (docs/storage/distribution.md §5). On refs the sweep asks
// every node over the wire; here there is one node and it is this process,
// so the sweep asks the store in-process, and the node is up exactly as
// long as the process is.

// localWarehouse answers in-process what the sweep would ask a storage node
// over HTTP: the store's own methods — the storage role's handlers without
// the request.
type localWarehouse struct {
	local *storage.LocalShardStore
}

var _ NodeAPI = (*localWarehouse)(nil)

func (w *localWarehouse) ListKeys(context.Context) ([]string, error) {
	return w.local.ListKeys()
}

func (w *localWarehouse) ListRepoPacks(_ context.Context, key string) ([]storage.NodePackEntry, error) {
	return w.local.ListRepoPacks(key)
}

func (w *localWarehouse) DeleteRepo(_ context.Context, key string) error {
	return w.local.DeleteRepo(key)
}

func (w *localWarehouse) DeletePack(_ context.Context, key string, oid model.OID) error {
	w.local.DeletePack(key, oid) // as the node answers: what is gone is gone
	return nil
}

func (w *localWarehouse) BuildIdx(_ context.Context, key string, oid model.OID) ([]byte, error) {
	return w.local.BuildIdx(key, oid)
}

func (w *localWarehouse) CleanTmp(_ context.Context, key string, minAge time.Duration) (int, int64, error) {
	return w.local.CleanTmp(key, minAge)
}

// NewLocalSweeper is the sweep of the all-in-one role: this server's
// reconciler over ms, with the warehouse this process holds (local) as its
// one node. nodeID is what the gateway front writes into the pack rows, so
// the sweep can tell a registered holder from an orphan; the node is pinned
// healthy for the life of the process. Call RunSweep for the loop and
// MountSweep for the manual endpoint. The reconciler's own loop has nothing
// to do here — one node holds everything — and is not started.
func NewLocalSweeper(ms meta.MetaStore, local *storage.LocalShardStore, nodeID string, opt Options) *Server {
	opt.DefaultReplicas = 1 // one node holds everything
	srv := NewServer(ms, opt)
	srv.Health.Pin(nodeID, "local")
	srv.Recon.Local = &localWarehouse{local: local}
	return srv
}
