// link.go — the page a first sign-in lands on when no account is bound
// to the person behind the provider identity (docs/web/web-layer.md §2a):
// link an existing account with its password, or create one under a name.
// Server-rendered like /cli-auth — no SPA build dependency — and the
// gateway's ticket never leaves this tier: the page knows only the id of
// the row that holds it, read from the URL fragment.
package webapp

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

func (s *Server) handleLinkAccountPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, strings.ReplaceAll(linkAccountPage, "BASE", s.opts.BasePath))
}

// linkAccountPage is self-contained. The two forms post to /api/link with
// the id from the fragment; a success has set the session cookie, and the
// browser goes to the console.
const linkAccountPage = `<!doctype html><html><head><meta charset="utf-8">
<title>banyan 关联账号 / link an account</title>
<style>body{font-family:system-ui,sans-serif;max-width:34em;margin:8vh auto;padding:0 1em;color:#222}
section{margin:1.5em 0;padding:1em 1.2em;border:1px solid #ddd;border-radius:8px}
label{display:block;margin:.6em 0}input{font:inherit;padding:.4em .6em;width:100%;box-sizing:border-box}
button{font:inherit;padding:.5em 1.2em;cursor:pointer}small{color:#666}
#out{margin-top:1em;white-space:pre-wrap;color:#a30}</style>
</head><body>
<h2>首次登录 / first sign-in</h2>
<p id="who">读取中… / loading…</p>
<section id="existing">
<h3>已有账号 / I already have an account</h3>
<form id="f-existing">
<label>用户名 / user <input name="user" required autocomplete="username"></label>
<label>密码 / password <input name="password" type="password" required autocomplete="current-password"></label>
<button>关联并登录 / link and sign in</button>
</form></section>
<section id="new">
<h3>新建账号 / create an account</h3>
<form id="f-new">
<label>用户名 / user name <input name="username" required maxlength="64" pattern="[a-z0-9._-]+"></label>
<small>小写字母、数字、点、下划线与短横线，1–64 字节，首尾不加点或短横线 / lower-case letters, digits, dot, underscore or dash; 1–64 bytes, no dot or dash at either end</small>
<button>创建并登录 / create and sign in</button>
</form></section>
<p id="out"></p>
<script>
const id = (location.hash.match(/[#&]id=([0-9a-f]{16,128})/)||[])[1];
const out = document.getElementById('out');
const say = (m) => { out.textContent = m; };
async function call(path, body) {
  const resp = await fetch('BASE' + path, {method:'POST',
    headers:{'Content-Type':'application/json'}, body: JSON.stringify(body)});
  const data = await resp.json().catch(() => ({}));
  if (!resp.ok) throw new Error(data.error || ('HTTP ' + resp.status));
  return data;
}
function fields(id) { return Object.fromEntries(new FormData(document.getElementById(id)).entries()); }
async function complete(body) {
  say('');
  try { await call('/api/link', Object.assign({id}, body)); location = 'BASE' + '/'; }
  catch (e) { say(e.message); }
}
document.getElementById('f-existing').onsubmit = (e) => {
  e.preventDefault(); const f = fields('f-existing');
  complete({action:'existing', user:f.user, password:f.password});
};
document.getElementById('f-new').onsubmit = (e) => {
  e.preventDefault(); const f = fields('f-new');
  complete({action:'new', user:f.username});
};
(async () => {
  if (!id) { say('缺少登录凭据 — 请重新登录 / no sign-in id in the URL — sign in again'); return; }
  try {
    const d = await call('/api/link/describe', {id});
    document.getElementById('who').textContent = (d.name || '?') + ' · ' + d.providerLabel;
    document.getElementById('f-new').username.value = d.suggestedUsername || '';
    if (d.usernameTaken) document.getElementById('new').hidden = true;
  } catch (e) { say(e.message); }
})();
</script></body></html>`

// handleLinkDescribe: POST /api/link/describe {id} — what the page shows:
// who the provider named, the provider's label, and the name a new account
// would take. Reading does not consume the parked sign-in. Both calls
// here take a JSON body only: they need no session, so the body's type is
// what says the page's own script sent it (json.go, requireJSON).
func (s *Server) handleLinkDescribe(w http.ResponseWriter, r *http.Request) {
	if !requireJSON(w, r) {
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if !readJSONBody(w, r, &req) {
		return
	}
	t, ok := s.opts.DB.PeekLinkTicket(req.ID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "this sign-in has expired — start again"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"provider": t.ProviderID, "providerLabel": s.providerLabel(r, t.ProviderID),
		"name": t.Name, "suggestedUsername": t.SuggestedUsername, "usernameTaken": t.UsernameTaken,
	})
}

