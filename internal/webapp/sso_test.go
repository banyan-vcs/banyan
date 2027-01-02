package webapp

// The sign-in through an identity provider the gateway fronts
// (docs/web/web-layer.md §2a), against a scripted gateway: the browser is
// sent to the provider with PKCE, the code comes back to the gateway, and
// what the gateway answers decides where the browser lands — a session, the
// link-account page, or the profile page with the outcome of a binding.
import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeSSO is the gateway's three sign-in calls plus login and whoami,
// scripted by the test and counted.
type fakeSSO struct {
	mu            sync.Mutex
	listOK        bool
	answers       map[string]ssoSession // code → the sign-in's answer
	signInCode    int                   // the sign-in's status when not 200
	signInRefusal string                // the refusal's code ("" = SSO_DENIED)
	linkStatus    int                   // the binding's status
	linkCalls     int
	lastAuth      string
	lastSignIn    map[string]any
	lastLink      map[string]any
	who           string // the whoami body
}

func (f *fakeSSO) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch r.URL.Path {
	case "/api/v1/auth/sso/providers":
		if !f.listOK {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"providers":[{"id":"feishu","kind":"feishu","label":"飞书登录","authorizeUrl":"https://accounts.example/open-apis/authen/v1/authorize","clientId":"cli_1","scopes":"contact:user.email:readonly","autoRegister":false}]}`))
	case "/api/v1/auth/sso/session":
		f.lastSignIn = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&f.lastSignIn)
		if f.signInCode != 0 {
			w.WriteHeader(f.signInCode)
			code := f.signInRefusal
			if code == "" {
				code = "SSO_DENIED"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": code, "message": "refused"}})
			return
		}
		// Keyed by the code, or by the ticket of a create-from-ticket call.
		key, _ := f.lastSignIn["code"].(string)
		if key == "" {
			key, _ = f.lastSignIn["ticket"].(string)
		}
		_ = json.NewEncoder(w).Encode(f.answers[key])
	case "/api/v1/auth/sso/identities":
		f.linkCalls++
		f.lastAuth = r.Header.Get("Authorization")
		f.lastLink = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(&f.lastLink)
		if f.linkStatus != 0 {
			w.WriteHeader(f.linkStatus)
			return
		}
		_, _ = w.Write([]byte(`{"state":"linked","user":"alice","provider":"feishu","name":"张三","token":"banyan_x","expires":1}`))
	case "/api/v1/auth/login":
		_, _ = w.Write([]byte(`{"user":"alice","mustChange":false}`))
	case "/api/v1/auth/whoami":
		if f.who == "" {
			_, _ = w.Write([]byte(`{"user":"alice","mustChange":false,"identities":[]}`))
			return
		}
		_, _ = w.Write([]byte(f.who))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (f *fakeSSO) set(fn func(*fakeSSO)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// startFeishu sends the browser off and answers the redirect's query.
func startFeishu(t *testing.T, base, path, cookie string) url.Values {
	t.Helper()
	resp, err := noRedirect(http.MethodGet, base+path, cookie)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("%s = %d", path, resp.StatusCode)
	}
	target, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || target.Scheme == "" {
		t.Fatalf("%s redirects to %q", path, resp.Header.Get("Location"))
	}
	return target.Query()
}

func TestFeishuLoginRidesAGatewaySession(t *testing.T) {
	gw := &fakeSSO{listOK: true, answers: map[string]ssoSession{
		"good": {State: "linked", Provider: "feishu", User: "alice", Token: "banyan_s1", Expires: 1},
		"new":  {State: "pending", Provider: "feishu", Ticket: "t-1", Name: "张三", SuggestedUsername: "zhangsan"},
	}}
	stack, db := newTestStack(t, gw.ServeHTTP)

	// The login page lists the provider the gateway fronts.
	mode := getJSON(t, stack.URL+"/api/mode", "")
	if mode["sso"] != true {
		t.Fatalf("mode = %v", mode)
	}
	providers, _ := mode["providers"].([]any)
	if len(providers) != 1 || providers[0].(map[string]any)["kind"] != "feishu" || providers[0].(map[string]any)["label"] != "飞书登录" {
		t.Fatalf("providers = %v", mode["providers"])
	}
	_ = getJSON(t, stack.URL+"/api/mode", "")
	gw.set(func(f *fakeSSO) { f.listOK = false })
	// A failed refresh keeps the last good listing.
	mode = getJSON(t, stack.URL+"/api/mode", "")
	if providers, _ := mode["providers"].([]any); len(providers) != 1 {
		t.Fatalf("the last good listing must survive a failed refresh: %v", mode)
	}

	// Start: the provider's authorize page with the client id, PKCE and a
	// state this tier keeps.
	q := startFeishu(t, stack.URL, "/api/auth/feishu", "")
	if q.Get("client_id") != "cli_1" || q.Get("code_challenge_type") != "S256" || len(q.Get("code_challenge")) != 43 ||
		q.Get("scope") != "contact:user.email:readonly" || q.Get("state") == "" {
		t.Fatalf("authorize query = %v", q)
	}
	challenge := q.Get("code_challenge")
	state := q.Get("state")

	// The provider answers a code: the gateway trades it with the verifier
	// behind the challenge, and the session it mints is the browser's.
	resp := callback(t, stack.URL, state, "good")
	if loc := resp.Header.Get("Location"); resp.StatusCode != http.StatusFound || loc != "/" {
		t.Fatalf("callback = %d → %q", resp.StatusCode, loc)
	}
	cookie := resp.Header.Get("Set-Cookie")
	gw.set(func(f *fakeSSO) {
		f.who = `{"user":"alice","mustChange":false,"identities":[{"provider":"feishu","name":"张三","linkedAt":7}]}`
	})
	sess := getJSON(t, stack.URL+"/api/session", cookie)
	if sess["user"] != "alice" || sess["sso"] != true {
		t.Fatalf("session = %v", sess)
	}
	if p, _ := sess["provider"].(map[string]any); p["kind"] != "feishu" || p["id"] != "feishu" {
		t.Fatalf("session provider = %v", sess["provider"])
	}
	if ids, _ := sess["identities"].([]any); len(ids) != 1 {
		t.Fatalf("the session carries the account's identities: %v", sess["identities"])
	}
	gw.set(func(f *fakeSSO) {
		sum := sha256.Sum256([]byte(f.lastSignIn["codeVerifier"].(string)))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != challenge {
			t.Errorf("the verifier does not match the challenge sent: %v", f.lastSignIn)
		}
		if f.lastSignIn["provider"] != "feishu" || f.lastSignIn["code"] != "good" || f.lastSignIn["redirectUri"] != stack.URL+"/auth/callback" || f.lastSignIn["link"] != false {
			t.Errorf("sign-in body = %v", f.lastSignIn)
		}
	})

	// A refusal lands on the login page with a plain word, no session.
	gw.set(func(f *fakeSSO) { f.signInCode = http.StatusUnauthorized })
	resp = callback(t, stack.URL, startFeishu(t, stack.URL, "/api/auth/feishu", "").Get("state"), "good")
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(resp.Header.Get("Location"), "/login?error=the+provider+refused") || resp.Header.Get("Set-Cookie") != "" {
		t.Fatalf("a refused sign-in = %d → %q", resp.StatusCode, resp.Header.Get("Location"))
	}
	gw.set(func(f *fakeSSO) { f.signInCode = http.StatusBadGateway })
	resp = callback(t, stack.URL, startFeishu(t, stack.URL, "/api/auth/feishu", "").Get("state"), "good")
	if !strings.Contains(resp.Header.Get("Location"), "did+not+answer") {
		t.Fatalf("an unreachable provider = %q", resp.Header.Get("Location"))
	}
	gw.set(func(f *fakeSSO) {
		f.signInCode = 0
		f.answers["nobody"] = ssoSession{State: "linked", Provider: "feishu"}
	})
	resp = callback(t, stack.URL, startFeishu(t, stack.URL, "/api/auth/feishu", "").Get("state"), "nobody")
	if !strings.Contains(resp.Header.Get("Location"), "named+nobody") || resp.Header.Get("Set-Cookie") != "" {
		t.Fatalf("an answer that names nobody = %q", resp.Header.Get("Location"))
	}

	// A person nobody is bound to: the gateway's ticket is parked and the
	// browser is sent to the link-account page with the row's id.
	q = startFeishu(t, stack.URL, "/api/auth/feishu", "")
	resp = callback(t, stack.URL, q.Get("state"), "new")
	loc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "/link-account#id=") || resp.Header.Get("Set-Cookie") != "" {
		t.Fatalf("a pending sign-in = %d → %q", resp.StatusCode, loc)
	}
	parked, ok := db.TakeLinkTicket(strings.TrimPrefix(loc, "/link-account#id="))
	if !ok || parked.Ticket != "t-1" || parked.Name != "张三" || parked.SuggestedUsername != "zhangsan" || parked.UsernameTaken {
		t.Fatalf("parked = %+v, %t", parked, ok)
	}

	// A state is single use; an unknown provider and a stale state are
	// refused.
	resp = callback(t, stack.URL, q.Get("state"), "new")
	if !strings.Contains(resp.Header.Get("Location"), "bad+or+expired+state") {
		t.Fatalf("a replayed state = %q", resp.Header.Get("Location"))
	}
	if r, _ := noRedirect(http.MethodGet, stack.URL+"/api/auth/nope", ""); r.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown provider = %d", r.StatusCode)
	}
}

func TestFeishuBindingFromTheProfile(t *testing.T) {
	gw := &fakeSSO{listOK: true, answers: map[string]ssoSession{
		"unbound": {State: "pending", Provider: "feishu", Ticket: "t-2", Name: "张三"},
		"mine":    {State: "linked", Provider: "feishu", User: "alice", Token: "banyan_s2"},
		"theirs":  {State: "linked", Provider: "feishu", User: "bob", Token: "banyan_s3"},
	}}
	stack, _ := newTestStack(t, gw.ServeHTTP)
	cookie := loginCookie(t, stack.URL, "alice")

	// The binding round trip needs the session; without it there is no
	// account to bind to.
	if r, _ := noRedirect(http.MethodGet, stack.URL+"/api/auth/feishu/link", ""); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("binding without a session = %d", r.StatusCode)
	}
	bind := func(code string) *http.Response {
		q := startFeishu(t, stack.URL, "/api/auth/feishu/link", cookie)
		return callback(t, stack.URL, q.Get("state"), code, withCookie(cookie))
	}

	// Unbound: the session binds the person — its own credential is the
	// proof the gateway is given — and the profile page hears "linked".
	resp := bind("unbound")
	if loc := resp.Header.Get("Location"); resp.StatusCode != http.StatusFound || loc != "/settings/profile?sso=linked" {
		t.Fatalf("binding = %d → %q", resp.StatusCode, loc)
	}
	want := "Basic " + base64Of("alice:pw")
	if gw.linkCalls != 1 || gw.lastAuth != want || gw.lastLink["ticket"] != "t-2" || gw.lastLink["user"] != "alice" || gw.lastLink["provider"] != "feishu" {
		t.Fatalf("the binding call: auth %q, body %v", gw.lastAuth, gw.lastLink)
	}
	// The round trip asked the gateway for the person with link set: with
	// auto_register on, a plain sign-in would have made them an account of
	// their own instead of a ticket for this account to bind.
	gw.set(func(f *fakeSSO) {
		if f.lastSignIn["link"] != true || f.lastSignIn["code"] != "unbound" {
			t.Errorf("the binding round trip's sign-in body = %v", f.lastSignIn)
		}
	})

	// Bound to this account already: done. To somebody else: not theirs.
	if loc := bind("mine").Header.Get("Location"); loc != "/settings/profile?sso=linked" {
		t.Fatalf("already this account's = %q", loc)
	}
	if loc := bind("theirs").Header.Get("Location"); loc != "/settings/profile?sso=taken" {
		t.Fatalf("somebody else's = %q", loc)
	}
	// The gateway's own conflict, and its refusal.
	gw.set(func(f *fakeSSO) { f.linkStatus = http.StatusConflict })
	if loc := bind("unbound").Header.Get("Location"); loc != "/settings/profile?sso=taken" || gw.linkCalls != 2 {
		t.Fatalf("a conflict from the gateway = %q after %d calls", loc, gw.linkCalls)
	}
	gw.set(func(f *fakeSSO) { f.linkStatus = http.StatusForbidden })
	if loc := bind("unbound").Header.Get("Location"); loc != "/settings/profile?sso=failed" || gw.linkCalls != 3 {
		t.Fatalf("a refusal from the gateway = %q after %d calls", loc, gw.linkCalls)
	}
	gw.set(func(f *fakeSSO) { f.linkStatus = 0 })

	// The session that asked must still be the one in the browser: a
	// callback that arrives signed out — or as someone else — binds nothing.
	q := startFeishu(t, stack.URL, "/api/auth/feishu/link", cookie)
	resp = callback(t, stack.URL, q.Get("state"), "unbound")
	if loc := resp.Header.Get("Location"); loc != "/settings/profile?sso=signin" || gw.linkCalls != 3 {
		t.Fatalf("signed out = %q after %d binding calls", loc, gw.linkCalls)
	}
	q = startFeishu(t, stack.URL, "/api/auth/feishu/link", cookie)
	resp = callback(t, stack.URL, q.Get("state"), "unbound", withCookie(loginCookie(t, stack.URL, "bob")))
	if loc := resp.Header.Get("Location"); loc != "/settings/profile?sso=signin" || gw.linkCalls != 3 {
		t.Fatalf("as someone else = %q after %d binding calls", loc, gw.linkCalls)
	}
}

// TestFeishuSessionTokenStaysHome: a Feishu session's credential is a
// banyan token; it is never offered to an import source as a "session"
// credential the way a provider's token is.
func TestFeishuSessionTokenStaysHome(t *testing.T) {
	stack, _ := newTestStack(t, (&fakeSSO{listOK: true}).ServeHTTP)
	s := New(Options{Gateway: stack.URL})
	_, err := s.sourceAuthorization(Session{Username: "alice", Credential: "banyan_s1", ProviderID: "feishu", ProviderKind: "feishu"},
		"https://gitlab.example/x/y.git", "session", "")
	if err == nil || !strings.Contains(err.Error(), "banyan session token") {
		t.Fatalf("a Feishu session must not ride to a source host: %v", err)
	}
}

// TestProvidersListing: the gateway's listing is read on demand, trusted
// for its TTL, kept through a failed refresh — and the first failure
// answers nothing.
func TestProvidersListing(t *testing.T) {
	gw := &fakeSSO{}
	gws := httptest.NewServer(http.HandlerFunc(gw.ServeHTTP))
	t.Cleanup(gws.Close)
	srv := New(Options{Gateway: gws.URL, DB: mustDB(t), Client: gws.Client()})
	if list := srv.feishuProviders(t.Context()); len(list) != 0 {
		t.Fatalf("the first failure answers nothing: %+v", list)
	}
	gw.set(func(f *fakeSSO) { f.listOK = true })
	if list := srv.feishuProviders(t.Context()); len(list) != 0 {
		t.Fatalf("inside the TTL the listing is not asked for again: %+v", list)
	}
	srv.gwProviders.fetched = time.Now().Add(-2 * providerCacheTTL)
	list := srv.feishuProviders(t.Context())
	if len(list) != 1 || list[0].ID != "feishu" || list[0].Kind != "feishu" || list[0].ClientID != "cli_1" ||
		list[0].AuthorizeURL != "https://accounts.example/open-apis/authen/v1/authorize" || list[0].Title != "飞书登录" ||
		list[0].Scopes != "contact:user.email:readonly" || list[0].ClientSecret != "" {
		t.Fatalf("after the TTL the listing is read again: %+v", list)
	}
	if label := list[0].Label(); label != "飞书登录" {
		t.Fatalf("the operator's name is the login page's: %q", label)
	}
	if def := (Provider{Kind: "feishu"}).Label(); def != "Feishu · 飞书" {
		t.Fatalf("a provider without a name: %q", def)
	}
	gw.set(func(f *fakeSSO) { f.listOK = false })
	srv.gwProviders.fetched = time.Now().Add(-2 * providerCacheTTL)
	if list := srv.feishuProviders(t.Context()); len(list) != 1 {
		t.Fatalf("a failed refresh keeps the last good listing: %+v", list)
	}
}

// TestProvidersListingRefreshesOffTheLock: the refresh asks the gateway
// without holding the cache's lock. The first load waits for the one
// refresh in flight however many callers ask — one round trip, not one
// each; a later refresh, with a listing to serve, answers at once from the
// old listing while the gateway is still thinking.
func TestProvidersListingRefreshesOffTheLock(t *testing.T) {
	// Two listings the gateway may answer with. The refresh does not read
	// them: the first names one provider, the second another.
	const (
		firstListing  = `{"id":"feishu","kind":"feishu","label":"飞书登录","authorizeUrl":"https://accounts.example/open-apis/authen/v1/authorize","clientId":"cli_1"}`
		secondListing = `{"id":"lark","kind":"feishu","label":"Lark","authorizeUrl":"https://accounts.larksuite.com/open-apis/authen/v1/authorize","clientId":"cli_2"}`
	)
	var calls atomic.Int32
	var listing atomic.Value // what the next answer names
	listing.Store(firstListing)
	gates := make(chan chan struct{}, 8)
	gws := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		<-<-gates // the test lets each answer go when it says so
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"providers":[` + listing.Load().(string) + `]}`))
	}))
	t.Cleanup(gws.Close)
	srv := New(Options{Gateway: gws.URL, DB: mustDB(t), Client: gws.Client()})
	awaitCall := func(n int32) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for calls.Load() < n {
			if time.Now().After(deadline) {
				t.Fatalf("the gateway was asked %d times, want at least %d", calls.Load(), n)
			}
			time.Sleep(2 * time.Millisecond)
		}
	}

	// The first load: five callers, one refresh, all answered by it.
	gate := make(chan struct{})
	gates <- gate
	const askers = 5
	results := make([][]Provider, askers)
	var wg sync.WaitGroup
	for i := range askers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = srv.feishuProviders(t.Context())
		}()
	}
	awaitCall(1)
	time.Sleep(20 * time.Millisecond) // the other four find the refresh in flight
	close(gate)
	wg.Wait()
	for i, list := range results {
		if len(list) != 1 || list[0].ID != "feishu" {
			t.Fatalf("caller %d of the first load: %+v, want the one listing", i, list)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("the first load asked the gateway %d times, want once", n)
	}

	// The listing goes stale; one caller goes for a refresh that now names
	// another provider — and a second caller is answered from the old
	// listing without waiting for it.
	listing.Store(secondListing)
	gate = make(chan struct{})
	gates <- gate
	srv.gwProviders.fetched = time.Now().Add(-2 * providerCacheTTL)
	refreshed := make(chan []Provider, 1)
	go func() { refreshed <- srv.feishuProviders(t.Context()) }()
	awaitCall(2)
	began := time.Now()
	list := srv.feishuProviders(t.Context())
	if d := time.Since(began); d > time.Second {
		t.Fatalf("a caller behind a refresh in flight waited %s for the lock", d)
	}
	if len(list) != 1 || list[0].ID != "feishu" {
		t.Fatalf("while the refresh is in flight the old listing is served: %+v", list)
	}
	close(gate)
	if list := <-refreshed; len(list) != 1 || list[0].ID != "lark" {
		t.Fatalf("the refresh brought the new listing: %+v", list)
	}
	if list := srv.feishuProviders(t.Context()); len(list) != 1 || list[0].ID != "lark" {
		t.Fatalf("after the refresh the new listing is served: %+v", list)
	}
}

// --- helpers ---

func getJSON(t *testing.T, url, cookie string) map[string]any {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out
}

// callback replays the provider's redirect with a code, with or without
// the browser's cookie (the callback is a top-level navigation: the
// session cookie rides along).
func callback(t *testing.T, base, state, code string, opts ...func(*http.Request)) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, base+"/auth/callback?code="+code+"&state="+state, nil)
	for _, o := range opts {
		o(req)
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func withCookie(cookie string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Cookie", cookie) }
}

// loginCookie signs a user in with a local password and answers the cookie.
func loginCookie(t *testing.T, base, user string) string {
	t.Helper()
	resp := postJSON(t, base+"/api/login", map[string]string{"user": user, "password": "pw"})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login = %d", resp.StatusCode)
	}
	return resp.Header.Get("Set-Cookie")
}

func mustDB(t *testing.T) *DB {
	t.Helper()
	db, err := OpenDB("sqlite:" + t.TempDir() + "/web.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}
