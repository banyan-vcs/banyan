package webapp

// The link-account page (docs/web/web-layer.md §2a): a first sign-in that
// found no account behind the person is finished here — by linking an
// account with its password, or by creating one — against the scripted
// gateway of sso_test.go.
import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestLinkAccountPage(t *testing.T) {
	gw := &fakeSSO{listOK: true, answers: map[string]ssoSession{
		"t-9":  {State: "linked", Provider: "feishu", User: "alice", Token: "banyan_s9"},
		"t-10": {State: "created", Provider: "feishu", User: "zhangsan", Token: "banyan_s10"},
	}}
	stack, db := newTestStack(t, gw.ServeHTTP)

	// The page carries the forms and the calls, and never a ticket.
	resp, err := http.Get(stack.URL + "/link-account")
	if err != nil {
		t.Fatal(err)
	}
	page := readAll(t, resp)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") ||
		!strings.Contains(page, "/api/link/describe") || !strings.Contains(page, "/api/link'") || strings.Contains(page, "t-9") {
		t.Fatalf("page = %d %s", resp.StatusCode, page)
	}

	// What the page shows: who the provider named, the provider's label and
	// the name a new account would take. Reading does not spend the row.
	id := park(t, db, LinkTicket{ProviderID: "feishu", Ticket: "t-9", Name: "张三", SuggestedUsername: "zhangsan"})
	for i := 0; i < 2; i++ {
		status, body := post(t, stack.URL+"/api/link/describe", map[string]any{"id": id})
		if status != http.StatusOK || body["provider"] != "feishu" || body["providerLabel"] != "飞书登录" ||
			body["name"] != "张三" || body["suggestedUsername"] != "zhangsan" || body["usernameTaken"] != false {
			t.Fatalf("describe = %d %v", status, body)
		}
	}
	if status, body := post(t, stack.URL+"/api/link/describe", map[string]any{"id": "nope"}); status != http.StatusNotFound || !strings.Contains(body["error"].(string), "expired") {
		t.Fatalf("an unknown id = %d %v", status, body)
	}

	// Linking: a wrong password is refused in the page's own words and the
	// row stays — a mistyped password is not the end of the sign-in. The
	// right one signs the browser in, with the ticket the gateway gets.
	gw.set(func(f *fakeSSO) { f.linkStatus = http.StatusUnauthorized })
	status, body := post(t, stack.URL+"/api/link", map[string]any{"id": id, "action": "existing", "user": "alice", "password": "wrong"})
	if status != http.StatusUnauthorized || body["error"] != "wrong user or password" {
		t.Fatalf("a wrong password = %d %v", status, body)
	}
	if status, _ := post(t, stack.URL+"/api/link/describe", map[string]any{"id": id}); status != http.StatusOK {
		t.Fatalf("a refusal must not spend the row: %d", status)
	}
	cookie := ""
	gw.set(func(f *fakeSSO) { f.linkStatus = 0 })
	status, body = postCookie(t, stack.URL+"/api/link", &cookie, map[string]any{"id": id, "action": "existing", "user": "alice", "password": "pw"})
	if status != http.StatusOK || body["user"] != "alice" || body["state"] != "linked" || cookie == "" {
		t.Fatalf("link = %d %v cookie %q", status, body, cookie)
	}
	if gw.lastLink["ticket"] != "t-9" || gw.lastLink["user"] != "alice" || gw.lastLink["password"] != "pw" || gw.lastLink["id"] != nil {
		t.Fatalf("the gateway got the ticket, never the row id: %v", gw.lastLink)
	}
	if sess := getJSON(t, stack.URL+"/api/session", cookie); sess["user"] != "alice" || sess["provider"].(map[string]any)["kind"] != "feishu" {
		t.Fatalf("the browser is signed in through the provider: %v", sess)
	}
	if status, _ := post(t, stack.URL+"/api/link/describe", map[string]any{"id": id}); status != http.StatusNotFound {
		t.Fatalf("a spent sign-in = %d", status)
	}
	// Spending it again is refused even with the right password.
	if status, _ := post(t, stack.URL+"/api/link", map[string]any{"id": id, "action": "existing", "user": "alice", "password": "pw"}); status != http.StatusNotFound {
		t.Fatalf("a spent sign-in completes again: %d", status)
	}

	// Creating: the gateway's conflicts in the page's words, then a new
	// account under the name the page offered — or the one chosen.
	id = park(t, db, LinkTicket{ProviderID: "feishu", Ticket: "t-10", Name: "李四", SuggestedUsername: "lisi"})
	for code, want := range map[string]struct {
		http int
		msg  string
	}{
		"CONFLICT_SSO_NAME":   {http.StatusConflict, "taken"},
		"CONFLICT_SSO_LINKED": {http.StatusConflict, "bound to another account"},
		"SSO_TICKET":          {http.StatusBadRequest, "expired"},
		"SSO_DENIED":          {http.StatusUnauthorized, "refused"},
		"INVALID_ARG":         {http.StatusBadRequest, "will not do"},
		"other":               {http.StatusForbidden, "failed"},
	} {
		gw.set(func(f *fakeSSO) { f.signInCode, f.signInRefusal = want.http, code })
		status, body := post(t, stack.URL+"/api/link", map[string]any{"id": id, "action": "new", "user": "lisi"})
		if body["error"] == nil || !strings.Contains(body["error"].(string), want.msg) {
			t.Fatalf("%s: the page hears %d %v", code, status, body)
		}
	}
	gw.set(func(f *fakeSSO) { f.signInCode = 0 })
	cookie = ""
	status, body = postCookie(t, stack.URL+"/api/link", &cookie, map[string]any{"id": id, "action": "new"})
	if status != http.StatusOK || body["user"] != "zhangsan" || body["state"] != "created" || cookie == "" {
		t.Fatalf("create = %d %v", status, body)
	}
	if gw.lastSignIn["ticket"] != "t-10" || gw.lastSignIn["username"] != "" || gw.lastSignIn["provider"] != "feishu" {
		t.Fatalf("the create call = %v", gw.lastSignIn)
	}

	// Malformed asks answer 400 before anything reaches the gateway.
	id = park(t, db, LinkTicket{ProviderID: "feishu", Ticket: "t-11"})
	for name, body := range map[string]map[string]any{
		"no id":          {"action": "existing", "user": "alice", "password": "pw"},
		"no password":    {"id": id, "action": "existing", "user": "alice"},
		"no user":        {"id": id, "action": "existing", "password": "pw"},
		"new with pw":    {"id": id, "action": "new", "password": "pw"},
		"unknown action": {"id": id, "action": "adopt", "user": "alice"},
	} {
		if status, _ := post(t, stack.URL+"/api/link", body); status != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, status)
		}
	}
	if status, _ := post(t, stack.URL+"/api/link", map[string]any{"id": "nope", "action": "new"}); status != http.StatusNotFound {
		t.Fatalf("an unknown id = %d", status)
	}
	if status, _ := post(t, stack.URL+"/api/link", map[string]any{"id": "nope", "action": "existing", "user": "a", "password": "b"}); status != http.StatusNotFound {
		t.Fatalf("an unknown id = %d", status)
	}
}

