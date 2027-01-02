package webapp

// session_failure_test.go — T305 (docs/operations/testing.md): a session
// that cannot be opened says one sentence, at each of the four places a
// session is opened, and keeps the store's words for the log — they name
// a path or a statement, and a redirect's query travels (history,
// referrers, access logs). And the OAuth callback follows the address the
// deployment names, whatever headers a request brings.
import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

// readOnly turns the stack's sqlite read-only: a callback still finds its
// parked state, and the session's write fails — as it would on a full
// disk or a lost connection.
func readOnly(t *testing.T, db *DB) {
	t.Helper()
	if err := db.orm.Exec("PRAGMA query_only = 1").Error; err != nil {
		t.Fatal(err)
	}
}

func TestSessionFailureStaysOffTheUrl(t *testing.T) {
	gw := &fakeSSO{listOK: true, answers: map[string]ssoSession{
		"good": {State: "linked", Provider: "feishu", User: "alice", Token: "banyan_s1", Expires: 1},
	}}
	stack, db := newTestStack(t, gw.ServeHTTP)
	state := start(t, stack.URL, "/api/auth/feishu").Query().Get("state")
	// A sign-in parked for the link-account page, before the store closes.
	id := park(t, db, LinkTicket{ProviderID: "feishu", Ticket: "t-9", Name: "张三", SuggestedUsername: "zhangsan"})
	readOnly(t, db)

	// The sign-in's session: the login page with one sentence, no cookie,
	// and nothing of the store on the URL.
	resp := callback(t, stack.URL, state, "good")
	loc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "/login?error=could+not+open+a+session") {
		t.Fatalf("a session that cannot be opened = %d → %q", resp.StatusCode, loc)
	}
	if strings.Contains(strings.ToLower(loc), "readonly") || strings.Contains(strings.ToLower(loc), "database") || sessionCookie(resp.Header) != "" {
		t.Fatalf("the store's words or a cookie travel: %q", loc)
	}

	// The password login: the same sentence in the envelope, and the same
	// silence about the store.
	resp = postJSON(t, stack.URL+"/api/login", map[string]string{"user": "alice", "password": "demo"})
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError || !strings.Contains(string(body), "could not open a session") {
		t.Fatalf("a password login that cannot open a session = %d %s", resp.StatusCode, body)
	}
	if strings.Contains(strings.ToLower(string(body)), "readonly") || strings.Contains(strings.ToLower(string(body)), "database") {
		t.Fatalf("the store's words travel: %s", body)
	}

	// The link-account page's call: the gateway bound the person, the
	// session cannot be written — the same sentence, and no cookie.
	cookie := ""
	status, out := postCookie(t, stack.URL+"/api/link", &cookie, map[string]any{"id": id, "action": "existing", "user": "alice", "password": "pw"})
	if status != http.StatusInternalServerError || cookie != "" || !strings.Contains(fmt.Sprint(out["error"]), "could not open a session") {
		t.Fatalf("a link that cannot open a session = %d %v cookie %q", status, out, cookie)
	}
	if said := strings.ToLower(fmt.Sprint(out)); strings.Contains(said, "readonly") || strings.Contains(said, "database") {
		t.Fatalf("the store's words travel: %v", out)
	}
}

