package rpc

// The identity-provider sign-in (docs/gateway/authorization.md §8g): four
// thin handlers over internal/sso. The code and the ticket are resolved
// there; what stays here is the proof of control over an account on the
// link call, the write-rank fence the token-minting calls share, and the
// translation of the refusals into codes.

import (
	"encoding/base64"
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/banyan-vcs/banyan/internal/sso"
)

const ssoIdentitiesPath = "/api/v1/auth/sso/identities"

// handleSsoProviders: GET /api/v1/auth/sso/providers — what the login
// page offers. Anonymous by design, and an empty list where no provider is
// wired: the web tier folds it into its own provider list.
func (s *Server) handleSsoProviders(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		methodNotAllowed(w, "GET")
		return
	}
	providers := []sso.ProviderInfo{}
	if s.SSO != nil {
		providers = s.SSO.Listing()
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": providers})
}

// handleSsoSession: POST /api/v1/auth/sso/session — one sign-in through a
// provider. A code trades for the person behind it; a ticket brings back a
// person nobody is bound to, for the account the caller creates for them.
// Anonymous by design: the provider's word is the credential.
func (s *Server) handleSsoSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		methodNotAllowed(w, http.MethodPost)
		return
	}
	if !s.requireSso(w) {
		return
	}
	var req struct {
		Provider     string `json:"provider"`
		Code         string `json:"code"`
		RedirectURI  string `json:"redirectUri"`
		CodeVerifier string `json:"codeVerifier"`
		Ticket       string `json:"ticket"`
		Username     string `json:"username"`
		// Link marks a binding round trip: no account is made, the person
		// comes back as a ticket.
		Link bool `json:"link"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if req.Provider == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARG", "provider required")
		return
	}
	var sess sso.Session
	var err error
	switch {
	case req.Code != "":
		sess, err = s.SSO.Login(r.Context(), req.Provider, req.Code, req.RedirectURI, req.CodeVerifier, req.Link)
	case req.Ticket != "":
		sess, err = s.SSO.Create(r.Context(), req.Provider, req.Ticket, req.Username)
	default:
		writeErr(w, http.StatusBadRequest, "INVALID_ARG", "code or ticket required")
		return
	}
	if err != nil {
		writeSsoErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

// handleSsoIdentities: POST binds a ticket's person to an account (the
// anonymous call of the link-account page), DELETE /{provider} drops the
// caller's bindings to a provider.
func (s *Server) handleSsoIdentities(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, ssoIdentitiesPath), "/")
	switch {
	case r.Method == http.MethodPost && rest == "":
		s.handleSsoLink(w, r)
	case r.Method == http.MethodDelete && rest != "" && !strings.Contains(rest, "/"):
		s.handleSsoUnlink(w, r, rest)
	default:
		methodNotAllowed(w, "POST, DELETE /{provider}")
	}
}

// handleSsoLink: the caller proves control of the account — a write-rank
// session naming that very user, or the account's password — and the
// person behind the ticket is bound to it. The answer carries a session
// for the account, which is why a read-scoped credential is not a proof:
// credentials only ever narrow (the cli-session rule).
func (s *Server) handleSsoLink(w http.ResponseWriter, r *http.Request) {
	if !s.requireSso(w) {
		return
	}
	var req struct {
		Provider string `json:"provider"`
		Ticket   string `json:"ticket"`
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if !decodeBody(w, r, &req) {
		return
	}
	if !s.ssoProvesAccount(w, r, req.User, req.Password) {
		return
	}
	sess, err := s.SSO.Link(r.Context(), req.Provider, req.Ticket, req.User)
	if err != nil {
		writeSsoErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"user": sess.User, "provider": sess.Provider, "name": sess.Name,
		"token": sess.Token, "expires": sess.Expires,
	})
}

// ssoProvesAccount is the link call's gate. A session already naming the
// user must hold write rank (it is about to mint a session); a password is
// checked the way login checks it; anything else is a refusal.
func (s *Server) ssoProvesAccount(w http.ResponseWriter, r *http.Request, user, password string) bool {
	if s.Auth == nil {
		writeErr(w, http.StatusNotImplemented, "AUTH_DISABLED", "authorization is off")
		return false
	}
	if user == "" {
		writeErr(w, http.StatusBadRequest, "INVALID_ARG", "user required")
		return false
	}
	if id := s.Auth.Identify(r); !id.Anonymous() && id.User == user {
		if !writeRank(id) {
			writeErr(w, http.StatusForbidden, "FORBIDDEN", "write-rank credential required")
			return false
		}
		return true
	}
	if password != "" {
		check := r.Clone(r.Context())
		check.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(user+":"+password)))
		if id := s.Auth.Identify(check); !id.Anonymous() && id.User == user {
			return true
		}
	}
	w.Header().Set("WWW-Authenticate", `Basic realm="banyan"`)
	writeErr(w, http.StatusUnauthorized, "INVALID_CREDENTIALS", "prove control of the account: a session of its own, or its password")
	return false
}

// handleSsoUnlink: DELETE /api/v1/auth/sso/identities/{provider}. A
// write-rank act: it changes what can sign in as the account.
func (s *Server) handleSsoUnlink(w http.ResponseWriter, r *http.Request, provider string) {
	if !s.requireSso(w) {
		return
	}
	id, ok := s.requireIdentity(w, r)
	if !ok {
		return
	}
	if !writeRank(id) {
		writeErr(w, http.StatusForbidden, "FORBIDDEN", "write-rank credential required")
		return
	}
	if err := s.SSO.Unlink(r.Context(), id.User, provider); err != nil {
		writeSsoErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"unlinked": true})
}

// requireSso answers the deployment without the sign-in wired.
func (s *Server) requireSso(w http.ResponseWriter) bool {
	if s.SSO == nil {
		writeErr(w, http.StatusNotImplemented, "NO_SSO", "this deployment signs nobody in through a provider")
		return false
	}
	return true
}

// writeSsoErr answers a refused sign-in with its code. A failure that is
// nobody's refusal — the plane's own — is one sentence to the caller, who
// is anonymous here: its text goes to the log.
func writeSsoErr(w http.ResponseWriter, err error) {
	var status int
	var code string
	switch {
	case errors.Is(err, sso.ErrUnknownProvider), errors.Is(err, sso.ErrNameInvalid):
		status, code = http.StatusBadRequest, "INVALID_ARG"
	case errors.Is(err, sso.ErrTicket):
		status, code = http.StatusBadRequest, "SSO_TICKET"
	case errors.Is(err, sso.ErrDenied):
		status, code = http.StatusUnauthorized, "SSO_DENIED"
	case errors.Is(err, sso.ErrNameTaken):
		status, code = http.StatusConflict, "CONFLICT_SSO_NAME"
	case errors.Is(err, sso.ErrBound):
		status, code = http.StatusConflict, "CONFLICT_SSO_LINKED"
	case errors.Is(err, sso.ErrUnreachable):
		status, code = http.StatusBadGateway, "SSO_UNAVAILABLE"
	case errors.Is(err, sso.ErrNoBinding):
		status, code = http.StatusNotFound, "NOT_FOUND"
	default:
		log.Printf("auth: sso: %v", err)
		writeErr(w, http.StatusInternalServerError, "INTERNAL", "the sign-in could not be completed; the server's log says why")
		return
	}
	writeErr(w, status, code, err.Error())
}
