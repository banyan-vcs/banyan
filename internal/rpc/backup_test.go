package rpc

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// TestMetaBackupRefusals (T276): POST /api/v1/meta/backup answers 409
// CONFLICT for the two refusals the contract names — a path that exists,
// never overwritten, and a metadata plane that is not SQLite — where both
// used to answer 500 INTERNAL. The first ask writes the file.
func TestMetaBackupRefusals(t *testing.T) {
	dir := t.TempDir()
	ms, err := meta.NewSQLiteMetaStore(filepath.Join(dir, "meta.db"))
	require.NoError(t, err)
	t.Cleanup(func() { ms.Close() })
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(dir), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	s := NewServer(ms, objects, model.SHA1)
	mux := http.NewServeMux()
	s.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	backup := func(url, path string) (int, string) {
		resp := apiAs(t, url, http.MethodPost, "/api/v1/meta/backup", "boss", map[string]string{"path": path})
		defer resp.Body.Close()
		var out struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return resp.StatusCode, out.Error.Code + ": " + out.Error.Message
	}

	snap := filepath.Join(dir, "snap.db")
	code, _ := backup(hs.URL, snap)
	require.Equal(t, http.StatusOK, code)
	_, err = os.Stat(snap)
	require.NoError(t, err, "the snapshot is on disk")
	code, body := backup(hs.URL, snap)
	assert.Equal(t, http.StatusConflict, code, body)
	assert.Contains(t, body, "CONFLICT_BACKUP_PATH")
	assert.Contains(t, body, "already exists")

	// A metadata plane that is not SQLite keeps no in-process backup: the
	// development plane's in-memory store, which has no Backup at all.
	mem := meta.NewMemoryMetaStore()
	plain := NewServer(mem, storage.NewObjectService(mem, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "t1", Local: true}}, model.SHA1), model.SHA1)
	mux2 := http.NewServeMux()
	plain.Register(mux2)
	hs2 := httptest.NewServer(mux2)
	t.Cleanup(hs2.Close)
	code, body = backup(hs2.URL, filepath.Join(dir, "never.db"))
	assert.Equal(t, http.StatusConflict, code, body)
	assert.Contains(t, body, "CONFLICT: ")
	assert.Contains(t, body, "does not support in-process backup")
	_, err = os.Stat(filepath.Join(dir, "never.db"))
	assert.True(t, os.IsNotExist(err), "nothing was written")
}
