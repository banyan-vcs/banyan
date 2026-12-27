package rpc

import (
	"encoding/json"
	"io"
	"net/http"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/banyan-vcs/banyan/internal/service"
)

func writeJSON(w http.ResponseWriter, statusCode int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(v)
}

// --- error envelope (docs/gateway/service-api.md §3.2): code → HTTP status here, CLI exit code client-side ---

type errBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type errEnvelope struct {
	Error errBody `json:"error"`
}

func writeErr(w http.ResponseWriter, statusCode int, code, msg string) {
	writeJSON(w, statusCode, errEnvelope{Error: errBody{Code: code, Message: msg}})
}

func writeInternalErr(w http.ResponseWriter, err error) {
	writeErr(w, http.StatusInternalServerError, "INTERNAL", err.Error())
}

func methodNotAllowed(w http.ResponseWriter, want string) {
	writeErr(w, http.StatusMethodNotAllowed, "INVALID_ARG", want)
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func statusFor(code string) int {
	switch code {
	case "CONFLICT_BASE_MOVED", "CONFLICT_REF_CAS", "CONFLICT_SYNC_CONFLICT", "CONFLICT_MERGE_REQUEST", "CONFLICT_GROUP", "CONFLICT_REPO_NAME", "CONFLICT_REPO_RENAMING", "SHARED_BRANCH":
		return http.StatusConflict
	case "SYNC_UNSUPPORTED", "FORCE_REQUIRED":
		return http.StatusBadRequest
	case "NOT_FOUND":
		return http.StatusNotFound
	case "INVALID_ARG":
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

// writeServiceErr answers a failed operation with its code. The gitaly
// engines (diff, blame) speak in gRPC statuses: the status's code is read
// first, so a revision that is not there is a 404 in the engine's own
// words rather than a 500 in the status's framing.
func writeServiceErr(w http.ResponseWriter, err error) {
	if st, ok := status.FromError(err); ok && st.Code() != codes.OK {
		code := "INTERNAL"
		switch st.Code() {
		case codes.NotFound:
			code = "NOT_FOUND"
		case codes.InvalidArgument, codes.OutOfRange, codes.FailedPrecondition:
			code = "INVALID_ARG"
		}
		writeErr(w, statusFor(code), code, st.Message())
		return
	}
	code, data := service.Translate(err)
	writeJSON(w, statusFor(code), errEnvelope{Error: errBody{Code: code, Message: err.Error(), Data: data}})
}

func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<20)).Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "INVALID_ARG", err.Error())
		return false
	}
	return true
}
