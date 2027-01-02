// sso.go — sign-in through an identity provider the gateway fronts
// (docs/web/web-layer.md §2a). The browser is sent to the provider; the
// code it brings back is handed to the gateway, which resolves the person,
// finds or makes the account, and mints a session of its own. A Feishu
// sign-in carries PKCE, a WeCom one carries the app's id instead. This
// tier holds no provider secret and never sees a provider token. What it
// keeps is the round trip in flight, and — for a person no account is
// bound to yet — the gateway's ticket parked behind an id the
// link-account page can name.
package webapp

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/banyan-vcs/banyan/internal/wecom"
)

// providerCacheTTL is how long the gateway's provider listing is trusted:
// /api/mode is asked on every page load, the gateway need not be asked
// each time.
const providerCacheTTL = 30 * time.Second

// roundTripTTL is how long one sign-in round trip may take, whoever the
// provider: the state the browser left with, and the ticket a person
// nobody is bound to came back with, are both kept this long and no
// longer.
const roundTripTTL = 10 * time.Minute

// providerCache is the last listing, kept through a failed refresh. The
// refresh runs outside the lock: the gateway may take its time answering,
// and the readers — /api/mode on every page load, the login page, the
// callback — are answered from the last listing meanwhile. The first load
// has no listing to serve and waits for the one refresh in flight.
type providerCache struct {
	mu      sync.Mutex
	list    []Provider
	fetched time.Time
	tried   bool
	// refresh is closed when the refresh in flight ends; nil when none is.
	refresh chan struct{}
}

// errGateway is a refusal from the gateway: its status and — when the body
// is the gateway's envelope — its code. A transport failure is any other
// error.
type errGateway struct {
	status int
	code   string
}

func (e *errGateway) Error() string {
	return fmt.Sprintf("gateway answered %d %s", e.status, e.code)
}

// ssoSession is the gateway's answer to one sign-in
// (CreateSsoSession on the gateway contract).
type ssoSession struct {
	State             string `json:"state"`
	Provider          string `json:"provider"`
	User              string `json:"user"`
	Token             string `json:"token"`
	Expires           int64  `json:"expires"`
	Ticket            string `json:"ticket"`
	Name              string `json:"name"`
	SuggestedUsername string `json:"suggestedUsername"`
	UsernameTaken     bool   `json:"usernameTaken"`
}

// ssoKinds are the provider kinds the gateway's listing brings: each
// signs a browser in through a code the gateway resolves into a session.
var ssoKinds = map[string]bool{"feishu": true, "wecom": true}

// isSsoKind says whether a provider kind signs in through the gateway.
func isSsoKind(kind string) bool { return ssoKinds[kind] }

// ssoProviders answers the identity providers the gateway's listing
// names. A failed refresh keeps the last good answer; the first failure
// answers nothing — the login page then shows what this tier has itself.
// One refresh runs at a time, off the lock: a caller that finds one in
// flight is answered from the last listing at once, unless there is none
// yet — then it waits for that refresh's answer.
func (s *Server) ssoProviders(ctx context.Context) []Provider {
	c := &s.gwProviders
	for {
		c.mu.Lock()
		if c.tried && time.Since(c.fetched) < providerCacheTTL {
			list := c.list
			c.mu.Unlock()
			return list
		}
		if wait, tried, list := c.refresh, c.tried, c.list; wait != nil {
			c.mu.Unlock()
			if tried {
				return list
			}
			select {
			case <-wait:
			case <-ctx.Done():
				return nil
			}
			continue
		}
		c.refresh = make(chan struct{})
		wait := c.refresh
		c.mu.Unlock()

		list, err := s.fetchGatewayProviders(ctx)
		c.mu.Lock()
		c.tried, c.fetched = true, time.Now()
		if err == nil {
			c.list = list
		}
		list = c.list
		c.refresh = nil
		c.mu.Unlock()
		close(wait)
		return list
	}
}

