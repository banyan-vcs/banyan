package rpc

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"time"

	"github.com/banyan-vcs/banyan/api"
)

// registerContract mounts the public contract next to the capability
// broadcast: the protobuf IDL under api/proto, compiled and merged by go
// generate ./api. It is anonymous by design, so tooling reads what it is
// about to call before it holds a credential. The ETag is the body's
// digest: a client revalidates cheaply and never keeps a contract from an
// older server build.
func (s *Server) registerContract(mux *http.ServeMux) {
	body := api.OpenAPIJSON()
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`
	mux.HandleFunc("/api/v1/openapi.json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	})
}
