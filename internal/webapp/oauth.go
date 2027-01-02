// oauth.go — provider-backed login. Configuration sources, merged and
// de-duplicated by provider id (earlier wins): the BANYAN_OAUTH_PROVIDERS
// env JSON, the OAUTH_PROVIDERS_FILE ({"providers":[…]}, default
// /config/oauth-providers.json), and the two legacy single-GitLab shapes —
// the BANYAN_GITLAB_* env triple and the OAUTH_CONFIG_FILE the GitLab demo
// provisioning writes (/config/gitlab-oauth.json).
//
// Flows are the standard authorization-code + state round trip. GitLab
// asks read_api + read_repository (console display + repo import); GitHub
// asks repo (private-repo import needs it; the consent screen says so).
// The state is DB-backed, so any instance of a scaled web tier answers the
// callback.
package webapp

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Provider is one configured login provider. GitLab and GitHub are
// OAuth issuers this tier talks to itself; an identity provider (kind
// feishu or wecom) comes from the gateway's listing and carries no secret
// — the browser is sent to the provider and the code goes back to the
// gateway (sso.go).
type Provider struct {
	ID   string
	Kind string // gitlab | github | feishu | wecom
	URL  string // what THIS process dials (gitlab: instance; github: "" = github.com, else GHE)
	// ExternalURL is what the BROWSER reaches for the authorize redirect.
	ExternalURL  string
	ClientID     string
	ClientSecret string
	// AuthorizeURL is the provider's authorize page as the gateway lists
	// it; Scopes the extra scopes it asks for; Title the operator's name
	// for it on the login page ("" = a default); AgentID the WeCom app the
	// sign-in URL names ("" for the others).
	AuthorizeURL string
	Scopes       string
	Title        string
	AgentID      string
}

// Label is the login-page name.
func (p Provider) Label() string {
	switch p.Kind {
	case "github":
		host := "github.com"
		if p.URL != "" {
			host = strings.TrimPrefix(strings.TrimPrefix(p.URL, "https://"), "http://")
		}
		return "GitHub · " + host
	case "feishu":
		if p.Title != "" {
			return p.Title
		}
		return "Feishu · 飞书"
	case "wecom":
		if p.Title != "" {
			return p.Title
		}
		return "WeCom · 企业微信"
	}
	host := strings.TrimPrefix(strings.TrimPrefix(p.ExternalURL, "https://"), "http://")
	return "GitLab · " + host
}

func (p Provider) externalBase() string {
	if p.Kind == "github" && p.ExternalURL == "" {
		if p.URL == "" {
			return "https://github.com"
		}
		return p.URL
	}
	return p.ExternalURL
}

func (p Provider) authorizeURL() string {
	if p.Kind == "github" {
		return p.externalBase() + "/login/oauth/authorize"
	}
	return p.externalBase() + "/oauth/authorize"
}

func (p Provider) tokenURL() string {
	if p.Kind == "github" {
		return p.externalBase() + "/login/oauth/access_token"
	}
	return strings.TrimRight(p.URL, "/") + "/oauth/token"
}

func (p Provider) userURL() string {
	if p.Kind == "github" {
		if p.URL == "" || p.URL == "https://github.com" {
			return "https://api.github.com/user"
		}
		return strings.TrimRight(p.URL, "/") + "/api/v3/user"
	}
	return strings.TrimRight(p.URL, "/") + "/api/v4/user"
}

func (p Provider) scope() string {
	if p.Kind == "github" {
		return "repo"
	}
	return "read_api read_repository"
}

// parseProvidersJSON accepts both shapes the wild uses: a bare array and
// the {"providers":[…]} object the file format specifies.
func parseProvidersJSON(raw string) []Provider {
	var list []struct {
		ID           string `json:"id"`
		Kind         string `json:"kind"`
		URL          string `json:"url"`
		ExternalURL  string `json:"external_url"`
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		var obj struct {
			Providers []struct {
				ID           string `json:"id"`
				Kind         string `json:"kind"`
				URL          string `json:"url"`
				ExternalURL  string `json:"external_url"`
				ClientID     string `json:"client_id"`
				ClientSecret string `json:"client_secret"`
			} `json:"providers"`
		}
		if err := json.Unmarshal([]byte(raw), &obj); err != nil {
			return nil
		}
		list = obj.Providers
	}
	out := make([]Provider, 0, len(list))
	for _, p := range list {
		out = append(out, Provider{
			ID: p.ID, Kind: p.Kind, URL: p.URL, ExternalURL: p.ExternalURL,
			ClientID: p.ClientID, ClientSecret: p.ClientSecret,
		})
	}
	return out
}

