package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/banyan-vcs/banyan/internal/imclient"
	"github.com/banyan-vcs/banyan/internal/imclienttest"
)

// stub is a test double of the API: one origin serves the token endpoint,
// the user endpoint, the message endpoint and a group webhook, and records
// what it was asked.
type stub struct {
	mu       sync.Mutex
	hits     map[string]int
	tokens   int // how many app credentials were handed out
	lastForm map[string]string
	lastBody map[string]any
}

func newStub(t *testing.T) (*stub, *Client) {
	s := &stub{hits: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.hits[r.URL.Path]++
		switch r.URL.Path {
		case "/oauth/v3/token":
			_ = r.ParseForm()
			s.lastForm = map[string]string{}
			for k := range r.PostForm {
				s.lastForm[k] = r.PostForm.Get(k)
			}
			if r.PostForm.Get("grant_type") == "client_credentials" {
				if r.PostForm.Get("client_secret") != "sec" {
					imclienttest.WriteJSON(w, 200, map[string]any{"code": 20002, "msg": "invalid app secret"})
					return
				}
				// Every ask is a fresh credential: t-1, t-2, …
				s.tokens++
				imclienttest.WriteJSON(w, 200, map[string]any{"code": 0, "access_token": fmt.Sprintf("t-%d", s.tokens), "expires_in": 7200})
				return
			}
			switch r.PostForm.Get("code") {
			case "good":
				imclienttest.WriteJSON(w, 200, map[string]any{"code": 0, "access_token": "u-1", "expires_in": 6800, "scope": "contact:user.base:readonly"})
			case "denied":
				imclienttest.WriteJSON(w, 200, map[string]any{"code": 20003, "msg": "The authorization code is not found"})
			case "dead":
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"code":20072,"msg":"temporarily unavailable"}`))
			default:
				imclienttest.WriteJSON(w, 400, map[string]any{"code": 20001, "error": "invalid_request", "error_description": "code is missing"})
			}
		case "/open-apis/authen/v1/user_info":
			switch r.Header.Get("Authorization") {
			case "Bearer u-1":
				imclienttest.WriteJSON(w, 200, map[string]any{"code": 0, "msg": "success", "data": map[string]any{
					"name": "张三", "en_name": "San Zhang", "avatar_url": "https://sf3.example/a.png",
					"open_id": "ou_1", "union_id": "on_1", "user_id": "zhangsan", "email": "zhangsan@example.com",
					"tenant_key": "tk-1", "employee_no": "42",
				}})
			case "Bearer stale":
				imclienttest.WriteJSON(w, 200, map[string]any{"code": 20005, "msg": "The user access token passed is invalid"})
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
		case "/open-apis/im/v1/messages":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			s.lastBody = body
			token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if r.URL.Query().Get("receive_id_type") == "" || token == "" {
				imclienttest.WriteJSON(w, 200, map[string]any{"code": 99991661, "msg": "missing receive_id_type"})
				return
			}
			content, _ := body["content"].(string)
			switch {
			case strings.Contains(content, "expired-always"):
				// The first credential is refused for good; so is the next.
				imclienttest.WriteJSON(w, 200, map[string]any{"code": 99991665, "msg": "invalid tenant code"})
			case strings.Contains(content, "expired") && token == "t-1":
				// The first credential was dropped early; a fresh one passes.
				imclienttest.WriteJSON(w, 200, map[string]any{"code": 99991663, "msg": "Invalid access token for authorization"})
			case strings.Contains(content, "flood"):
				imclienttest.WriteJSON(w, 200, map[string]any{"code": 230020, "msg": "This operation triggers the frequency limit."})
			case strings.Contains(content, "stranger"):
				imclienttest.WriteJSON(w, 200, map[string]any{"code": 230013, "msg": "Bot has NO availability to this user."})
			default:
				imclienttest.WriteJSON(w, 200, map[string]any{"code": 0, "data": map[string]any{"message_id": "om_1"}})
			}
		case "/hook":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			s.lastBody = body
			imclienttest.WriteJSON(w, 200, map[string]any{"code": 0, "msg": "success"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	c := New("cli_1", "sec", srv.URL)
	c.HTTP = srv.Client()
	return s, c
}

func (s *stub) hit(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[path]
}

func (s *stub) form() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	for k, v := range s.lastForm {
		out[k] = v
	}
	return out
}

func TestAccountsBase(t *testing.T) {
	for in, want := range map[string]string{
		DefaultBase:           "https://accounts.feishu.cn",
		DefaultBase + "/":     "https://accounts.feishu.cn",
		LarkBase:              "https://accounts.larksuite.com",
		"http://127.0.0.1:9/": "http://127.0.0.1:9",
	} {
		if got := accountsBase(in); got != want {
			t.Errorf("accountsBase(%q) = %q, want %q", in, got, want)
		}
	}
	if c := New("a", "b", ""); c.Base != DefaultBase || c.Accounts != "https://accounts.feishu.cn" {
		t.Errorf("New with no base: %q / %q", c.Base, c.Accounts)
	}
}

func TestExchangeCode(t *testing.T) {
	s, c := newStub(t)
	ctx := context.Background()
	verifier := "verifier-01234567890123456789012345678901234"
	tok, err := c.ExchangeCode(ctx, "good", "https://git.example/auth/callback", verifier)
	if err != nil {
		t.Fatalf("good code: %v", err)
	}
	if tok.AccessToken != "u-1" || tok.ExpiresIn != 6800 || tok.Scope != "contact:user.base:readonly" {
		t.Errorf("token = %+v", tok)
	}
	// The exchange repeats the authorize request's redirect and PKCE
	// verifier; the provider rejects a mismatch.
	for k, want := range map[string]string{
		"grant_type": "authorization_code", "client_id": "cli_1", "client_secret": "sec",
		"code": "good", "redirect_uri": "https://git.example/auth/callback", "code_verifier": verifier,
	} {
		if got := s.form()[k]; got != want {
			t.Errorf("form[%s] = %q, want %q", k, got, want)
		}
	}
	_, err = c.ExchangeCode(ctx, "denied", "", "")
	var ae *imclient.APIError
	if !errors.As(err, &ae) || ae.Code != 20003 || ae.Status != 200 {
		t.Errorf("denied code: %v, want APIError 20003 on http 200", err)
	}
	if Platform.Transient(err) {
		t.Error("a refused code is not transient")
	}
	if _, present := s.form()["redirect_uri"]; present {
		t.Error("an empty redirect is omitted, not sent blank")
	}
	_, err = c.ExchangeCode(ctx, "", "", "")
	if !errors.As(err, &ae) || ae.Code != 20001 || ae.Status != 400 || ae.Msg != "code is missing" {
		t.Errorf("missing code: %v", err)
	}
	_, err = c.ExchangeCode(ctx, "dead", "", "")
	if !errors.Is(err, errUnreachable) || !Platform.Transient(err) {
		t.Errorf("503: %v, want errUnreachable (transient)", err)
	}
}

func TestUserInfo(t *testing.T) {
	_, c := newStub(t)
	u, err := c.UserInfo(context.Background(), "u-1")
	if err != nil {
		t.Fatalf("u-1: %v", err)
	}
	if u.Name != "张三" || u.EnName != "San Zhang" || u.OpenID != "ou_1" || u.UnionID != "on_1" || u.UserID != "zhangsan" ||
		u.Email != "zhangsan@example.com" || u.TenantKey != "tk-1" || u.EmployeeNo != "42" {
		t.Errorf("user = %+v", u)
	}
	// A dead token is HTTP 200 with a business code: the status alone
	// would read as success.
	_, err = c.UserInfo(context.Background(), "stale")
	var ae *imclient.APIError
	if !errors.As(err, &ae) || ae.Code != 20005 || ae.Status != 200 {
		t.Errorf("stale token: %v, want APIError 20005 on http 200", err)
	}
	_, err = c.UserInfo(context.Background(), "nobody")
	if !errors.As(err, &ae) || ae.Status != 401 {
		t.Errorf("unknown token: %v, want APIError with http 401", err)
	}
}

// TestTenantTokenCaches: the app's credential goes through the shared cache
// — one ask serves the client's calls until the life the provider named is
// over — and one the provider refuses carries its reason. The lead and the
// concurrent asks are imclient's, tested there.
func TestTenantTokenCaches(t *testing.T) {
	s, c := newStub(t)
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)
	c.Now = func() time.Time { return now }
	first, err := c.Token(ctx, c.fetchTenant)
	if err != nil || first != "t-1" {
		t.Fatalf("first: %q %v", first, err)
	}
	again, err := c.Token(ctx, c.fetchTenant)
	if err != nil || again != "t-1" || s.hit("/oauth/v3/token") != 1 {
		t.Fatalf("second ask must reuse the cache: %q %v hits=%d", again, err, s.hit("/oauth/v3/token"))
	}
	// Two hours on, the life the stub names is over: the cache asks again.
	now = now.Add(2 * time.Hour)
	if _, err := c.Token(ctx, c.fetchTenant); err != nil || s.hit("/oauth/v3/token") != 2 {
		t.Fatalf("past the life: a refetch (hits=%d, %v)", s.hit("/oauth/v3/token"), err)
	}
	// A cold client whose credential is refused says so with the
	// provider's reason.
	c.AppSecret = "wrong"
	cached, _ := c.Token(ctx, c.fetchTenant)
	c.ForgetToken(cached)
	if _, err := c.Token(ctx, c.fetchTenant); err == nil {
		t.Fatal("a refused client credential is an error")
	} else if ae, ok := err.(*imclient.APIError); !ok || ae.Code != 20002 {
		t.Errorf("refusal should carry the code, got %T %v", err, err)
	}
}

func TestSendMessage(t *testing.T) {
	s, c := newStub(t)
	id, err := c.SendMessage(context.Background(), Message{
		ReceiveIDType: "open_id", ReceiveID: "ou_1", MsgType: "interactive", Content: `{"config":{}}`, UUID: "outbox-7",
	})
	if err != nil || id != "om_1" {
		t.Fatalf("send: %q %v", id, err)
	}
	if s.lastBody["uuid"] != "outbox-7" || s.lastBody["receive_id"] != "ou_1" || s.lastBody["msg_type"] != "interactive" {
		t.Errorf("body = %v", s.lastBody)
	}
	_, err = c.SendMessage(context.Background(), Message{ReceiveIDType: "chat_id", ReceiveID: "oc_1", MsgType: "text", Content: string(Text("flood"))})
	if !Platform.Transient(err) {
		t.Errorf("rate limit is transient: %v", err)
	}
	_, err = c.SendMessage(context.Background(), Message{ReceiveIDType: "open_id", ReceiveID: "ou_9", MsgType: "text", Content: string(Text("stranger"))})
	if Platform.Transient(err) {
		t.Errorf("a receiver outside the availability range is permanent: %v", err)
	}
	if _, present := s.lastBody["uuid"]; present {
		t.Error("an empty uuid is omitted, not sent as a blank value")
	}
}

// TestSendMessageRefetches: a cached app credential the API calls gone is
// not retried on the next poll — the client fetches a fresh one and sends
// again at once; a fresh one that is refused too ends the call.
func TestSendMessageRefetches(t *testing.T) {
	s, c := newStub(t)
	ctx := context.Background()
	id, err := c.SendMessage(ctx, Message{ReceiveIDType: "open_id", ReceiveID: "ou_1", MsgType: "text", Content: string(Text("expired"))})
	if err != nil || id != "om_1" {
		t.Fatalf("a dropped credential costs one refetch, not the message: %q %v", id, err)
	}
	if s.hit("/oauth/v3/token") != 2 {
		t.Errorf("token asks = %d, want 2 (the dropped one, then a fresh one)", s.hit("/oauth/v3/token"))
	}
	// The fresh one is what the cache holds now.
	if tok, _ := c.Token(ctx, c.fetchTenant); tok != "t-2" || s.hit("/oauth/v3/token") != 2 {
		t.Errorf("cache holds %q after the refetch (token asks = %d), want t-2", tok, s.hit("/oauth/v3/token"))
	}
	_, err = c.SendMessage(ctx, Message{ReceiveIDType: "open_id", ReceiveID: "ou_1", MsgType: "text", Content: string(Text("expired-always"))})
	var ae *imclient.APIError
	if !errors.As(err, &ae) || ae.Code != 99991665 {
		t.Fatalf("a credential refused twice is the call's answer: %v", err)
	}
	if s.hit("/oauth/v3/token") != 3 {
		t.Errorf("token asks = %d, want 3: one refetch per call, never a loop", s.hit("/oauth/v3/token"))
	}
	if Platform.Transient(err) {
		t.Error("a refused app credential is not transient: the next poll would fare no better")
	}
}

func TestPostWebhookSigns(t *testing.T) {
	s, c := newStub(t)
	c.Now = func() time.Time { return time.Unix(1_700_000_000, 0) }
	err := c.PostWebhook(context.Background(), c.Base+"/hook", "hook-secret", WebhookMessage{MsgType: "text", Content: Text("hello")})
	if err != nil {
		t.Fatalf("signed post: %v", err)
	}
	if s.lastBody["timestamp"] != float64(1_700_000_000) || s.lastBody["msg_type"] != "text" {
		t.Errorf("body = %v", s.lastBody)
	}
	sign, _ := s.lastBody["sign"].(string)
	if sign != Sign("hook-secret", 1_700_000_000) {
		t.Errorf("sign = %q, want the signature of the timestamp and the secret", sign)
	}
	if err := c.PostWebhook(context.Background(), c.Base+"/hook", "", WebhookMessage{MsgType: "text", Content: Text("hello")}); err != nil {
		t.Fatalf("unsigned post: %v", err)
	}
	if _, present := s.lastBody["sign"]; present {
		t.Error("no secret, no signature field")
	}
}

// TestSign pins the signature to the construction the provider documents —
// keyed by "timestamp\nsecret", signed over nothing — with values worked
// out independently of this function: the bot refuses any other shape, and
// the refusal would only ever show in the queue's last_error.
func TestSign(t *testing.T) {
	for _, c := range []struct {
		secret    string
		timestamp int64
		want      string
	}{
		{"s3", 1000, "zBzHGMqcmVdp+iv4Lqe4TCJ2lXBX/6frY2le7aVBcVA="},
		{"keep-out-secret", 1599360473, "JOG4Tcs7EJFS8dyzWYwjawOUaLwRUpGlDhCM+ldh2m8="},
	} {
		if got := Sign(c.secret, c.timestamp); got != c.want {
			t.Errorf("Sign(%q, %d) = %s, want %s", c.secret, c.timestamp, got, c.want)
		}
	}
}

func TestTransient(t *testing.T) {
	cases := map[error]bool{
		nil:                                      false,
		errors.New("other"):                      false,
		errUnreachable:                           true,
		&imclient.APIError{Status: 503}:          true,
		&imclient.APIError{Code: 230049}:         true,
		&imclient.APIError{Code: 230020}:         true,
		&imclient.APIError{Code: 11232}:          true, // the message service's rate limit
		&imclient.APIError{Code: 11233}:          true,
		&imclient.APIError{Code: 99991400}:       true, // the app's
		&imclient.APIError{Status: 429}:          true,
		&imclient.APIError{Code: 99991663}:       false, // a gone app credential is not a reason to retry the same send
		&imclient.APIError{Code: 230013}:         false,
		&imclient.APIError{Status: 400, Code: 1}: false,
	}
	for err, want := range cases {
		if got := Platform.Transient(err); got != want {
			t.Errorf("Transient(%v) = %t, want %t", err, got, want)
		}
	}
}

// TestTransportFailureCarriesNoCredential: a request that cannot reach the
// provider must not repeat its address in the error — a group webhook's url
// carries the bot's token in its path, and the error reaches the log and the
// queue's last_error.
func TestTransportFailureCarriesNoCredential(t *testing.T) {
	srv := imclienttest.DeadServer(t)
	c := New("", "", srv.URL)
	err := c.PostWebhook(context.Background(), srv.URL+"/open-apis/bot/v2/hook/TOKEN-KEEP-OUT", "", WebhookMessage{MsgType: "text", Content: Text("x")})
	if !errors.Is(err, errUnreachable) {
		t.Fatalf("a dead webhook = %v", err)
	}
	if strings.Contains(err.Error(), "KEEP-OUT") {
		t.Errorf("the error repeats the webhook's token: %v", err)
	}
}
