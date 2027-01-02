package sso

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/feishu"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/tokenid"
)

// The account creation hashes a password per login; the default cost is
// deliberately slow and nothing here is about the cost.
func TestMain(m *testing.M) {
	auth.BcryptCost = bcrypt.MinCost
	m.Run()
}

// stub is a test double of the provider: the token endpoint answers the
// code, the user endpoint answers whoever the test set.
type stub struct {
	url  string
	user map[string]any
}

func newStub(t *testing.T) *stub {
	s := &stub{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/oauth/v3/token":
			_ = r.ParseForm()
			switch r.PostForm.Get("code") {
			case "good":
				writeJSON(w, map[string]any{"code": 0, "access_token": "u-1"})
			case "denied":
				writeJSON(w, map[string]any{"code": 20003, "msg": "code not found"})
			default:
				w.WriteHeader(http.StatusServiceUnavailable)
			}
		case "/open-apis/authen/v1/user_info":
			if r.Header.Get("Authorization") != "Bearer u-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			writeJSON(w, map[string]any{"code": 0, "data": s.user})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// harness is a service over the memory stores with a fixed clock.
type harness struct {
	svc  *Service
	ms   *meta.MemoryMetaStore
	now  time.Time
	stub *stub
	wst  *wecomStub // set by newWeComHarness
}

func newHarness(t *testing.T, mutate ...func(*Provider)) *harness {
	st := newStub(t)
	h := &harness{ms: meta.NewMemoryMetaStore(), now: time.Unix(1_700_000_000, 0), stub: st}
	st.user = map[string]any{
		"name": "张三", "en_name": "San Zhang", "open_id": "ou_1", "union_id": "on_1",
		"user_id": "zhangsan", "email": "zhangsan@example.com",
	}
	p := Provider{ID: "feishu", Kind: KindFeishu, Conn: Feishu(feishu.New("cli_1", "sec", st.url))}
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

// login runs the good code through the provider.
func (h *harness) login(t *testing.T) Session {
	t.Helper()
	sess, err := h.svc.Login(context.Background(), "feishu", "good", "", "", false)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	return sess
}

// account seeds an account with a password hash.
func (h *harness) account(t *testing.T, name string, admin bool) {
	t.Helper()
	if err := h.ms.PutUser(context.Background(), meta.User{Name: name, Password: "hash", Admin: admin, CreatedAt: 1}); err != nil {
		t.Fatalf("account %s: %v", name, err)
	}
}

// bind seeds a binding.
func (h *harness) bind(t *testing.T, provider, ext, user string) {
	t.Helper()
	if err := h.ms.PutIdentity(context.Background(), meta.Identity{Provider: provider, ExternalID: ext, User: user, Created: 1, Updated: 1}); err != nil {
		t.Fatalf("bind %s: %v", ext, err)
	}
}

// tokenOf answers what the registry knows about a minted session token.
func tokenOf(t *testing.T, h *harness, plain string) meta.TokenInfo {
	t.Helper()
	info, err := h.ms.TokenByHash(context.Background(), tokenid.Hash(plain))
	if err != nil {
		t.Fatalf("the session token is not in the registry: %v", err)
	}
	return info
}

func TestLoginLinked(t *testing.T) {
	h := newHarness(t)
	h.account(t, "alice", false)
	h.bind(t, "feishu", "on_1", "alice")
	h.stub.user["open_id"] = "ou_9" // the address moved since the binding
	sess := h.login(t)
	if sess.State != StateLinked || sess.User != "alice" || sess.Token == "" || sess.Provider != "feishu" || sess.Ticket != "" {
		t.Fatalf("session = %+v, want linked for alice", sess)
	}
	if sess.Expires != h.now.Add(auth.SessionTTL).Unix() {
		t.Errorf("expires = %d, want twelve hours", sess.Expires)
	}
	info := tokenOf(t, h, sess.Token)
	if info.User != "alice" || info.Scope != meta.ScopeWrite || info.Name != "web-session:feishu" {
		t.Errorf("minted = %+v, want alice's write-scoped web session", info)
	}
	// The binding followed the login: the address the app uses now, the
	// name the provider shows now; created stays.
	id, err := h.ms.IdentityByExternal(context.Background(), "feishu", "on_1")
	if err != nil || id.OpenID != "ou_9" || id.Name != "张三" || id.Updated != h.now.Unix() || id.Created != 1 {
		t.Errorf("binding after login = %+v, %v", id, err)
	}
}

func TestLoginScopeFollowsTheAccount(t *testing.T) {
	h := newHarness(t)
	h.account(t, "admin", true)
	h.bind(t, "feishu", "on_1", "admin")
	if info := tokenOf(t, h, h.login(t).Token); info.Scope != meta.ScopeAdmin {
		t.Errorf("an administrator's session = %s, want admin", info.Scope)
	}
	// An administrator the config file names, with no row of its own in
	// the account table, administers the same way.
	h.svc.ConfigAdmins = map[string]bool{"boss": true}
	h.stub.user["union_id"] = "on_2"
	h.bind(t, "feishu", "on_2", "boss")
	if info := tokenOf(t, h, h.login(t).Token); info.Scope != meta.ScopeAdmin {
		t.Errorf("a config administrator's session = %s, want admin", info.Scope)
	}
}

// TestIdentityThePlaneCannotHoldIsRefused: an address or an id past its
// column is nobody the plane can bind. Every write that would take it is
// a refusal carrying the plane's reason — never a failure naming nothing.
func TestIdentityThePlaneCannotHoldIsRefused(t *testing.T) {
	h := newHarness(t)
	h.stub.user["open_id"] = strings.Repeat("o", 200)
	ctx := context.Background()

	// Bound already: the login moves the binding to today's address.
	h.account(t, "alice", false)
	h.bind(t, "feishu", "on_1", "alice")
	if _, err := h.svc.Login(ctx, "feishu", "good", "", "", false); !errors.Is(err, ErrDenied) || !strings.Contains(err.Error(), "open id too long") {
		t.Errorf("a bound login with an address past the column: %v, want ErrDenied with the plane's reason", err)
	}

	// Somebody unbound: the ticket is answered, and both ways on from it
	// refuse.
	h.stub.user["union_id"] = "on_9"
	sess := h.login(t)
	if sess.State != StatePending {
		t.Fatalf("session = %s, want pending: the ticket itself is fine", sess.State)
	}
	if _, err := h.svc.Create(ctx, "feishu", sess.Ticket, "newcomer"); !errors.Is(err, ErrDenied) {
		t.Errorf("create from the ticket: %v, want ErrDenied", err)
	}
	h.account(t, "bob", false)
	if _, err := h.svc.Link(ctx, "feishu", sess.Ticket, "bob"); !errors.Is(err, ErrDenied) {
		t.Errorf("link from the ticket: %v, want ErrDenied", err)
	}

	// With auto-register the account would be made at the login itself.
	h.svc.Providers[0].AutoRegister = true
	if _, err := h.svc.Login(ctx, "feishu", "good", "", "", false); !errors.Is(err, ErrDenied) {
		t.Errorf("auto-register login: %v, want ErrDenied", err)
	}
}

// TestLoginWithoutUnionID: a profile without a union_id is bound by the
// app's own open_id, and stays findable by it.
func TestLoginWithoutUnionID(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.stub.user["union_id"] = ""
	sess := h.login(t)
	if sess.State != StatePending {
		t.Fatalf("session = %+v, want pending", sess)
	}
	if created, err := h.svc.Create(ctx, "feishu", sess.Ticket, "zhangsan"); err != nil || created.User != "zhangsan" {
		t.Fatalf("create = %+v %v", created, err)
	}
	if id, err := h.ms.IdentityByExternal(ctx, "feishu", "ou_1"); err != nil || id.User != "zhangsan" {
		t.Errorf("binding = %+v %v, want keyed by the open_id", id, err)
	}
	if sess := h.login(t); sess.State != StateLinked || sess.User != "zhangsan" {
		t.Errorf("second login = %+v, want linked", sess)
	}
}

func TestLoginPending(t *testing.T) {
	h := newHarness(t)
	sess := h.login(t)
	if sess.State != StatePending || sess.Token != "" || sess.User != "" || sess.Name != "张三" {
		t.Fatalf("session = %+v, want pending", sess)
	}
	if sess.SuggestedUsername != "zhangsan" || sess.UsernameTaken {
		t.Errorf("suggestion = %q taken=%t, want zhangsan free", sess.SuggestedUsername, sess.UsernameTaken)
	}
	if sess.Ticket == "" {
		t.Fatal("a pending login carries a ticket")
	}
	// The ticket names the person and carries nothing of the provider's
	// token: it is a signed payload, readable by its holder.
	payload, _, ok := strings.Cut(sess.Ticket, ".")
	if !ok || payload == "" || strings.Contains(sess.Ticket, "u-1") {
		t.Errorf("ticket = %q", sess.Ticket)
	}
}

// TestTicketFitsTheColumn: the web tier parks a pending login's ticket in
// a 2048-wide column. A profile with long names and addresses must not
// overflow it — what only names a candidate is dropped first, the last
// resort before the rest, and the person still gets their account from
// what is left.
func TestTicketFitsTheColumn(t *testing.T) {
	h := newHarness(t)
	// A display name at its limit, of characters the JSON spells six wide.
	h.stub.user["name"] = strings.Repeat("<", 190)
	h.stub.user["en_name"] = strings.Repeat("Zhang ", 80)
	h.stub.user["email"] = strings.Repeat("z", 300) + "@example.com"
	h.stub.user["enterprise_email"] = strings.Repeat("y", 300) + "@example.com"
	h.stub.user["user_id"] = strings.Repeat("u", 200)
	sess := h.login(t)
	if sess.State != StatePending {
		t.Fatalf("session = %+v, want pending", sess)
	}
	if n := utf8.RuneCountInString(sess.Name); n != 190 {
		t.Errorf("display name is %d characters, want 190", n)
	}
	if len(sess.Ticket) > ticketMaxLen {
		t.Errorf("ticket is %d characters, want at most %d", len(sess.Ticket), ticketMaxLen)
	}
	// The person, the display name and the address stayed; of the
	// candidates only what fits did, and the first choice led.
	_, kept, err := h.svc.claims("feishu", sess.Ticket)
	if err != nil || kept.Key != "on_1" || kept.Address != "ou_1" || kept.Name != strings.Repeat("<", 190) {
		t.Fatalf("claims = %+v, %v: want the person, the name and the address", kept, err)
	}
	if len(kept.Sources) == 0 || len(kept.Sources) == 6 || kept.Sources[0].From != "user_id" || kept.Sources[0].Value != strings.Repeat("u", sourceMaxLen) {
		t.Errorf("sources = %+v: want some of the six kept, the clipped user id first", kept.Sources)
	}
	for _, src := range kept.Sources {
		if len(src.Value) > sourceMaxLen {
			t.Errorf("source %s is %d bytes, want at most %d", src.From, len(src.Value), sourceMaxLen)
		}
	}
	if sess.SuggestedUsername != strings.Repeat("u", 64) {
		t.Errorf("suggestion = %q, want the clipped user id", sess.SuggestedUsername)
	}
	// What is left still stands up: a chosen name makes the account, and
	// the session carries the same trimmed display name.
	created, err := h.svc.Create(context.Background(), "feishu", sess.Ticket, "zhangsan")
	if err != nil || created.State != StateCreated || created.User != "zhangsan" || created.Name != sess.Name {
		t.Fatalf("create from a trimmed ticket = %+v, %v", created, err)
	}
}

func TestLoginPendingSuggestsAFreeName(t *testing.T) {
	h := newHarness(t)
	h.stub.user["email"] = "san.zhang@example.com"
	if sess := h.login(t); sess.SuggestedUsername != "zhangsan" {
		t.Fatalf("free profile suggests its best name: %q", sess.SuggestedUsername)
	}
	h.account(t, "zhangsan", false)
	if sess := h.login(t); sess.SuggestedUsername != "san.zhang" || sess.UsernameTaken {
		t.Fatalf("first name taken: suggestion = %q taken=%t, want san.zhang free", sess.SuggestedUsername, sess.UsernameTaken)
	}
	h.account(t, "san.zhang", false)
	h.stub.user["en_name"] = "" // 张三 offers nothing in ASCII; ou_1 is the last resort
	if sess := h.login(t); sess.SuggestedUsername != "ou_1" || sess.UsernameTaken {
		t.Fatalf("down to the address: suggestion = %q taken=%t, want ou_1", sess.SuggestedUsername, sess.UsernameTaken)
	}
	h.account(t, "ou_1", false)
	if sess := h.login(t); sess.SuggestedUsername != "" || !sess.UsernameTaken {
		t.Fatalf("every name taken: suggestion = %q taken=%t, want none", sess.SuggestedUsername, sess.UsernameTaken)
	}
}

func TestLoginAutoRegister(t *testing.T) {
	h := newHarness(t, func(p *Provider) { p.AutoRegister = true })
	sess := h.login(t)
	if sess.State != StateCreated || sess.User != "zhangsan" || sess.Token == "" || sess.Ticket != "" {
		t.Fatalf("session = %+v, want created for zhangsan", sess)
	}
	acct, err := h.ms.UserByName(context.Background(), "zhangsan")
	if err != nil || acct.Admin || acct.CreatedAt != h.now.Unix() {
		t.Errorf("account = %+v, %v", acct, err)
	}
	// The account's password is a real hash of something nobody knows.
	if bcrypt.CompareHashAndPassword([]byte(acct.Password), []byte("")) == nil {
		t.Error("the account must not have an empty password")
	}
	id, err := h.ms.IdentityByExternal(context.Background(), "feishu", "on_1")
	if err != nil || id.User != "zhangsan" || id.OpenID != "ou_1" {
		t.Errorf("binding = %+v, %v", id, err)
	}
	if info := tokenOf(t, h, sess.Token); info.User != "zhangsan" || info.Scope != meta.ScopeWrite {
		t.Errorf("minted = %+v", info)
	}
	// The second login is an ordinary linked one.
	h.now = h.now.Add(time.Minute)
	if sess := h.login(t); sess.State != StateLinked || sess.User != "zhangsan" {
		t.Errorf("second login = %+v, want linked", sess)
	}
}

func TestAutoRegisterNeverAdoptsAnAccount(t *testing.T) {
	h := newHarness(t, func(p *Provider) { p.AutoRegister = true })
	h.account(t, "zhangsan", false)
	h.stub.user["en_name"] = "" // leaves the address as the only other candidate
	h.svc.ConfigUsers = map[string]bool{"ou_1": true}
	// zhangsan is somebody's and the address is a config account's name:
	// the person gets a ticket instead of either.
	sess := h.login(t)
	if sess.State != StatePending || sess.Ticket == "" || !sess.UsernameTaken {
		t.Fatalf("session = %+v, want pending: no free name", sess)
	}
	if users, _ := h.ms.Users(context.Background()); len(users) != 1 {
		t.Errorf("no account was made: %+v", users)
	}
}

func TestCreateFromTicket(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	ticket := h.login(t).Ticket
	sess, err := h.svc.Create(ctx, "feishu", ticket, "")
	if err != nil || sess.State != StateCreated || sess.User != "zhangsan" || sess.Token == "" {
		t.Fatalf("create with the suggestion = %+v, %v", sess, err)
	}
	// A second create on the same ticket: the person is bound now.
	if _, err := h.svc.Create(ctx, "feishu", ticket, "sam.zhang"); !errors.Is(err, ErrBound) {
		t.Errorf("create on a bound identity: %v, want ErrBound", err)
	}

	// A chosen name.
	h.stub.user["union_id"], h.stub.user["open_id"] = "on_2", "ou_2"
	ticket = h.login(t).Ticket
	sess, err = h.svc.Create(ctx, "feishu", ticket, "sam.zhang")
	if err != nil || sess.User != "sam.zhang" {
		t.Fatalf("create with a chosen name = %+v, %v", sess, err)
	}

	// Names that are taken or unusable: a chosen name is held to what a
	// suggested one is made of — the case, the characters, no dot pair —
	// so nothing that reads as markup or as a path finds its way into an
	// account's name.
	h.stub.user["union_id"], h.stub.user["open_id"] = "on_3", "ou_3"
	ticket = h.login(t).Ticket
	for name, want := range map[string]error{
		"zhangsan": ErrNameTaken, "sam zhang": ErrNameInvalid, "a/b": ErrNameInvalid, "a:b": ErrNameInvalid,
		strings.Repeat("u", 65): ErrNameInvalid, "<@all>": ErrNameInvalid, "Alice": ErrNameInvalid,
		"a..b": ErrNameInvalid, ".sam": ErrNameInvalid, "sam-": ErrNameInvalid, "sam?x": ErrNameInvalid,
	} {
		if _, err := h.svc.Create(ctx, "feishu", ticket, name); !errors.Is(err, want) {
			t.Errorf("create as %q: %v, want %v", name, err, want)
		}
	}
	// The identity stays unbound after the refusals.
	if ids, _ := h.ms.IdentitiesByUser(ctx, "zhangsan"); len(ids) != 1 {
		t.Errorf("refused creates must not bind: %+v", ids)
	}
}

func TestTicketRefusals(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	ticket := h.login(t).Ticket
	if _, err := h.svc.Create(ctx, "nope", ticket, "x"); !errors.Is(err, ErrUnknownProvider) {
		t.Errorf("unknown provider: %v", err)
	}
	// A ticket minted for another provider, signed with the same secret.
	foreign, _ := json.Marshal(ticketClaims{Provider: "wecom", Key: "w_1", Address: "w_1", Expires: h.now.Add(time.Hour).Unix()})
	foreignPayload := base64.RawURLEncoding.EncodeToString(foreign)
	// A payload that is not claims at all, signed right.
	nonsense := base64.RawURLEncoding.EncodeToString([]byte("not json"))
	payload, sig, _ := strings.Cut(ticket, ".")
	for name, bad := range map[string]string{
		"empty":            "",
		"no signature":     payload,
		"flipped bit":      payload + "." + flip(sig),
		"not base64":       "!!!." + sig,
		"not claims":       nonsense + "." + signTicket("sec", nonsense),
		"another provider": foreignPayload + "." + signTicket("sec", foreignPayload),
	} {
		if _, err := h.svc.Create(ctx, "feishu", bad, "x"); !errors.Is(err, ErrTicket) {
			t.Errorf("%s: %v, want ErrTicket", name, err)
		}
		if _, err := h.svc.Link(ctx, "feishu", bad, "alice"); !errors.Is(err, ErrTicket) {
			t.Errorf("%s (link): %v, want ErrTicket", name, err)
		}
	}
	// Eleven minutes later the ticket is dead.
	h.now = h.now.Add(TicketTTL + time.Minute)
	if _, err := h.svc.Create(ctx, "feishu", ticket, "x"); !errors.Is(err, ErrTicket) {
		t.Errorf("after the ttl: %v, want ErrTicket", err)
	}
}

// flip changes one character of a signature.
func flip(sig string) string {
	b := []byte(sig)
	if b[0] == 'A' {
		b[0] = 'B'
	} else {
		b[0] = 'A'
	}
	return string(b)
}

func TestLinkFromTicket(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.account(t, "alice", false)
	h.account(t, "bob", false)
	ticket := h.login(t).Ticket
	sess, err := h.svc.Link(ctx, "feishu", ticket, "alice")
	if err != nil || sess.State != StateLinked || sess.User != "alice" || sess.Token == "" {
		t.Fatalf("link = %+v, %v", sess, err)
	}
	if ids, _ := h.ms.IdentitiesByUser(ctx, "alice"); len(ids) != 1 || ids[0].OpenID != "ou_1" {
		t.Errorf("alice's bindings = %+v", ids)
	}
	// Again for the same account: fine, a session. For another: refused —
	// and so is an account that already holds an identity of the provider.
	if sess, err := h.svc.Link(ctx, "feishu", ticket, "alice"); err != nil || sess.User != "alice" {
		t.Errorf("link again = %+v, %v", sess, err)
	}
	if _, err := h.svc.Link(ctx, "feishu", ticket, "bob"); !errors.Is(err, ErrBound) {
		t.Errorf("link to a second account: %v, want ErrBound", err)
	}
	h.bind(t, "feishu", "on_other", "bob")
	h.stub.user["union_id"], h.stub.user["open_id"] = "on_2", "ou_2"
	if _, err := h.svc.Link(ctx, "feishu", h.login(t).Ticket, "bob"); !errors.Is(err, ErrBound) {
		t.Errorf("bob already holds a feishu identity: %v, want ErrBound", err)
	}
	// A config-file account can be bound too: it has no row, only a name.
	h.stub.user["union_id"], h.stub.user["open_id"] = "on_3", "ou_3"
	if sess, err := h.svc.Link(ctx, "feishu", h.login(t).Ticket, "carol"); err != nil || sess.User != "carol" {
		t.Errorf("link a config account = %+v, %v", sess, err)
	}
}

// TestLinkIsOneWrite: the binding is an insert, so a ticket used in several
// requests at once lands on one account. The checks before the write would
// let every request through; the table does not.
func TestLinkIsOneWrite(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	const askers = 8
	names := make([]string, askers)
	for i := range names {
		names[i] = fmt.Sprintf("acct%d", i)
		h.account(t, names[i], false)
	}
	ticket := h.login(t).Ticket
	results := make([]error, askers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, results[i] = h.svc.Link(ctx, "feishu", ticket, names[i])
		}()
	}
	close(start)
	wg.Wait()
	linked, refused := "", 0
	for i, err := range results {
		switch {
		case err == nil:
			linked = names[i]
		case errors.Is(err, ErrBound):
			refused++
		default:
			t.Fatalf("asker %d: %v", i, err)
		}
	}
	if linked == "" || refused != askers-1 {
		t.Fatalf("linked %q, refused %d of %d; want one linked and the rest refused", linked, refused, askers)
	}
	for _, name := range names {
		ids, _ := h.ms.IdentitiesByUser(ctx, name)
		if name == linked {
			if len(ids) != 1 || ids[0].ExternalID != "on_1" || ids[0].OpenID != "ou_1" {
				t.Errorf("the winner's bindings = %+v, want the one", ids)
			}
		} else if len(ids) != 0 {
			t.Errorf("%s holds %+v, want nothing", name, ids)
		}
	}
}

// TestCreateLeavesNoAccountBehind: the account and its first binding are
// one write — a binding the table refuses takes the account with it.
func TestCreateLeavesNoAccountBehind(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	ticket := h.login(t).Ticket
	// The binding's end goes between the service's check and its write: the
	// store refuses, as it would for a request that raced ahead.
	h.svc.Identities = refusingIdentities{IdentityStore: h.ms}
	if _, err := h.svc.Create(ctx, "feishu", ticket, "sam"); !errors.Is(err, ErrBound) {
		t.Fatalf("create = %v, want ErrBound", err)
	}
	if users, _ := h.ms.Users(ctx); len(users) != 0 {
		t.Errorf("an account was left behind: %+v", users)
	}
}

// refusingIdentities refuses to make an account with a binding.
type refusingIdentities struct{ meta.IdentityStore }

func (refusingIdentities) CreateBoundUser(context.Context, meta.User, meta.Identity) error {
	return fmt.Errorf("%w: scripted", meta.ErrIdentityTaken)
}

func TestUnlink(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.account(t, "alice", false)
	h.bind(t, "feishu", "on_1", "alice")
	h.bind(t, "feishu", "on_2", "alice")
	h.bind(t, "wecom", "w_1", "alice")
	if err := h.svc.Unlink(ctx, "alice", "feishu"); err != nil {
		t.Fatalf("unlink: %v", err)
	}
	ids, _ := h.ms.IdentitiesByUser(ctx, "alice")
	if len(ids) != 1 || ids[0].Provider != "wecom" {
		t.Errorf("after unlink = %+v, want only wecom", ids)
	}
	if err := h.svc.Unlink(ctx, "alice", "feishu"); !errors.Is(err, ErrNoBinding) {
		t.Errorf("unlink what is not bound: %v, want ErrNoBinding", err)
	}
	// Unlinked, the next login is pending again.
	if sess := h.login(t); sess.State != StatePending {
		t.Errorf("login after unlink = %s, want pending", sess.State)
	}
}

func TestLoginRefusals(t *testing.T) {
	h := newHarness(t)
	if _, err := h.svc.Login(context.Background(), "feishu", "denied", "", "", false); !errors.Is(err, ErrDenied) {
		t.Errorf("refused code: %v, want ErrDenied", err)
	}
	if _, err := h.svc.Login(context.Background(), "feishu", "dead", "", "", false); !errors.Is(err, ErrUnreachable) {
		t.Errorf("provider down: %v, want ErrUnreachable", err)
	}
	if _, err := h.svc.Login(context.Background(), "nope", "good", "", "", false); !errors.Is(err, ErrUnknownProvider) {
		t.Errorf("unknown provider: %v", err)
	}
	// The provider naming nobody is a refusal, not a person.
	h.stub.user["open_id"], h.stub.user["union_id"] = "", ""
	if _, err := h.svc.Login(context.Background(), "feishu", "good", "", "", false); !errors.Is(err, ErrDenied) {
		t.Errorf("nobody behind the code: %v, want ErrDenied", err)
	}
}

func TestListing(t *testing.T) {
	h := newHarness(t, func(p *Provider) {
		p.Label = "Feishu"
		p.Scopes = []string{"contact:user.email:readonly"}
		p.AutoRegister = true
	})
	list := h.svc.Listing()
	if len(list) != 1 || list[0].ID != "feishu" || list[0].Kind != "feishu" || list[0].Label != "Feishu" ||
		list[0].AuthorizeURL != h.stub.url+"/open-apis/authen/v1/authorize" || list[0].ClientID != "cli_1" ||
		list[0].Scopes != "contact:user.email:readonly" || !list[0].AutoRegister {
		t.Fatalf("listing = %+v", list)
	}
	raw, _ := json.Marshal(list[0])
	if strings.Contains(string(raw), "sec") {
		t.Error("the listing carries the app secret")
	}
}

func TestCandidates(t *testing.T) {
	for name, tc := range map[string]struct {
		p    Provider
		u    feishu.User
		want []string
	}{
		"user id first":           {Provider{}, feishu.User{UserID: "zhangsan", Email: "Zhang.San+work@Ex.com", Name: "张三", EnName: "San Zhang", OpenID: "ou_1"}, []string{"zhangsan", "zhang.san", "sanzhang", "ou_1"}},
		"email first":             {Provider{UsernameFrom: "email"}, feishu.User{UserID: "zhangsan", Email: "a@b.c", OpenID: "ou_1"}, []string{"a", "zhangsan", "ou_1"}},
		"enterprise address":      {Provider{}, feishu.User{EnterpriseEmail: "qa@corp.example", OpenID: "ou_1"}, []string{"qa", "ou_1"}},
		"duplicates once":         {Provider{}, feishu.User{UserID: "kim", Name: "Kim", OpenID: "ou_1"}, []string{"kim", "ou_1"}},
		"nothing but the address": {Provider{}, feishu.User{Name: "张三", OpenID: "ou_1"}, []string{"ou_1"}},
		// What validName refuses as a chosen name is not offered either.
		"a dotted pair offers nothing": {Provider{}, feishu.User{UserID: "a..b", Email: "kim..lee@x", OpenID: "ou_1"}, []string{"ou_1"}},
	} {
		if got := candidates(tc.p, feishuIdentity(tc.u)); strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	if got := cleanName(strings.Repeat("u", 70)); len(got) != 64 {
		t.Errorf("a name is capped at 64 bytes: %d", len(got))
	}
	if got := clipName(strings.Repeat("名", 200)); got != strings.Repeat("名", 190) {
		t.Errorf("a display name is clipped to 190 characters: %d runes", len([]rune(got)))
	}
}

// TestValidNameStaysInsideThePlane: a login's rule for a chosen name is a
// subset of the metadata plane's — whatever a login accepts, the plane
// takes; the plane's bound on length is the login's; and the plane takes
// names a login does not (the strict one is the login's).
func TestValidNameStaysInsideThePlane(t *testing.T) {
	for _, name := range []string{"a", "zhang.san", "a-b_c9", strings.Repeat("a", meta.MaxUserName), "u"} {
		if !validName(name) {
			t.Errorf("validName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"", strings.Repeat("a", meta.MaxUserName+1), "a b", "a..b", "Alice", "<@all>", "张三"} {
		if validName(name) {
			t.Errorf("validName(%q) = true, want false", name)
		}
	}
	for _, name := range []string{"Alice", "a..b", "张三", "Zhang!"} {
		if err := meta.ValidUserName(name); err != nil {
			t.Errorf("the plane refuses %q (%v); it is the login that narrows the rule", name, err)
		}
		if validName(name) {
			t.Errorf("validName(%q) = true; the login must be the strict one", name)
		}
	}
}