// fetchGatewayProviders reads GET /api/v1/auth/sso/providers. A provider
// the listing cannot send a browser anywhere with is skipped — a
// half-listed provider must never appear on the login page.
func (s *Server) fetchGatewayProviders(ctx context.Context) ([]Provider, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var out struct {
		Providers []struct {
			ID           string `json:"id"`
			Kind         string `json:"kind"`
			Label        string `json:"label"`
			AuthorizeURL string `json:"authorizeUrl"`
			ClientID     string `json:"clientId"`
			AgentID      string `json:"agentId"`
			Scopes       string `json:"scopes"`
			AutoRegister bool   `json:"autoRegister"`
		} `json:"providers"`
	}
	if err := s.gatewayJSON(ctx, http.MethodGet, s.opts.Gateway+"/api/v1/auth/sso/providers", "", nil, &out); err != nil {
		return nil, err
	}
	list := make([]Provider, 0, len(out.Providers))
	for _, p := range out.Providers {
		if !isSsoKind(p.Kind) || p.ID == "" || p.AuthorizeURL == "" || p.ClientID == "" {
			continue
		}
		if p.Kind == "wecom" && p.AgentID == "" {
			// The sign-in URL names the app; a WeCom provider without one
			// is half-listed.
			continue
		}
		list = append(list, Provider{
			ID: p.ID, Kind: p.Kind, ClientID: p.ClientID, AgentID: p.AgentID,
			AuthorizeURL: strings.TrimRight(p.AuthorizeURL, "/"), Scopes: p.Scopes, Title: p.Label,
		})
	}
	return list, nil
}

// handleSsoStart sends the browser to the provider's authorize page with
// a state this tier keeps. A bindUser marks a binding round trip — the
// callback then joins the person to that account instead of signing them
// in.
func (s *Server) handleSsoStart(w http.ResponseWriter, r *http.Request, p Provider, bindUser string) {
	state := randomHex(16)
	verifier, challenge := pkce()
	withPKCE := p.Kind != "wecom" // WeCom's sign-in takes no PKCE
	if !withPKCE {
		verifier, challenge = "", ""
	}
	st := OAuthState{ProviderID: p.ID, CodeVerifier: verifier, BindUser: bindUser}
	if state == "" || (withPKCE && verifier == "") || s.opts.DB.PutOAuthState(state, st, roundTripTTL) != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "could not start the login flow"})
		return
	}
	var to string
	switch p.Kind {
	case "wecom":
		agent, _ := strconv.ParseInt(p.AgentID, 10, 64)
		// Inside the WeCom client the member is present already: the
		// OAuth page signs them in without a QR code. A browser gets the
		// QR page, which the desktop client can also answer with a
		// quick login.
		if inWeComClient(r) {
			to = wecom.ClientLoginURL(p.ClientID, agent, s.redirectURI(r), state)
		} else {
			to = wecom.LoginURL(p.ClientID, agent, s.redirectURI(r), state)
		}
	default:
		// The Feishu way: the client id, the callback, the listed scopes,
		// the state and a PKCE challenge whose verifier stays here.
		q := url.Values{
			"client_id":           {p.ClientID},
			"redirect_uri":        {s.redirectURI(r)},
			"response_type":       {"code"},
			"state":               {state},
			"code_challenge":      {challenge},
			"code_challenge_type": {"S256"},
		}
		if p.Scopes != "" {
			q.Set("scope", p.Scopes)
		}
		to = p.AuthorizeURL + "?" + q.Encode()
	}
	s.parkTrip(w, state)
	http.Redirect(w, r, to, http.StatusFound)
}

// inWeComClient says whether the browser is the WeCom client's own.
func inWeComClient(r *http.Request) bool {
	return strings.Contains(strings.ToLower(r.Header.Get("User-Agent")), "wxwork")
}

// pkce is a code verifier for one round trip and its S256 challenge.
func pkce() (verifier, challenge string) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", ""
	}
	verifier = base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

// handleSsoCallback hands the code to the gateway and follows its answer:
// a session for the account, the link-account page for a person nobody is
// bound to, or — on a binding round trip — the join itself.
func (s *Server) handleSsoCallback(w http.ResponseWriter, r *http.Request, p Provider, st OAuthState, code string) {
	// A binding round trip asks the gateway for the person as a ticket, come
	// what may: with auto_register on, a plain login would make the person
	// an account of their own — not the signed-in account's to bind.
	res, err := s.gatewaySsoSession(r, p, code, st.CodeVerifier, st.BindUser != "")
	if st.BindUser != "" {
		s.finishBinding(w, r, st, res, err)
		return
	}
	fail := func(msg string) { s.loginFailed(w, r, msg) }
	if err != nil {
		fail(signInFailure(err))
		return
	}
	if res.State == "pending" {
		if res.Ticket == "" {
			fail("the sign-in carried no ticket — try again")
			return
		}
		id, err := s.opts.DB.PutLinkTicket(LinkTicket{
			ProviderID: p.ID, Ticket: res.Ticket, Name: res.Name,
			SuggestedUsername: res.SuggestedUsername, UsernameTaken: res.UsernameTaken,
		}, roundTripTTL)
		if err != nil {
			fail("could not hold the sign-in — try again")
			return
		}
		// The id rides the fragment: it never reaches an access log.
		http.Redirect(w, r, s.opts.BasePath+"/link-account#id="+id, http.StatusFound)
		return
	}
	sess := Session{Username: res.User, Credential: res.Token, ProviderID: p.ID, ProviderKind: p.Kind}
	if res.User == "" || res.Token == "" {
		fail("the sign-in named nobody — try again")
		return
	}
	if err := s.startSession(w, sess); err != nil {
		sessionFailed(err)
		fail(sessionFailure)
		return
	}
	http.Redirect(w, r, s.opts.BasePath+"/", http.StatusFound)
}

