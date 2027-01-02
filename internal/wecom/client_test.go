package wecom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/banyan-vcs/banyan/internal/imclient"
	"github.com/banyan-vcs/banyan/internal/imclienttest"
)

// stub is a test double of the API: one origin serves the credential, the
// code exchange, the member lookup, the message send and a group webhook,
// and records what it was asked.
type stub struct {
	mu       sync.Mutex
	hits     map[string]int
	tokens   int // how many app credentials were handed out
	lastBody map[string]any
	lastCard map[string]any
}

func newStub(t *testing.T) (*stub, *Client) {
	s := &stub{hits: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.hits[r.URL.Path]++
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			if r.URL.Query().Get("corpsecret") != "sec" || r.URL.Query().Get("corpid") != "ww1" {
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 40001, "errmsg": "invalid credential"})
				return
			}
			// Every ask is a fresh credential: t-1, t-2, …
			s.tokens++
			imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 0, "errmsg": "ok", "access_token": fmt.Sprintf("t-%d", s.tokens), "expires_in": 7200})
		case "/cgi-bin/auth/getuserinfo":
			token := r.URL.Query().Get("access_token")
			switch r.URL.Query().Get("code") {
			case "good":
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 0, "errmsg": "ok", "userid": "ZhangSan"})
			case "quiet":
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 0, "errmsg": "ok", "userid": "Quiet"})
			case "stranger":
				// Somebody outside the enterprise: an openid, no account.
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 0, "errmsg": "ok", "openid": "o-1"})
			case "denied":
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 40029, "errmsg": "invalid code"})
			case "dead":
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"errcode":-1,"errmsg":"system busy"}`))
			case "expired":
				if token == "t-1" {
					imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 42001, "errmsg": "access_token expired"})
					return
				}
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 0, "errmsg": "ok", "userid": "ZhangSan"})
			case "expired-always":
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 40014, "errmsg": "invalid access_token"})
			default:
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 40029, "errmsg": "invalid code"})
			}
		case "/cgi-bin/user/get":
			if r.URL.Query().Get("access_token") == "" {
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 41001, "errmsg": "access_token missing"})
				return
			}
			switch r.URL.Query().Get("userid") {
			case "ZhangSan":
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 0, "errmsg": "ok", "name": "张三", "alias": "jack"})
			case "Quiet":
				// The app may not read this member.
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 60011, "errmsg": "no privilege to access/modify contact/party/agent"})
			default:
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 60111, "errmsg": "userid not found"})
			}
		case "/cgi-bin/message/send":
			var body map[string]any
			_ = decode(r, &body)
			s.lastBody = body
			card, _ := body["template_card"].(map[string]any)
			s.lastCard = card
			token := r.URL.Query().Get("access_token")
			if token == "" {
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 41001, "errmsg": "access_token missing"})
				return
			}
			title, _, _ := cardText(card)
			switch {
			case title == "expired-always":
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 40014, "errmsg": "invalid access_token"})
			case title == "expired" && token == "t-1":
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 42001, "errmsg": "access_token expired"})
			case title == "flood":
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 45009, "errmsg": "api freq out of limit"})
			case title == "busy":
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": -1, "errmsg": "system busy"})
			case title == "stranger":
				// The provider spells the refused ones in lower case.
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 0, "errmsg": "ok", "invaliduser": "lisi|zhangsan"})
			case title == "unlicensed":
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 0, "errmsg": "ok", "unlicenseduser": "zhangsan"})
			default:
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 0, "errmsg": "ok", "msgid": "m-1", "response_code": "rc-1"})
			}
		case "/hook":
			var body map[string]any
			_ = decode(r, &body)
			s.lastBody = body
			if content, _ := body["markdown"].(map[string]any); content != nil && strings.Contains(fmt.Sprint(content["content"]), "flood") {
				imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 45009, "errmsg": "api freq out of limit"})
				return
			}
			imclienttest.WriteJSON(w, 200, map[string]any{"errcode": 0, "errmsg": "ok"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	c := New("ww1", "sec", 1000002, srv.URL)
	c.HTTP = srv.Client()
	return s, c
}

func decode(r *http.Request, v any) error {
	defer r.Body.Close()
	return json.NewDecoder(r.Body).Decode(v)
}

func cardText(card map[string]any) (title, desc string, ok bool) {
	main, _ := card["main_title"].(map[string]any)
	title, _ = main["title"].(string)
	desc, _ = main["desc"].(string)
	return title, desc, main != nil
}

func (s *stub) hit(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[path]
}

func TestNewUsesThePublicAPI(t *testing.T) {
	if c := New("ww", "secret", 7, ""); c.Base != DefaultBase || c.AgentID != 7 {
		t.Errorf("New with no base: %+v", c)
	}
	if c := New("ww", "secret", 7, "http://127.0.0.1:9/"); c.Base != "http://127.0.0.1:9" {
		t.Errorf("a trailing slash is trimmed: %q", c.Base)
	}
}

func TestLoginURL(t *testing.T) {
	redirect := "https://git.example/auth/callback?team=1"
	desktop, err := url.Parse(LoginURL("ww1", 1000002, redirect, "st ate"))
	if err != nil {
		t.Fatal(err)
	}
	if desktop.Scheme != "https" || desktop.Host != "login.work.weixin.qq.com" || desktop.Path != "/wwlogin/sso/login" {
		t.Errorf("desktop entry: %s", desktop)
	}
	if desktop.Fragment != "" {
		t.Error("the desktop entry carries no fragment")
	}
	want := url.Values{
		"login_type": {"CorpApp"}, "appid": {"ww1"}, "agentid": {"1000002"},
		"redirect_uri": {redirect}, "state": {"st ate"},
	}
	if got := desktop.Query(); !reflect.DeepEqual(got, want) {
		t.Errorf("desktop query = %v, want %v", got, want)
	}
	for _, pkce := range []string{"code_challenge", "code_challenge_type", "response_type", "scope"} {
		if desktop.Query().Has(pkce) {
			t.Errorf("the desktop entry sends %s, which the provider does not take", pkce)
		}
	}

	inClient, err := url.Parse(ClientLoginURL("ww1", 1000002, redirect, "s"))
	if err != nil {
		t.Fatal(err)
	}
	if inClient.Scheme != "https" || inClient.Host != "open.weixin.qq.com" || inClient.Path != "/connect/oauth2/authorize" {
		t.Errorf("in-client entry: %s", inClient)
	}
	if inClient.Fragment != "wechat_redirect" {
		t.Errorf("fragment = %q, want wechat_redirect", inClient.Fragment)
	}
	want = url.Values{
		"appid": {"ww1"}, "agentid": {"1000002"}, "redirect_uri": {redirect},
		"response_type": {"code"}, "scope": {"snsapi_base"}, "state": {"s"},
	}
	if got := inClient.Query(); !reflect.DeepEqual(got, want) {
		t.Errorf("in-client query = %v, want %v", got, want)
	}
	// The redirect's own query survives one round of encoding.
	if got := inClient.Query().Get("redirect_uri"); got != redirect {
		t.Errorf("redirect_uri = %q, want %q", got, redirect)
	}
}

func TestIdentity(t *testing.T) {
	s, c := newStub(t)
	ctx := context.Background()
	m, err := c.Identity(ctx, "good")
	if err != nil {
		t.Fatalf("good code: %v", err)
	}
	// The account name is case-insensitive at the provider and lower case
	// in its own answers: the binding key is folded once, here.
	if m.UserID != "zhangsan" || m.Name != "张三" || m.Alias != "jack" {
		t.Errorf("member = %+v", m)
	}
	// The credential the code exchange fetched is the one the member
	// lookup reuses.
	if s.hit("/cgi-bin/gettoken") != 1 || s.hit("/cgi-bin/user/get") != 1 {
		t.Errorf("credential asks = %d, member reads = %d", s.hit("/cgi-bin/gettoken"), s.hit("/cgi-bin/user/get"))
	}

	_, err = c.Identity(ctx, "denied")
	var ae *imclient.APIError
	if !errors.As(err, &ae) || ae.Code != 40029 || ae.Status != 200 || Platform.Transient(err) {
		t.Errorf("a refused code: %v, want APIError 40029 on http 200, permanent", err)
	}
	if _, err = c.Identity(ctx, "dead"); !errors.Is(err, errUnreachable) || !Platform.Transient(err) {
		t.Errorf("503: %v, want errUnreachable (transient)", err)
	}
	if _, err = c.Identity(ctx, "stranger"); !errors.Is(err, errNotMember) || Platform.Transient(err) {
		t.Errorf("somebody outside the enterprise: %v, want errNotMember", err)
	}
	// An app that may not read the member still signs them in, under the
	// name the account goes by.
	m, err = c.Identity(ctx, "quiet")
	if err != nil || m.UserID != "quiet" || m.Name != "Quiet" || m.Alias != "" {
		t.Errorf("unreadable member: %+v %v", m, err)
	}
}

// TestTokenCaches: the app's credential goes through the shared cache — one
// ask serves the client's calls until the life the provider named is over —
// and one the provider refuses carries its reason, not the secret. The lead
// and the concurrent asks are imclient's, tested there.
func TestTokenCaches(t *testing.T) {
	s, c := newStub(t)
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)
	c.Now = func() time.Time { return now }
	first, err := c.Caller.Token(ctx, c.fetchToken)
	if err != nil || first != "t-1" {
		t.Fatalf("first: %q %v", first, err)
	}
	again, err := c.Caller.Token(ctx, c.fetchToken)
	if err != nil || again != "t-1" || s.hit("/cgi-bin/gettoken") != 1 {
		t.Fatalf("second ask must reuse the cache: %q %v hits=%d", again, err, s.hit("/cgi-bin/gettoken"))
	}
	// Two hours on, the life the stub names is over: the cache asks again.
	now = now.Add(2 * time.Hour)
	if _, err := c.Caller.Token(ctx, c.fetchToken); err != nil || s.hit("/cgi-bin/gettoken") != 2 {
		t.Fatalf("past the life: a refetch (hits=%d, %v)", s.hit("/cgi-bin/gettoken"), err)
	}
	// A cold client whose secret is refused says so with the provider's
	// reason — not with the secret.
	cached, err := c.Caller.Token(ctx, c.fetchToken)
	c.CorpSecret = "wrong"
	c.ForgetToken(cached)
	_, err = c.Caller.Token(ctx, c.fetchToken)
	var ae *imclient.APIError
	if !errors.As(err, &ae) || ae.Code != 40001 {
		t.Errorf("a refused client credential: %v, want APIError 40001", err)
	} else if strings.Contains(err.Error(), "wrong") {
		t.Error("the refusal repeats the secret")
	}
}

func TestSendCard(t *testing.T) {
	s, c := newStub(t)
	ctx := context.Background()
	res, err := c.SendCard(ctx, Card{
		To: "ZhangSan", TaskID: "id007",
		Payload: []byte(`{"card_type":"button_interaction","main_title":{"title":"!7 · a change"}}`),
	})
	if err != nil || res.MsgID != "m-1" || res.ResponseCode != "rc-1" {
		t.Fatalf("send: %+v %v", res, err)
	}
	for k, want := range map[string]any{
		"touser": "ZhangSan", "msgtype": "template_card", "agentid": float64(1000002),
		"enable_duplicate_check": float64(1), "duplicate_check_interval": float64(1800),
	} {
		if got := s.lastBody[k]; got != want {
			t.Errorf("body[%s] = %v, want %v", k, got, want)
		}
	}
	for k, want := range map[string]any{
		"task_id": "id007", "card_type": "button_interaction",
	} {
		if got := s.lastCard[k]; got != want {
			t.Errorf("card[%s] = %v, want %v", k, got, want)
		}
	}
	main, _ := s.lastCard["main_title"].(map[string]any)
	if main["title"] != "!7 · a change" {
		t.Errorf("the card's own fields ride along: %v", s.lastCard)
	}

	_, err = c.SendCard(ctx, Card{To: "zhangsan", Payload: []byte(`{"main_title":{"title":"flood"}}`)})
	if !Platform.Transient(err) {
		t.Errorf("the rate limit is transient: %v", err)
	}
	_, err = c.SendCard(ctx, Card{To: "zhangsan", Payload: []byte(`{"main_title":{"title":"busy"}}`)})
	if !Platform.Transient(err) {
		t.Errorf("the provider's busyness is transient: %v", err)
	}
	// The answer is errcode 0 and still names the receiver as refused —
	// case-insensitively, as the provider spells it.
	_, err = c.SendCard(ctx, Card{To: "ZhangSan", Payload: []byte(`{"main_title":{"title":"stranger"}}`)})
	if !errors.Is(err, ErrRejected) || Platform.Transient(err) {
		t.Errorf("a receiver outside the visible range: %v, want ErrRejected, permanent", err)
	}
	// A member without a licence is named in another field, to the same
	// effect: errcode 0, delivered to nobody.
	_, err = c.SendCard(ctx, Card{To: "zhangsan", Payload: []byte(`{"main_title":{"title":"unlicensed"}}`)})
	if !errors.Is(err, ErrRejected) || Platform.Transient(err) {
		t.Errorf("a receiver without a licence: %v, want ErrRejected, permanent", err)
	}
	// No task id: no field, not a blank one.
	_, err = c.SendCard(ctx, Card{To: "zhangsan", Payload: []byte(`{"main_title":{"title":"fine"}}`)})
	if err != nil {
		t.Fatal(err)
	}
	if _, present := s.lastCard["task_id"]; present {
		t.Error("an empty task id is omitted, not sent as a blank value")
	}
	// A payload that is not a card object is refused here, before a call.
	hits := s.hit("/cgi-bin/message/send")
	if _, err := c.SendCard(ctx, Card{To: "zhangsan", Payload: []byte(`[1]`)}); err == nil || s.hit("/cgi-bin/message/send") != hits {
		t.Errorf("a list is no card: %v (sends %d → %d)", err, hits, s.hit("/cgi-bin/message/send"))
	}
}

// TestSendCardRefetches: a cached app credential the API calls gone is not
// retried on the next poll — the client fetches a fresh one and sends
// again at once; a fresh one that is refused too ends the call.
func TestSendCardRefetches(t *testing.T) {
	s, c := newStub(t)
	ctx := context.Background()
	res, err := c.SendCard(ctx, Card{To: "zhangsan", Payload: []byte(`{"main_title":{"title":"expired"}}`)})
	if err != nil || res.MsgID != "m-1" {
		t.Fatalf("a dropped credential costs one refetch, not the message: %+v %v", res, err)
	}
	if s.hit("/cgi-bin/gettoken") != 2 {
		t.Errorf("credential asks = %d, want 2 (the dropped one, then a fresh one)", s.hit("/cgi-bin/gettoken"))
	}
	if tok, _ := c.Caller.Token(ctx, c.fetchToken); tok != "t-2" || s.hit("/cgi-bin/gettoken") != 2 {
		t.Errorf("cache holds %q after the refetch (asks = %d), want t-2", tok, s.hit("/cgi-bin/gettoken"))
	}
	_, err = c.SendCard(ctx, Card{To: "zhangsan", Payload: []byte(`{"main_title":{"title":"expired-always"}}`)})
	var ae *imclient.APIError
	if !errors.As(err, &ae) || ae.Code != 40014 {
		t.Fatalf("a credential refused twice is the call's answer: %v", err)
	}
	if s.hit("/cgi-bin/gettoken") != 3 {
		t.Errorf("credential asks = %d, want 3: one refetch per call, never a loop", s.hit("/cgi-bin/gettoken"))
	}
	if Platform.Transient(err) {
		t.Error("a refused app credential is not transient: the next poll would fare no better")
	}
}

func TestPostWebhook(t *testing.T) {
	s, c := newStub(t)
	if err := c.PostWebhook(context.Background(), c.Base+"/hook?key=1", WebhookMessage{MsgType: "markdown", Content: Markdown("hello")}); err != nil {
		t.Fatalf("post: %v", err)
	}
	if s.lastBody["msgtype"] != "markdown" || s.lastBody["markdown"].(map[string]any)["content"] != "hello" {
		t.Errorf("body = %v", s.lastBody)
	}
	err := c.PostWebhook(context.Background(), c.Base+"/hook?key=1", WebhookMessage{MsgType: "markdown", Content: Markdown("flood")})
	if !Platform.Transient(err) {
		t.Errorf("the group bot's rate limit is transient: %v", err)
	}
}

func TestTransient(t *testing.T) {
	cases := map[error]bool{
		nil:                                      false,
		errors.New("other"):                      false,
		errUnreachable:                           true,
		errNotMember:                             false,
		ErrRejected:                              false,
		&imclient.APIError{Status: 503}:          true,
		&imclient.APIError{Code: -1}:             true, // system busy
		&imclient.APIError{Code: 45009}:          true, // the rate limit
		&imclient.APIError{Status: 429}:          true,
		&imclient.APIError{Code: 42001}:          false, // a gone app credential is not a reason to retry the same send
		&imclient.APIError{Code: 40029}:          false,
		&imclient.APIError{Code: 81013}:          false,
		&imclient.APIError{Code: 60020}:          false, // the caller's IP is outside the app's trusted list
		&imclient.APIError{Status: 400, Code: 1}: false,
	}
	for err, want := range cases {
		if got := Platform.Transient(err); got != want {
			t.Errorf("Transient(%v) = %t, want %t", err, got, want)
		}
	}
}

// TestTransportFailureCarriesNoCredential: a request that cannot reach the
// provider must not repeat its address in the error. The app secret rides in
// gettoken's query, the access token in every other call's, and a webhook's
// key in its url — and the error reaches the API's answer, the log and the
// queue's last_error.
func TestTransportFailureCarriesNoCredential(t *testing.T) {
	srv := imclienttest.DeadServer(t)
	c := New("ww1", "sec-KEEP-OUT", 7, srv.URL)
	_, err := c.Identity(context.Background(), "good")
	if !errors.Is(err, errUnreachable) {
		t.Fatalf("a dead provider = %v", err)
	}
	if strings.Contains(err.Error(), "KEEP-OUT") {
		t.Errorf("the error repeats the app secret: %v", err)
	}
	// A cached credential rides in the send's query and must not travel
	// either: the cache is warmed from a live double, then the send goes
	// to the dead one.
	_, live := newStub(t) // its Base answers gettoken
	c.CorpSecret, c.Base = "sec", live.Base
	cached, err := c.Caller.Token(context.Background(), c.fetchToken)
	if err != nil {
		t.Fatal(err)
	}
	c.CorpSecret, c.Base = "sec-KEEP-OUT", srv.URL
	_, err = c.SendCard(context.Background(), Card{To: "a", Payload: json.RawMessage(`{}`), TaskID: "t"})
	if !errors.Is(err, errUnreachable) || strings.Contains(err.Error(), cached) || strings.Contains(err.Error(), "KEEP-OUT") {
		t.Errorf("a dead send = %v", err)
	}
	err = c.PostWebhook(context.Background(), srv.URL+"/cgi-bin/webhook/send?key=KEY-KEEP-OUT", WebhookMessage{MsgType: "markdown", Content: Markdown("x")})
	if !errors.Is(err, errUnreachable) || strings.Contains(err.Error(), "KEEP-OUT") {
		t.Errorf("a dead webhook = %v", err)
	}
}
