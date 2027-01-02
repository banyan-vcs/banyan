package webapp

// The WeCom sign-in (docs/web/web-layer.md §2a): the same round trip as
// the Feishu one, with the provider's own authorize entries — a QR page
// for a browser, an OAuth page inside the WeCom client — and no PKCE.

import (
	"net/http"
	"strings"
	"testing"
)

func TestWeComLoginRidesAGatewaySession(t *testing.T) {
	gw := &fakeSSO{listOK: true, listing: feishuListing + "," + wecomListing, answers: map[string]ssoSession{
		"good": {State: "linked", Provider: "wecom", User: "alice", Token: "banyan_s1", Expires: 1},
		"new":  {State: "pending", Provider: "wecom", Ticket: "t-1", Name: "张三", SuggestedUsername: "zhangsan"},
		"t-1":  {State: "created", Provider: "wecom", User: "zhangsan", Token: "banyan_s2"},
	}}
	stack, _ := newTestStack(t, gw.ServeHTTP)

	// The login page lists both providers, in the gateway's order.
	mode := getJSON(t, stack.URL+"/api/mode", "")
	providers, _ := mode["providers"].([]any)
	if len(providers) != 2 || providers[1].(map[string]any)["kind"] != "wecom" || providers[1].(map[string]any)["label"] != "企业微信登录" {
		t.Fatalf("providers = %v", mode["providers"])
	}

	// A browser: the QR page, naming the enterprise and the app, with a
	// state this tier keeps — and no PKCE, which the provider does not
	// take.
	to := start(t, stack.URL, "/api/auth/wecom")
	q := to.Query()
	if to.Host != "login.work.weixin.qq.com" || to.Path != "/wwlogin/sso/login" || to.Fragment != "" ||
		q.Get("login_type") != "CorpApp" || q.Get("appid") != "ww1" || q.Get("agentid") != "1000002" ||
		q.Get("redirect_uri") != stack.URL+"/auth/callback" || q.Get("state") == "" || q.Has("code_challenge") {
		t.Fatalf("a browser's sign-in = %s", to)
	}
	state := q.Get("state")

	// The WeCom client's own browser: the OAuth page, which signs the
	// member in without a QR code.
	to = start(t, stack.URL, "/api/auth/wecom", asBrowser(wecomClientUA))
	q = to.Query()
	if to.Host != "open.weixin.qq.com" || to.Path != "/connect/oauth2/authorize" || to.Fragment != "wechat_redirect" ||
		q.Get("response_type") != "code" || q.Get("scope") != "snsapi_base" || q.Get("appid") != "ww1" || q.Get("agentid") != "1000002" ||
		q.Get("redirect_uri") != stack.URL+"/auth/callback" || q.Has("code_challenge") {
		t.Fatalf("the client's sign-in = %s", to)
	}

	// The code comes back to the gateway with no verifier; the session it
	// mints is the browser's, and is of the provider's kind.
	resp := callback(t, stack.URL, state, "good")
	if loc := resp.Header.Get("Location"); resp.StatusCode != http.StatusFound || loc != "/" {
		t.Fatalf("callback = %d → %q", resp.StatusCode, loc)
	}
	cookie := resp.Header.Get("Set-Cookie")
	sess := getJSON(t, stack.URL+"/api/session", cookie)
	if sess["user"] != "alice" || sess["sso"] != true {
		t.Fatalf("session = %v", sess)
	}
	if p, _ := sess["provider"].(map[string]any); p["kind"] != "wecom" || p["id"] != "wecom" {
		t.Fatalf("session provider = %v", sess["provider"])
	}
	gw.set(func(f *fakeSSO) {
		if v, present := f.lastSignIn["codeVerifier"]; present && v != "" {
			t.Errorf("no verifier is sent for WeCom: %v", f.lastSignIn)
		}
		if f.lastSignIn["provider"] != "wecom" || f.lastSignIn["code"] != "good" || f.lastSignIn["redirectUri"] != stack.URL+"/auth/callback" {
			t.Errorf("sign-in body = %v", f.lastSignIn)
		}
	})

	// A person nobody is bound to: the link-account page, whose calls name
	// the provider; the account it makes signs the browser in with a
	// session of the provider's kind.
	q = start(t, stack.URL, "/api/auth/wecom", asBrowser(wecomClientUA)).Query()
	resp = callback(t, stack.URL, q.Get("state"), "new")
	loc := resp.Header.Get("Location")
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "/link-account#id=") || resp.Header.Get("Set-Cookie") != "" {
		t.Fatalf("a pending sign-in = %d → %q", resp.StatusCode, loc)
	}
	id := strings.TrimPrefix(loc, "/link-account#id=")
	if status, body := post(t, stack.URL+"/api/link/describe", map[string]any{"id": id}); status != http.StatusOK ||
		body["provider"] != "wecom" || body["providerLabel"] != "企业微信登录" || body["name"] != "张三" {
		t.Fatalf("describe = %d %v", status, body)
	}
	cookie = ""
	if status, body := postCookie(t, stack.URL+"/api/link", &cookie, map[string]any{"id": id, "action": "new", "user": ""}); status != http.StatusOK ||
		body["user"] != "zhangsan" || cookie == "" {
		t.Fatalf("create = %d %v cookie %q", status, body, cookie)
	}
	if sess := getJSON(t, stack.URL+"/api/session", cookie); sess["user"] != "zhangsan" || sess["provider"].(map[string]any)["kind"] != "wecom" {
		t.Fatalf("the new account's session is of the provider's kind: %v", sess)
	}
}

