package webapp

// trip_test.go — T307 (docs/operations/testing.md): a login callback is
// bound to the browser that started the round trip. The state alone does
// not bind it: whoever starts a trip reads its state off the redirect, and
// a callback link built from it — their code, their state — played to
// another browser would sign that browser in as them. The round-trip
// cookie was set in the starting browser alone; a callback without it is
// refused before the parked state is taken.
import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestCallbackIsBoundToItsBrowser(t *testing.T) {
	gw := &fakeSSO{listOK: true, answers: map[string]ssoSession{
		"good": {State: "linked", Provider: "feishu", User: "alice", Token: "banyan_s1", Expires: 1},
	}}
	stack, _ := newTestStack(t, gw.ServeHTTP)
	state := start(t, stack.URL, "/api/auth/feishu").Query().Get("state")

	// The trip's cookie: the state itself, for the browser alone, for one
	// round trip, on the session cookie's path.
	resp, err := noRedirect(http.MethodGet, stack.URL+"/api/auth/feishu", "")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	target, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	var trip *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == tripCookieName {
			trip = c
		}
	}
	if trip == nil {
		t.Fatalf("the start sets no round-trip cookie: %v", resp.Header.Values("Set-Cookie"))
	}
	if trip.Value != target.Query().Get("state") || !trip.HttpOnly || trip.SameSite != http.SameSiteLaxMode ||
		trip.MaxAge != int(roundTripTTL.Seconds()) || trip.Path != "/" {
		t.Fatalf("the round-trip cookie = %+v", trip)
	}

	// From a browser that never started the trip: refused, and the parked
	// state is not spent on it.
	resp = callbackElsewhere(t, stack.URL, state, "good")
	if loc := resp.Header.Get("Location"); resp.StatusCode != http.StatusFound || !strings.HasPrefix(loc, "/login?error=") {
		t.Fatalf("a callback from another browser = %d → %q", resp.StatusCode, loc)
	}
	if sessionCookie(resp.Header) != "" {
		t.Fatal("a callback from another browser planted a session")
	}

	// The browser that started it finishes the trip, and the cookie goes
	// with it.
	resp = callback(t, stack.URL, state, "good")
	if loc := resp.Header.Get("Location"); resp.StatusCode != http.StatusFound || loc != "/" || sessionCookie(resp.Header) == "" {
		t.Fatalf("the starting browser's callback = %d → %q cookie %q", resp.StatusCode, loc, sessionCookie(resp.Header))
	}
	cleared := false
	for _, c := range resp.Cookies() {
		if c.Name == tripCookieName && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatalf("the callback leaves the round-trip cookie: %v", resp.Header.Values("Set-Cookie"))
	}
}