// handleLinkComplete: POST /api/link {id, action, user, password}. Linking
// proves control of the account with its password; creating names the new
// account (empty takes the suggested name). Either way the gateway answers
// a session, the parked sign-in is spent, and the browser is signed in.
// A refusal leaves the row — a mistyped password is not the end of the
// sign-in, the expiry is.
func (s *Server) handleLinkComplete(w http.ResponseWriter, r *http.Request) {
	if !requireJSON(w, r) {
		return
	}
	var req struct {
		ID       string `json:"id"`
		Action   string `json:"action"`
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if !readJSONBody(w, r, &req) {
		return
	}
	if req.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id required"})
		return
	}
	t, ok := s.opts.DB.PeekLinkTicket(req.ID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "this sign-in has expired — start again"})
		return
	}
	// The session's kind comes from the listing, and a session without a
	// kind is not started (the kind keeps the token from riding to a
	// source host). So the listing is consulted before the gateway is
	// asked to bind or create: either spends the ticket at the gateway,
	// and a half-finished sign-in would be left for the person to redo.
	kind := s.providerKind(r, t.ProviderID)
	if kind == "" {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "the provider's listing is unavailable — try again in a moment"})
		return
	}
	var out ssoSession
	var err error
	switch req.Action {
	case "existing":
		if req.User == "" || req.Password == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "user and password required"})
			return
		}
		err = s.gatewayJSON(r.Context(), http.MethodPost, s.opts.Gateway+"/api/v1/auth/sso/identities", "",
			map[string]string{"provider": t.ProviderID, "ticket": t.Ticket, "user": req.User, "password": req.Password}, &out)
	case "new":
		if req.Password != "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "a new account takes no password"})
			return
		}
		err = s.gatewayJSON(r.Context(), http.MethodPost, s.opts.Gateway+"/api/v1/auth/sso/session", "",
			map[string]string{"provider": t.ProviderID, "ticket": t.Ticket, "username": req.User}, &out)
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "action must be existing or new"})
		return
	}
	if err != nil {
		status, msg := linkRefusal(err)
		writeJSON(w, status, map[string]string{"error": msg})
		return
	}
	if out.User == "" || out.Token == "" {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "the sign-in named nobody — start again"})
		return
	}
	s.opts.DB.TakeLinkTicket(req.ID)
	if err := s.startSession(w, Session{Username: out.User, Credential: out.Token, ProviderID: t.ProviderID, ProviderKind: kind}); err != nil {
		sessionFailed(err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": sessionFailure})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"user": out.User, "state": out.State})
}

// providerKind is the kind of the identity provider a ticket names — from
// the listing, which was up when the ticket was parked. Empty when the
// listing is not to be had.
func (s *Server) providerKind(r *http.Request, id string) string {
	if p, ok := s.providerByID(r, id); ok {
		return p.Kind
	}
	return ""
}

// linkRefusal words the gateway's refusal for the page, with the status
// the refusal's own code means.
func linkRefusal(err error) (int, string) {
	var gw *errGateway
	if !errors.As(err, &gw) {
		return http.StatusBadGateway, "banyan did not answer — try again"
	}
	switch gw.code {
	case "CONFLICT_SSO_NAME":
		return http.StatusConflict, "that user name is taken — choose another"
	case "CONFLICT_SSO_LINKED":
		return http.StatusConflict, "this identity is bound to another account already — sign in with it instead"
	case "SSO_TICKET":
		return http.StatusNotFound, "this sign-in has expired — start again"
	case "SSO_DENIED":
		return http.StatusUnauthorized, "the provider refused the sign-in — try again"
	case "INVALID_ARG":
		return http.StatusBadRequest, "that user name will not do: lower-case letters, digits, dot, underscore or dash — 1 to 64 bytes, no dot or dash at either end"
	}
	switch gw.status {
	case http.StatusUnauthorized:
		return http.StatusUnauthorized, "wrong user or password"
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		return http.StatusBadGateway, "the provider did not answer — try again in a moment"
	}
	return http.StatusBadGateway, "sign-in failed — try again"
}

// providerLabel is the login page's name for a provider id, from either
// list; the id itself when neither knows it.
func (s *Server) providerLabel(r *http.Request, id string) string {
	if p, ok := s.providerByID(r, id); ok {
		return p.Label()
	}
	return id
}
