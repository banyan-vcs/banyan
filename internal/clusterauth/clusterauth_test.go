package clusterauth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSignStampsAndStandsAside(t *testing.T) {
	req, err := http.NewRequest(http.MethodGet, "http://refs/internal/x", nil)
	require.NoError(t, err)
	Token("").Sign(req)
	assert.Empty(t, req.Header.Get("Authorization"), "an empty token stamps nothing")

	Token("s3cret").Sign(req)
	assert.Equal(t, "Bearer s3cret", req.Header.Get("Authorization"))
}

func TestGuardAsksTheCaller(t *testing.T) {
	var seen int
	inner := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		seen++
		w.WriteHeader(http.StatusNoContent)
	})
	open := Token("").Guard(inner)
	gated := Token("right").Guard(inner)

	get := func(h http.Handler, auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "/internal/meta/delete-repo", nil)
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	// An empty token guards nothing.
	assert.Equal(t, http.StatusNoContent, get(open, "").Code)
	assert.Equal(t, 1, seen)

	// Nothing, something else, something close: all refused before the role.
	for _, auth := range []string{"", "Bearer wrong", "Bearer righ", "Bearer right ", "Basic right", "Bearer right extra"} {
		w := get(gated, auth)
		assert.Equal(t, http.StatusUnauthorized, w.Code, "authorization %q", auth)
		assert.Equal(t, `Bearer realm="banyan"`, w.Header().Get("WWW-Authenticate"), "authorization %q", auth)
		assert.Contains(t, w.Body.String(), "internal_token", "the refusal names the key")
	}
	assert.Equal(t, 1, seen, "a refused request never reaches the role")

	// The token itself passes.
	assert.Equal(t, http.StatusNoContent, get(gated, "Bearer right").Code)
	assert.Equal(t, 2, seen)
}

func TestTransportSignsEveryRequest(t *testing.T) {
	var tok Token
	srv := httptest.NewServer(Token("shared").Guard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))
	t.Cleanup(srv.Close)

	client := &http.Client{Transport: Transport(&tok, nil)}
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/internal/status", nil)
	require.NoError(t, err)

	// Built before its token is set: nothing carried, nothing admitted.
	resp, err := client.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Empty(t, req.Header.Get("Authorization"), "the caller's request is not written to")

	tok = "shared"
	resp, err = client.Do(req) // the same request again: the stamp rides a copy
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Empty(t, req.Header.Get("Authorization"), "the caller's request still carries nothing")
}