// loadProviders merges every configuration source; invalid entries are
// skipped (a half-configured provider must never appear on the login page).
func loadProviders() []Provider {
	var ordered []Provider
	seen := map[string]bool{}
	add := func(p Provider) {
		if p.ID == "" || p.ClientID == "" || p.ClientSecret == "" {
			return
		}
		if p.Kind != "gitlab" && p.Kind != "github" {
			return
		}
		if p.Kind == "gitlab" && p.URL == "" {
			return
		}
		if seen[p.ID] {
			return
		}
		seen[p.ID] = true
		if p.ExternalURL == "" {
			p.ExternalURL = p.URL
		}
		p.URL = strings.TrimRight(p.URL, "/")
		p.ExternalURL = strings.TrimRight(p.ExternalURL, "/")
		ordered = append(ordered, p)
	}

	if raw := os.Getenv("BANYAN_OAUTH_PROVIDERS"); raw != "" {
		for _, p := range parseProvidersJSON(raw) {
			add(p)
		}
	}
	if raw, err := os.ReadFile(envOr("OAUTH_PROVIDERS_FILE", "/config/oauth-providers.json")); err == nil {
		for _, p := range parseProvidersJSON(string(raw)) {
			add(p)
		}
	}
	// Legacy single GitLab (env triple, then the demo provisioning file).
	glURL := os.Getenv("BANYAN_GITLAB_URL")
	glID := os.Getenv("BANYAN_GITLAB_CLIENT_ID")
	glSec := os.Getenv("BANYAN_GITLAB_CLIENT_SECRET")
	glExt := envOr("BANYAN_GITLAB_EXTERNAL_URL", glURL)
	if glURL != "" && glID != "" && glSec != "" {
		add(Provider{ID: "gitlab", Kind: "gitlab", URL: glURL, ExternalURL: glExt, ClientID: glID, ClientSecret: glSec})
	}
	if raw, err := os.ReadFile(envOr("OAUTH_CONFIG_FILE", "/config/gitlab-oauth.json")); err == nil {
		var f struct {
			URL          string `json:"url"`
			ExternalURL  string `json:"external_url"`
			ClientID     string `json:"client_id"`
			ClientSecret string `json:"client_secret"`
		}
		if json.Unmarshal(raw, &f) == nil {
			ext := f.ExternalURL
			if ext == "" {
				ext = f.URL
			}
			add(Provider{ID: "gitlab", Kind: "gitlab", URL: f.URL, ExternalURL: ext, ClientID: f.ClientID, ClientSecret: f.ClientSecret})
		}
	}
	return ordered
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// providerByID finds a provider by id: the ones this tier configured go
// first, then the gateway's listing (so an id both know stays here).
func (s *Server) providerByID(r *http.Request, id string) (Provider, bool) {
	for _, p := range s.providers {
		if p.ID == id {
			return p, true
		}
	}
	for _, p := range s.ssoProviders(r.Context()) {
		if p.ID == id {
			return p, true
		}
	}
	return Provider{}, false
}

// redirectURI is the callback the provider sends the browser back to. A
// deployment names it (Options.PublicURL) when the tier sits behind a
// proxy that does not pass the original Host and proto, or one whose
// headers it would rather not take an address from. Unnamed, it is
// derived from the request's headers — behind GitLab nginx this needs the
// original Host ($http_host) and X-Forwarded-Proto.
func (s *Server) redirectURI(r *http.Request) string {
	if s.publicURL != "" {
		return s.publicURL + "/auth/callback"
	}
	proto := r.Header.Get("X-Forwarded-Proto")
	if proto == "" {
		proto = "http"
	}
	host := r.Host
	if host == "" {
		host = "localhost"
	}
	return proto + "://" + host + s.opts.BasePath + "/auth/callback"
}

// tripCookieName is the round trip's cookie: a sign-in is bound to the
// browser that started it. The state alone does not do that — whoever
// starts a trip reads its state off the redirect, and a callback link
// built from it (their code, their state) played to another browser would
// sign that browser in as them. The cookie was set in the starting
// browser alone; the callback takes only a state this browser carried.
const tripCookieName = "banyan-trip"

// parkTrip binds a round trip to the browser that started it: the state
// rides a cookie as well as the provider's redirect. One cookie, so a
// second trip replaces the first's — the first's callback is then refused.
func (s *Server) parkTrip(w http.ResponseWriter, state string) {
	http.SetCookie(w, &http.Cookie{
		Name: tripCookieName, Value: state, Path: s.cookiePath,
		HttpOnly: true, SameSite: http.SameSiteLaxMode,
		MaxAge: int(roundTripTTL.Seconds()),
	})
}

// tripIsThis says whether the browser carried this round trip in.
func tripIsThis(r *http.Request, state string) bool {
	c, err := r.Cookie(tripCookieName)
	return err == nil && subtle.ConstantTimeCompare([]byte(c.Value), []byte(state)) == 1
}

// endTrip clears the round-trip cookie: the callback has claimed it.
func (s *Server) endTrip(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name: tripCookieName, Value: "", Path: s.cookiePath, HttpOnly: true, MaxAge: -1,
	})
}

