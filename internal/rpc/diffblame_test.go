package rpc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
)

type stubDiffBlame struct{}

func (stubDiffBlame) DiffText(_ context.Context, repo, from, to, path string) (string, error) {
	return "diff:" + repo + ":" + from + ".." + to + ":" + path, nil
}

func (stubDiffBlame) BlameText(_ context.Context, repo, rev, path string) (string, error) {
	return "blame:" + repo + ":" + rev + ":" + path, nil
}

func TestDiffBlameInjection(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	s := NewServer(ms, objects, model.SHA1)
	mux := http.NewServeMux()
	s.Register(mux)

	for _, url := range []string{
		"/api/v1/diff?repo=r&from=a&to=b",
		"/api/v1/blame?repo=r&rev=main&path=f.txt",
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))
		assert.Equal(t, http.StatusNotImplemented, rec.Code, url)
	}

	s.DiffBlame = stubDiffBlame{}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/diff?repo=r&from=a&to=b&path=x", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "diff:r:a..b:x", rec.Body.String())

	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/blame?repo=r&rev=main&path=f.txt", nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "blame:r:main:f.txt", rec.Body.String())
}
