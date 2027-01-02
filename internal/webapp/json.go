// json.go — small HTTP/JSON helpers (the web tier's response convention:
// JSON envelope, no-store).
package webapp

import (
	"encoding/json"
	"io"
	"mime"
	"net/http"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// readJSONBody decodes a bounded JSON body; an empty body decodes to the
// zero value, a malformed one answers 400 and reports false.
func readJSONBody(w http.ResponseWriter, r *http.Request, v any) bool {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return false
	}
	if len(raw) == 0 {
		return true
	}
	if err := json.Unmarshal(raw, v); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json: " + err.Error()})
		return false
	}
	return true
}

// requireJSON answers 415 unless the body says it is JSON. A browser form
// posts urlencoded, multipart or plain text — never JSON — so a JSON body
// is this origin's own script: on a call that needs no session, that is
// what keeps another site's page from speaking for the browser.
func requireJSON(w http.ResponseWriter, r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "want a JSON body"})
		return false
	}
	return true
}
