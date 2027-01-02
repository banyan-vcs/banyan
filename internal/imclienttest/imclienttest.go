// Package imclienttest is what the chat-platform clients' tests share: a
// double's JSON answer, and a server that cannot be reached.
package imclienttest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// WriteJSON answers a request with the status and the body as JSON.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// DeadServer is a provider that cannot be reached: every connection is
// closed on arrival. The test's cleanup closes it.
func DeadServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = c.Close()
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}
