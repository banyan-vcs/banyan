package gitalyrpc

import (
	"net"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/gitaly"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// gitalyEnv bundles a running banyan server plane and a gitaly gRPC frontend
// listening on an ephemeral loopback port.
type gitalyEnv struct {
	plane   *support.Server
	meta    meta.MetaStore
	objects *storage.ObjectService
	addr    string
	conn    *grpc.ClientConn
}

// startGitalyServer starts a gitaly.Server over an existing plane, registers
// shutdown on t.Cleanup, and returns the bound address and a dialed client
// connection authenticated with opts.Token.
func startGitalyServer(t *testing.T, ms meta.MetaStore, objects *storage.ObjectService, opts gitaly.Options) (string, *grpc.ClientConn) {
	t.Helper()
	gs := gitaly.NewServer(ms, objects, model.SHA1, opts)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	addr := lis.Addr().String()
	conn, err := gitaly.Dial(addr, opts.Token)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return addr, conn
}

// startGitaly boots a fresh banyan server plane and a gitaly frontend over it.
func startGitaly(t *testing.T, opts gitaly.Options) gitalyEnv {
	t.Helper()
	s, ms, objects := support.NewServerPlane(t)
	addr, conn := startGitalyServer(t, ms, objects, opts)
	return gitalyEnv{plane: s, meta: ms, objects: objects, addr: addr, conn: conn}
}
