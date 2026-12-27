package storage

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/model"
)

// A storage key's directory goes away between writes, never under one
// (T247): the local store keeps a read-write lock per key — every write
// holds it shared, DeleteRepo and RenameRepo exclusive.

// gatedStore lands one real pack under the key "r", its idx beside it, and
// answers the store, the pack's id and the two byte slices.
func gatedStore(t *testing.T) (*LocalShardStore, model.OID, []byte, []byte) {
	t.Helper()
	raw := smallPack(t, "gate")
	_, sum, ok, err := SpoolVerifiedCopy(io.Discard, bytes.NewReader(raw), model.SHA1)
	require.NoError(t, err)
	require.True(t, ok)
	oid := model.OID(sum)
	l := NewLocalShardStore(t.TempDir())
	require.NoError(t, l.PutPack("r", oid, raw, nil))
	idx, err := l.BuildIdx("r", oid)
	require.NoError(t, err)
	return l, oid, raw, idx
}

// TestARemovalWaitsForTheWriteInFlight: with a write holding the key, a
// removal does not start walking the tree; the write released, the
// directory is gone.
func TestARemovalWaitsForTheWriteInFlight(t *testing.T) {
	l, oid, _, _ := gatedStore(t)
	g := l.gate("r")
	g.RLock() // a write in flight: the warm-up landing its pack
	done := make(chan error, 1)
	go func() { done <- l.DeleteRepo("r") }()
	select {
	case err := <-done:
		g.RUnlock()
		t.Fatalf("the removal ran under a write: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if _, err := os.Stat(l.packPath("r", oid)); err != nil {
		t.Fatalf("the pack went away under the write: %v", err)
	}
	g.RUnlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(l.Root, "r")); !os.IsNotExist(err) {
		t.Fatalf("the directory survived its removal: %v", err)
	}
}

// TestARenameWaitsForTheWriteInFlight: the same hold for a rename — the
// directory moves only once the write under it has landed.
func TestARenameWaitsForTheWriteInFlight(t *testing.T) {
	l, oid, _, _ := gatedStore(t)
	g := l.gate("r")
	g.RLock()
	done := make(chan error, 1)
	go func() { done <- l.RenameRepo("r", "s") }()
	select {
	case err := <-done:
		g.RUnlock()
		t.Fatalf("the rename ran under a write: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	g.RUnlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(l.packPath("s", oid)); err != nil {
		t.Fatalf("the directory did not move: %v", err)
	}
}

// TestEveryWriteWaitsForTheRemoval: with the key held the way a removal
// holds it, no write under the key starts; released, each one lands. The
// table is every write a key's directory takes.
func TestEveryWriteWaitsForTheRemoval(t *testing.T) {
	opener := func(raw []byte) func() (io.ReadCloser, error) {
		return func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(raw)), nil }
	}
	writes := []struct {
		name  string
		write func(l *LocalShardStore, oid model.OID, raw, idx []byte) error
	}{
		{"PutPack", func(l *LocalShardStore, oid model.OID, raw, _ []byte) error {
			return l.PutPack("r", oid, raw, nil)
		}},
		{"PutPackStream", func(l *LocalShardStore, oid model.OID, raw, _ []byte) error {
			return l.PutPackStream("r", oid, int64(len(raw)), opener(raw), nil)
		}},
		{"ReceivePack", func(l *LocalShardStore, oid model.OID, raw, _ []byte) error {
			return l.ReceivePack("r", oid, int64(len(raw)), bytes.NewReader(raw), nil)
		}},
		{"ReceiveIdx", func(l *LocalShardStore, oid model.OID, _, idx []byte) error {
			return l.ReceiveIdx("r", oid, int64(len(idx)), bytes.NewReader(idx))
		}},
		{"BuildIdx", func(l *LocalShardStore, oid model.OID, _, _ []byte) error {
			_, err := l.BuildIdx("r", oid)
			return err
		}},
		{"PutIdx", func(l *LocalShardStore, oid model.OID, _, idx []byte) error {
			return l.PutIdx("r", oid, idx)
		}},
		{"the backend's PutPackIdx", func(l *LocalShardStore, oid model.OID, _, idx []byte) error {
			return (&LocalBackend{Local: l, NodeID: "n1"}).PutPackIdx(context.Background(), "r", oid, nil, idx)
		}},
		{"DeletePack", func(l *LocalShardStore, oid model.OID, _, _ []byte) error {
			l.DeletePack("r", oid)
			return nil
		}},
		{"CleanTmp", func(l *LocalShardStore, _ model.OID, _, _ []byte) error {
			_, _, err := l.CleanTmp("r", 0)
			return err
		}},
	}
	for _, w := range writes {
		t.Run(w.name, func(t *testing.T) {
			l, oid, raw, idx := gatedStore(t)
			g := l.gate("r")
			g.Lock() // a removal in progress
			started := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				close(started)
				done <- w.write(l, oid, raw, idx)
			}()
			<-started
			select {
			case err := <-done:
				g.Unlock()
				t.Fatalf("the write ran under a removal: %v", err)
			case <-time.After(200 * time.Millisecond):
			}
			g.Unlock()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}