// handleOAuthStart: GET /api/auth/<id> sends the browser to the provider;
// GET /api/auth/<id>/link (an identity provider only) does the same on a
// binding round trip — the callback then joins the person to the signed-in
// account, so a session is required here.
func (s *Server) handleOAuthStart(w http.ResponseWriter, r *http.Request, id string) {
	bind := strings.HasSuffix(id, "/link")
	if bind {
		id = strings.TrimSuffix(id, "/link")
	}
	// A binding round trip is the signed-in account's: the session is asked
	// for before anything else is said.
	var bindSess Session
	if bind {
		sess, ok := s.sessionOf(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
			return
		}
		bindSess = sess
	}
	p, ok := s.providerByID(r, id)
	if !ok || (bind && !isSsoKind(p.Kind)) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown login provider"})
		return
	}
	if isSsoKind(p.Kind) {
		s.handleSsoStart(w, r, p, bindSess.Username)
		return
	}
	state := randomHex(16)
	if state == "" || s.opts.DB.PutOAuthState(state, OAuthState{ProviderID: p.ID}, roundTripTTL) != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not start the login flow"})
		return
	}
	q := url.Values{
		"client_id":     {p.ClientID},
		"redirect_uri":  {s.redirectURI(r)},
		"response_type": {"code"},
		"scope":         {p.scope()},
		"state":         {state},
	}
	s.parkTrip(w, state)
	http.Redirect(w, r, p.authorizeURL()+"?"+q.Encode(), http.StatusFound)
}