func TestOAuthSessionFailureStaysOffTheUrl(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/token":
			_, _ = w.Write([]byte(`{"access_token":"gl-token-1"}`))
		case "/api/v4/user":
			_, _ = w.Write([]byte(`{"username":"alice","name":"Alice"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(fake.Close)
	t.Setenv("BANYAN_OAUTH_PROVIDERS", fmt.Sprintf(
		`[{"id":"gitlab","kind":"gitlab","url":%q,"client_id":"cid","client_secret":"sec"}]`, fake.URL))
	stack, db := newTestStack(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) })
	resp, err := noRedirect(http.MethodGet, stack.URL+"/api/auth/gitlab", "")
	if err != nil {
		t.Fatal(err)
	}
	target := resp.Header.Get("Location")
	trip := tripOf(t, resp)
	resp.Body.Close()
	state := target[strings.Index(target, "state=")+len("state="):]
	readOnly(t, db)

	// The provider's token is good and the person is known; the session
	// is what cannot be written.
	resp, err = noRedirect(http.MethodGet, stack.URL+"/auth/callback?code=c1&state="+state, trip)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "/login?error=could+not+open+a+session") {
		t.Fatalf("an OAuth session that cannot be opened = %d → %q", resp.StatusCode, loc)
	}
	if strings.Contains(strings.ToLower(loc), "readonly") || sessionCookie(resp.Header) != "" {
		t.Fatalf("the store's words or a cookie travel: %q", loc)
	}
}

// TestOAuthTransportFailureStaysOffTheRedirect: a provider that does not
// answer sends the browser to the login page with one sentence — the
// transport's words (a host, a port, a dial error) stay in the log.
func TestOAuthTransportFailureStaysOffTheRedirect(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close() // a port nobody listens on any more
	t.Setenv("BANYAN_OAUTH_PROVIDERS", fmt.Sprintf(
		`[{"id":"gitlab","kind":"gitlab","url":%q,"client_id":"cid","client_secret":"sec"}]`, dead.URL))
	stack, _ := newTestStack(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotFound) })
	resp, err := noRedirect(http.MethodGet, stack.URL+"/api/auth/gitlab", "")
	if err != nil {
		t.Fatal(err)
	}
	target := resp.Header.Get("Location")
	trip := tripOf(t, resp)
	resp.Body.Close()
	state := target[strings.Index(target, "state=")+len("state="):]

	resp, err = noRedirect(http.MethodGet, stack.URL+"/auth/callback?code=c1&state="+state, trip)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "/login?error=the+login+provider+did+not+answer") {
		t.Fatalf("a provider that does not answer = %d → %q", resp.StatusCode, loc)
	}
	if strings.Contains(loc, "127.0.0.1") || strings.Contains(strings.ToLower(loc), "dial") || strings.Contains(strings.ToLower(loc), "refused") {
		t.Fatalf("the transport's words travel: %q", loc)
	}
}

// publicStack boots a web tier with the given public address against the
// sign-in fake.
func publicStack(t *testing.T, publicURL string) (*httptest.Server, *fakeSSO) {
	t.Helper()
	gw := &fakeSSO{listOK: true, listing: feishuListing + "," + wecomListing}
	fake := httptest.NewServer(gw)
	t.Cleanup(fake.Close)
	db, err := OpenDB("sqlite:" + filepath.Join(t.TempDir(), "web.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	srv := New(Options{Gateway: fake.URL, DistDir: t.TempDir(), DB: db, Client: fake.Client(), PublicURL: publicURL})
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	return hs, gw
}

func TestRedirectURIFollowsPublicURL(t *testing.T) {
	// Named: the callback is the named address whatever the request says
	// — a forwarded proto, a Host of somebody else's choosing — and the
	// trailing slash is dropped.
	stack, gw := publicStack(t, "https://code.example.com/-/banyan/")
	forged := func(r *http.Request) {
		r.Host = "evil.example:3000"
		r.Header.Set("X-Forwarded-Proto", "http")
	}
	q := start(t, stack.URL, "/api/auth/feishu", forged).Query()
	if got := q.Get("redirect_uri"); got != "https://code.example.com/-/banyan/auth/callback" {
		t.Fatalf("redirect_uri = %q, want the named address", got)
	}
	state := q.Get("state")
	gw.set(func(f *fakeSSO) {
		f.answers = map[string]ssoSession{"good": {State: "linked", Provider: "feishu", User: "alice", Token: "banyan_s1", Expires: 1}}
	})
	if resp := callback(t, stack.URL, state, "good"); sessionCookie(resp.Header) == "" {
		t.Fatal("the sign-in itself must go through")
	}
	gw.set(func(f *fakeSSO) {
		if got := f.lastSignIn["redirectUri"]; got != "https://code.example.com/-/banyan/auth/callback" {
			t.Errorf("the sign-in body names %v", got)
		}
	})
	// The WeCom entries take the same address.
	q = start(t, stack.URL, "/api/auth/wecom", forged).Query()
	if got := q.Get("redirect_uri"); got != "https://code.example.com/-/banyan/auth/callback" {
		t.Fatalf("the WeCom entry's redirect_uri = %q, want the named address", got)
	}

	// Unnamed: the request's headers say — the proto a proxy passes, the
	// Host it kept.
	stack, _ = publicStack(t, "")
	q = start(t, stack.URL, "/api/auth/feishu", func(r *http.Request) { r.Header.Set("X-Forwarded-Proto", "https") }).Query()
	if got := q.Get("redirect_uri"); got != "https://"+strings.TrimPrefix(stack.URL, "http://")+"/auth/callback" {
		t.Fatalf("redirect_uri = %q, want the request's own address under the forwarded proto", got)
	}
}
