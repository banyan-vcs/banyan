package sso

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/wecom"
)

// wecomStub is a test double of the WeCom API: the credential, the code
// exchange and the member lookup on one origin. userID is what the code
// exchange answers; empty, it answers an openid — somebody outside the
// enterprise.
type wecomStub struct {
	url    string
	userID string
	member map[string]any
}

func newWeComStub(t *testing.T) *wecomStub {
	s := &wecomStub{userID: "ZhangSan", member: map[string]any{"name": "张三", "alias": "jack"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cgi-bin/gettoken":
			if r.URL.Query().Get("corpsecret") != "sec" {
				writeJSON(w, map[string]any{"errcode": 40001, "errmsg": "invalid credential"})
				return
			}
			writeJSON(w, map[string]any{"errcode": 0, "access_token": "t-1", "expires_in": 7200})
		case "/cgi-bin/auth/getuserinfo":
			switch r.URL.Query().Get("code") {
			case "good":
				if s.userID == "" {
					writeJSON(w, map[string]any{"errcode": 0, "openid": "o-1"})
					return
				}
				writeJSON(w, map[string]any{"errcode": 0, "userid": s.userID})
			case "denied":
				writeJSON(w, map[string]any{"errcode": 40029, "errmsg": "invalid code"})
			case "busy":
				// HTTP 200 with the provider's own busyness.
				writeJSON(w, map[string]any{"errcode": -1, "errmsg": "system busy"})
			default:
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case "/cgi-bin/user/get":
			writeJSON(w, map[string]any{"errcode": 0, "errmsg": "ok", "name": s.member["name"], "alias": s.member["alias"]})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

// newWeComHarness is a service with one WeCom provider over the double.
func newWeComHarness(t *testing.T, mutate ...func(*Provider)) *harness {
	st := newWeComStub(t)
	h := &harness{ms: meta.NewMemoryMetaStore(), now: time.Unix(1_700_000_000, 0), wst: st}
	p := Provider{ID: "wecom", Kind: KindWeCom, Conn: WeCom(wecom.New("ww1", "sec", 1000002, st.url))}
	for _, m := range mutate {
		m(&p)
	}
	h.svc = &Service{
		Providers:  []Provider{p},
		Identities: h.ms, Users: h.ms, Tokens: h.ms,
		Now: func() time.Time { return h.now },
	}
	return h
}

// login runs the good code through the WeCom double.
func (h *harness) weComLogin(t *testing.T) Session {
	t.Helper()
	sess, err := h.svc.Login(context.Background(), "wecom", "good", "", "", false)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	return sess
}

// TestWeComLogin: the same three outcomes as any provider, over the one id
// the enterprise knows a member by. The userid is the binding key and the
// address at once, folded to lower case — the provider spells it either
// way and answers invalid ones in lower case.
func TestWeComLogin(t *testing.T) {
	h := newWeComHarness(t)
	ctx := context.Background()
	sess := h.weComLogin(t)
	if sess.State != StatePending || sess.Name != "张三" || sess.SuggestedUsername != "zhangsan" || sess.UsernameTaken || sess.Ticket == "" {
		t.Fatalf("session = %+v, want pending with the userid suggested", sess)
	}
	// The ticket names the member by the folded id, both ways.
	_, who, err := h.svc.claims("wecom", sess.Ticket)
	if err != nil || who.Key != "zhangsan" || who.Address != "zhangsan" {
		t.Fatalf("claims = %+v, %v", who, err)
	}
	if got := strings.Join(candidates(Provider{}, who), ","); got != "zhangsan,jack" {
		t.Errorf("candidates = %q, want the userid then the alias; the name is not ASCII", got)
	}
	created, err := h.svc.Create(ctx, "wecom", sess.Ticket, "")
	if err != nil || created.State != StateCreated || created.User != "zhangsan" {
		t.Fatalf("create = %+v, %v", created, err)
	}
	id, err := h.ms.IdentityByExternal(ctx, "wecom", "zhangsan")
	if err != nil || id.User != "zhangsan" || id.OpenID != "zhangsan" || id.Name != "张三" {
		t.Errorf("binding = %+v, %v: the address is the userid too", id, err)
	}

	// Bound, the next login is linked, and refreshes what the binding
	// holds.
	h.wst.member["name"] = "张三丰"
	h.now = h.now.Add(time.Minute)
	if sess = h.weComLogin(t); sess.State != StateLinked || sess.User != "zhangsan" || sess.Name != "张三丰" {
		t.Errorf("second login = %+v, want linked", sess)
	}
	if id, err = h.ms.IdentityByExternal(ctx, "wecom", "zhangsan"); err != nil || id.Name != "张三丰" || id.Updated != h.now.Unix() {
		t.Errorf("binding after login = %+v, %v", id, err)
	}
}

func TestWeComAutoRegister(t *testing.T) {
	h := newWeComHarness(t, func(p *Provider) { p.AutoRegister = true; p.UsernameFrom = "alias" })
	// The configured source leads: the alias names the account.
	if sess := h.weComLogin(t); sess.State != StateCreated || sess.User != "jack" {
		t.Fatalf("session = %+v, want created as jack", sess)
	}
	// An account that goes by the alias already: the userid is next.
	h.wst.userID, h.wst.member["alias"] = "LiSi", "jack"
	h.wst.member["name"] = "李四"
	if sess := h.weComLogin(t); sess.State != StateCreated || sess.User != "lisi" {
		t.Fatalf("session = %+v, want created as lisi — the taken alias is never adopted", sess)
	}
}

// TestLinkOnlyMakesNoAccount: a binding round trip asks for the person as a
// ticket even where AutoRegister would have made them an account — the
// account is the caller's already, and one made here would answer "bound
// to somebody else" on the page and stand as a stranger's.
func TestLinkOnlyMakesNoAccount(t *testing.T) {
	h := newWeComHarness(t, func(p *Provider) { p.AutoRegister = true })
	ctx := context.Background()
	sess, err := h.svc.Login(ctx, "wecom", "good", "", "", true)
	if err != nil || sess.State != StatePending || sess.Ticket == "" || sess.SuggestedUsername != "zhangsan" {
		t.Fatalf("a binding round trip = %+v, %v, want pending with a ticket", sess, err)
	}
	if _, err := h.ms.UserByName(ctx, "zhangsan"); !errors.Is(err, meta.ErrUserUnknown) {
		t.Errorf("the round trip made an account: %v", err)
	}
	// The caller binds it to their own account; bound, the next round trip
	// is linked, which the page reads as done.
	h.account(t, "alice", false)
	if _, err := h.svc.Link(ctx, "wecom", sess.Ticket, "alice"); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if sess, err = h.svc.Login(ctx, "wecom", "good", "", "", true); err != nil || sess.State != StateLinked || sess.User != "alice" {
		t.Errorf("bound, the round trip = %+v, %v, want linked to alice", sess, err)
	}
}

// TestWeComUnreadableMember: an app that may not read the member still
// signs them in; the display name is the userid.
func TestWeComUnreadableMember(t *testing.T) {
	h := newWeComHarness(t)
	h.wst.member["name"], h.wst.member["alias"] = "", ""
	sess := h.weComLogin(t)
	if sess.State != StatePending || sess.Name != "ZhangSan" || sess.SuggestedUsername != "zhangsan" {
		t.Fatalf("session = %+v", sess)
	}
}

func TestWeComRefusals(t *testing.T) {
	h := newWeComHarness(t)
	ctx := context.Background()
	// Somebody outside the enterprise: an openid, no account.
	h.wst.userID = ""
	if _, err := h.svc.Login(ctx, "wecom", "good", "", "", false); !errors.Is(err, ErrDenied) || errors.Is(err, ErrUnreachable) {
		t.Errorf("a non-member: %v, want ErrDenied", err)
	}
	h.wst.userID = "ZhangSan"
	if _, err := h.svc.Login(ctx, "wecom", "denied", "", "", false); !errors.Is(err, ErrDenied) {
		t.Errorf("a refused code: %v, want ErrDenied", err)
	}
	if _, err := h.svc.Login(ctx, "wecom", "dead", "", "", false); !errors.Is(err, ErrUnreachable) {
		t.Errorf("provider down: %v, want ErrUnreachable", err)
	}
	if _, err := h.svc.Login(ctx, "wecom", "busy", "", "", false); !errors.Is(err, ErrUnreachable) {
		t.Errorf("provider busy: %v, want ErrUnreachable — the next attempt may fare better", err)
	}
	// A ticket minted for the Feishu provider with the same secret is
	// refused here: the provider is part of the claims.
	if _, err := h.svc.Create(ctx, "wecom", "x.y", "n"); !errors.Is(err, ErrTicket) {
		t.Errorf("a nonsense ticket: %v, want ErrTicket", err)
	}
}

func TestWeComListing(t *testing.T) {
	h := newWeComHarness(t, func(p *Provider) { p.Label = "企业微信登录"; p.AutoRegister = true })
	list := h.svc.Listing()
	if len(list) != 1 || list[0].Kind != KindWeCom || list[0].Label != "企业微信登录" ||
		list[0].AuthorizeURL != wecom.LoginEndpoint || list[0].ClientID != "ww1" || list[0].AgentID != "1000002" || !list[0].AutoRegister {
		t.Fatalf("listing = %+v", list)
	}
	raw, _ := json.Marshal(list[0])
	if strings.Contains(string(raw), "sec") {
		t.Error("the listing carries the app secret")
	}
}