func (s *Server) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	fail := func(msg string) { s.loginFailed(w, r, msg) }
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")
	if code == "" || state == "" {
		fail("login callback rejected (missing code or state) — try again")
		return
	}
	// The browser that started this trip, and no other — asked before the
	// state is taken, so a link played elsewhere does not spend it.
	if !tripIsThis(r, state) {
		fail("login callback rejected (bad or expired state) — try again")
		return
	}
	s.endTrip(w)
	st, ok := s.opts.DB.TakeOAuthState(state)
	if !ok {
		fail("login callback rejected (bad or expired state) — try again")
		return
	}
	p, ok := s.providerByID(r, st.ProviderID)
	if !ok {
		fail("login callback rejected (bad or expired state) — try again")
		return
	}
	if isSsoKind(p.Kind) {
		s.handleSsoCallback(w, r, p, st, code)
		return
	}

	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {p.ClientID},
		"client_secret": {p.ClientSecret},
		"code":          {code},
		"redirect_uri":  {s.redirectURI(r)},
	}
	req, err := http.NewRequest(http.MethodPost, p.tokenURL(), strings.NewReader(form.Encode()))
	if err != nil {
		// A request that will not build is the deployment's to read about.
		log.Printf("web: login: the token request could not be built: %v", err)
		fail("login failed — try again")
		return
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if p.Kind == "github" {
		req.Header.Set("Accept", "application/json") // GitHub defaults otherwise
	}
	resp, err := s.client.Do(req)
	if err != nil {
		s.providerUnreachable(w, r, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fail(fmt.Sprintf("token exchange failed (%s) — try again", resp.Status))
		return
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tok); err != nil || tok.AccessToken == "" {
		fail("token exchange returned no token — try again")
		return
	}

	// Who is this? The provider's own /user endpoint.
	whoReq, _ := http.NewRequest(http.MethodGet, p.userURL(), nil)
	whoReq.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	whoReq.Header.Set("Accept", "application/json")
	who, err := s.client.Do(whoReq)
	if err != nil {
		s.providerUnreachable(w, r, err)
		return
	}
	defer who.Body.Close()
	if who.StatusCode != http.StatusOK {
		fail("could not identify the login user — try again")
		return
	}
	var u struct {
		Username string `json:"username"` // GitLab
		Login    string `json:"login"`    // GitHub
	}
	if err := json.NewDecoder(who.Body).Decode(&u); err != nil {
		fail("could not identify the login user — try again")
		return
	}
	name := u.Username
	if p.Kind == "github" {
		name = u.Login
	}
	if name == "" {
		fail("the login user has no username?")
		return
	}
	if err := s.startSession(w, Session{
		Username: name, Credential: tok.AccessToken,
		ProviderID: p.ID, ProviderKind: p.Kind,
	}); err != nil {
		sessionFailed(err)
		fail(sessionFailure)
		return
	}
	http.Redirect(w, r, s.opts.BasePath+"/", http.StatusFound)
}

// providerUnreachable ends a login whose provider did not answer. The
// transport's words go to the log — they name hosts, proxies and paths,
// and a redirect's query travels (history, referrers, access logs); the
// browser gets one sentence.
func (s *Server) providerUnreachable(w http.ResponseWriter, r *http.Request, err error) {
	log.Printf("web: login provider unreachable: %v", err)
	s.loginFailed(w, r, "the login provider did not answer — try again in a moment")
}

// --- GitLab project names (display only) ---

// gitlabNames maps sha256(project_id) → path_with_namespace for repos the
// session's token can see (read_api), TTL-cached per token. GitHub needs
// no such mapping — repo ids are their names.
var nameCache sync.Map // token hash → cachedNames

type cachedNames struct {
	names   map[string]string
	expires time.Time
}

func (s *Server) handleGitLabNames(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.sessionOf(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "not logged in"})
		return
	}
	if sess.ProviderKind != "gitlab" {
		writeJSON(w, http.StatusOK, map[string]any{"names": map[string]string{}})
		return
	}
	p, ok := s.providerByID(r, sess.ProviderID)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"names": map[string]string{}})
		return
	}
	key := hashOf(sess.Credential)
	if hit, ok := nameCache.Load(key); ok {
		if c := hit.(cachedNames); time.Now().Before(c.expires) {
			writeJSON(w, http.StatusOK, map[string]any{"names": c.names})
			return
		}
	}
	names := map[string]string{}
	req, _ := http.NewRequest(http.MethodGet,
		strings.TrimRight(p.URL, "/")+"/api/v4/projects?membership=true&simple=true&per_page=100", nil)
	req.Header.Set("Authorization", "Bearer "+sess.Credential)
	if resp, err := s.client.Do(req); err == nil {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			var projects []struct {
				ID                int    `json:"id"`
				PathWithNamespace string `json:"path_with_namespace"`
			}
			if json.NewDecoder(resp.Body).Decode(&projects) == nil {
				for _, pr := range projects {
					names[hashOf(fmt.Sprint(pr.ID))] = pr.PathWithNamespace
				}
			}
		}
	}
	nameCache.Store(key, cachedNames{names: names, expires: time.Now().Add(time.Minute)})
	writeJSON(w, http.StatusOK, map[string]any{"names": names})
}