// TestWeComBindingFromTheProfile: a binding round trip through WeCom lands
// the same outcomes as any identity provider's.
func TestWeComBindingFromTheProfile(t *testing.T) {
	gw := &fakeSSO{listOK: true, listing: wecomListing, answers: map[string]ssoSession{
		"unbound": {State: "pending", Provider: "wecom", Ticket: "t-2", Name: "张三"},
	}}
	stack, _ := newTestStack(t, gw.ServeHTTP)
	cookie := loginCookie(t, stack.URL, "alice")

	if r, _ := noRedirect(http.MethodGet, stack.URL+"/api/auth/wecom/link", ""); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("binding without a session = %d", r.StatusCode)
	}
	to := start(t, stack.URL, "/api/auth/wecom/link", withCookie(cookie), asBrowser(wecomClientUA))
	if to.Host != "open.weixin.qq.com" {
		t.Fatalf("a binding trip inside the client = %s", to)
	}
	resp := callback(t, stack.URL, to.Query().Get("state"), "unbound", withCookie(cookie))
	if loc := resp.Header.Get("Location"); resp.StatusCode != http.StatusFound || loc != "/settings/profile?sso=linked" {
		t.Fatalf("binding = %d → %q", resp.StatusCode, loc)
	}
	if gw.linkCalls != 1 || gw.lastLink["ticket"] != "t-2" || gw.lastLink["user"] != "alice" || gw.lastLink["provider"] != "wecom" {
		t.Fatalf("the binding call: %v", gw.lastLink)
	}
}

// TestWeComListingUnavailable: a parked sign-in whose provider the listing
// does not name makes no session — a session's kind is what keeps its
// token from riding to a source host. The listing is consulted before the
// gateway is asked, so nothing is bound or created and the ticket stays
// parked: the person retries once the listing is back.
func TestWeComListingUnavailable(t *testing.T) {
	gw := &fakeSSO{listOK: false, answers: map[string]ssoSession{
		"t-3": {State: "linked", Provider: "wecom", User: "alice", Token: "banyan_s3"},
	}}
	stack, db := newTestStack(t, gw.ServeHTTP)
	id := park(t, db, LinkTicket{ProviderID: "wecom", Ticket: "t-3", Name: "张三"})
	cookie := ""
	for _, action := range []string{"new", "existing"} {
		status, body := postCookie(t, stack.URL+"/api/link", &cookie, map[string]any{"id": id, "action": action, "user": "alice", "password": "demo"})
		if status != http.StatusBadGateway || cookie != "" || !strings.Contains(body["error"].(string), "listing is unavailable") {
			t.Fatalf("%s: a provider the listing does not name = %d %v cookie %q", action, status, body, cookie)
		}
	}
	gw.set(func(f *fakeSSO) {
		if f.lastSignIn != nil || f.linkCalls != 0 {
			t.Errorf("the gateway was asked to bind or create: signIn %v, link calls %d", f.lastSignIn, f.linkCalls)
		}
	})
	if _, still := db.PeekLinkTicket(id); !still {
		t.Error("the parked sign-in was spent on a listing that was not to be had")
	}
}