// TestLinkCallsTakeJSONOnly: the two calls need no session, so a body that
// is not JSON is not the page's — a form on another site posts plain text
// or urlencoded, never JSON — and is refused before anything reaches the
// gateway or the row is spent. The plain-text body is what a form with
// that enctype produces, crafted to parse as JSON.
func TestLinkCallsTakeJSONOnly(t *testing.T) {
	gw := &fakeSSO{answers: map[string]ssoSession{"t-9": {State: "created", Provider: "feishu", User: "eve", Token: "banyan_eve"}}}
	stack, db := newTestStack(t, gw.ServeHTTP)
	id := park(t, db, LinkTicket{ProviderID: "feishu", Ticket: "t-9"})
	for _, contentType := range []string{"text/plain", "application/x-www-form-urlencoded", "multipart/form-data; boundary=x", ""} {
		for _, path := range []string{"/api/link", "/api/link/describe"} {
			resp, err := http.Post(stack.URL+path, contentType, strings.NewReader(`{"id":"`+id+`","action":"new","x":"="}`+"\r\n"))
			if err != nil {
				t.Fatal(err)
			}
			body := readAll(t, resp)
			if cookie := resp.Header.Get("Set-Cookie"); resp.StatusCode != http.StatusUnsupportedMediaType || cookie != "" {
				t.Errorf("%s as %q = %d %q cookie %q, want 415 and no session", path, contentType, resp.StatusCode, body, cookie)
			}
		}
	}
	if gw.lastSignIn != nil || gw.linkCalls != 0 {
		t.Errorf("a body that is not JSON reached the gateway: %v, %d link calls", gw.lastSignIn, gw.linkCalls)
	}
	if status, _ := post(t, stack.URL+"/api/link/describe", map[string]any{"id": id}); status != http.StatusOK {
		t.Fatalf("the row is intact: describe = %d", status)
	}
}

func park(t *testing.T, db *DB, ticket LinkTicket) string {
	t.Helper()
	id, err := db.PutLinkTicket(ticket, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func readAll(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	var sb strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		sb.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return sb.String()
}

// post issues a JSON POST and answers the status and body.
func post(t *testing.T, url string, body any) (int, map[string]any) {
	t.Helper()
	resp := postJSON(t, url, body)
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	return resp.StatusCode, out
}

// postCookie is post that also captures the session cookie set.
func postCookie(t *testing.T, url string, cookie *string, body any) (int, map[string]any) {
	t.Helper()
	resp := postJSON(t, url, body)
	if c := resp.Header.Get("Set-Cookie"); c != "" {
		*cookie = strings.SplitN(c, ";", 2)[0]
	}
	out := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	return resp.StatusCode, out
}