// loginFailed sends the browser back to the login page with the reason in
// the query; the page says it once and wipes it.
func (s *Server) loginFailed(w http.ResponseWriter, r *http.Request, msg string) {
	http.Redirect(w, r, s.opts.BasePath+"/login?error="+url.QueryEscape(msg), http.StatusFound)
}

// signInFailure words a refused sign-in for the login page: the gateway's
// code, not its body.
func signInFailure(err error) string {
	var gw *errGateway
	if errors.As(err, &gw) {
		switch gw.status {
		case http.StatusUnauthorized:
			return "the provider refused the sign-in — try again"
		case http.StatusBadGateway, http.StatusServiceUnavailable:
			return "the provider did not answer — try again in a moment"
		}
	}
	return "sign-in failed — try again"
}

// finishBinding completes a binding round trip: the person behind the
// provider identity joins the account that asked for it. That account's
// session must still be in the browser — the gateway takes it as the
// proof of control. The outcome lands on the profile page as a query word.
func (s *Server) finishBinding(w http.ResponseWriter, r *http.Request, st OAuthState, res ssoSession, err error) {
	land := func(outcome string) {
		http.Redirect(w, r, s.opts.BasePath+"/settings/profile?sso="+outcome, http.StatusFound)
	}
	sess, ok := s.sessionOf(r)
	if !ok || sess.Username != st.BindUser {
		land("signin")
		return
	}
	if err != nil {
		var gw *errGateway
		if errors.As(err, &gw) && gw.status == http.StatusConflict {
			land("taken")
			return
		}
		land("failed")
		return
	}
	switch res.State {
	case "pending":
		// Unbound: the session binds the person to its own account.
		status, err := s.gatewayLink(r.Context(), sess, st.ProviderID, res.Ticket)
		switch {
		case err != nil, status != http.StatusOK:
			if status == http.StatusConflict {
				land("taken")
			} else {
				land("failed")
			}
		default:
			land("linked")
		}
	case "linked", "created":
		// Bound already: done when it is this account's, not this
		// account's to take when it is somebody else's.
		if res.User == st.BindUser {
			land("linked")
		} else {
			land("taken")
		}
	default:
		land("failed")
	}
}

// gatewaySsoSession posts the code to the gateway's sign-in. The gateway
// answers 200 with the outcome; anything else comes back as an errGateway
// carrying the status. link is the binding round trip's mark.
func (s *Server) gatewaySsoSession(r *http.Request, p Provider, code, verifier string, link bool) (ssoSession, error) {
	var out ssoSession
	err := s.gatewayJSON(r.Context(), http.MethodPost, s.opts.Gateway+"/api/v1/auth/sso/session", "", map[string]any{
		"provider": p.ID, "code": code, "redirectUri": s.redirectURI(r), "codeVerifier": verifier, "link": link,
	}, &out)
	return out, err
}

// gatewayLink posts a binding with the session's credentials and answers
// the status (0 on a transport failure).
func (s *Server) gatewayLink(ctx context.Context, sess Session, provider, ticket string) (int, error) {
	var out struct {
		User string `json:"user"`
	}
	err := s.gatewayJSON(ctx, http.MethodPost, s.opts.Gateway+"/api/v1/auth/sso/identities", sess.Basic(),
		map[string]string{"provider": provider, "ticket": ticket, "user": sess.Username}, &out)
	var gw *errGateway
	if errors.As(err, &gw) {
		return gw.status, nil
	}
	if err != nil {
		return 0, err
	}
	return http.StatusOK, nil
}

// gatewayJSON is one JSON call to the gateway: authorization empty or a
// Basic value, body JSON-encoded when there is one, the answer decoded into
// out, a non-200 as an errGateway.
func (s *Server) gatewayJSON(ctx context.Context, method, target, authorization string, body, out any) error {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rdr)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		gw := &errGateway{status: resp.StatusCode}
		var env struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if json.NewDecoder(resp.Body).Decode(&env) == nil {
			gw.code = env.Error.Code
		}
		return gw
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}
