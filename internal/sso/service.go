// Package sso runs the external-identity login (docs/gateway/authorization.md
// §8g): the code a provider answered becomes the person behind it, the
// person becomes a banyan account through the binding table
// (docs/design/data-model.md §19), and the account gets a session the
// gateway mints itself. The provider's tokens never leave this package:
// they are read once and dropped.
package sso

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/feishu"
	"github.com/banyan-vcs/banyan/internal/meta"
)

// The one kind of provider so far.
const KindFeishu = "feishu"

// Session states.
const (
	StateLinked  = "linked"  // the person is bound; a session for that account
	StateCreated = "created" // a new account was made for the person
	StatePending = "pending" // nobody is bound yet; the ticket names the person
)

// TicketTTL is how long a pending person's ticket answers: long enough to
// fill in one page, short enough that a dropped one stops mattering.
const TicketTTL = 10 * time.Minute

// What the gateway translates into its codes (docs/gateway/service-api.md
// §3.2).
var (
	ErrUnknownProvider = errors.New("unknown identity provider")
	ErrDenied          = errors.New("the identity provider refused the login")
	ErrUnreachable     = errors.New("the identity provider did not answer")
	ErrTicket          = errors.New("the login ticket is invalid or expired")
	ErrNameInvalid     = errors.New("invalid user name")
	ErrNameTaken       = errors.New("that user name is taken")
	ErrBound           = errors.New("that identity is already bound")
	ErrNoBinding       = errors.New("no such binding")
)

// Provider is one identity provider the login accepts.
type Provider struct {
	ID    string
	Kind  string
	Label string
	// AutoRegister makes a first login an account at once; without it the
	// login pauses and the person links or creates one on the page.
	AutoRegister bool
	// UsernameFrom is the profile field a new account takes its name from
	// first: user_id, name or email. Empty is user_id; the others follow
	// in that order, and the provider's address is always the last resort.
	UsernameFrom string
	// Scopes is what the authorization request asks for beyond the
	// provider's minimum, space-separated.
	Scopes []string
	// Client talks to the provider; its app secret also signs the tickets.
	Client *feishu.Client
}

// ProviderInfo is what the listing says about a provider — enough for the
// web tier to send a browser to the provider's authorize page, and
// nothing secret.
type ProviderInfo struct {
	ID           string `json:"id"`
	Kind         string `json:"kind"`
	Label        string `json:"label"`
	AuthorizeURL string `json:"authorizeUrl"`
	ClientID     string `json:"clientId"`
	Scopes       string `json:"scopes"`
	AutoRegister bool   `json:"autoRegister"`
}

// Service resolves logins against the configured providers.
type Service struct {
	Providers  []Provider
	Identities meta.IdentityStore
	Users      meta.UserStore
	Tokens     meta.TokenRegistry
	// ConfigUsers names the accounts that live in the deployment's config
	// file: a new account never takes one of their names, which would
	// shadow them.
	ConfigUsers map[string]bool
	// ConfigAdmins names the accounts the config file makes administrators:
	// their session administers, as it would over a password.
	ConfigAdmins map[string]bool
	// TTL is the minted session's life; zero is auth.SessionTTL.
	TTL time.Duration
	// Now overrides the clock (tests).
	Now func() time.Time
}

// Session is one login's outcome, as the API answers it. Exactly one of
// Token and Ticket is set.
type Session struct {
	State    string `json:"state"`
	Provider string `json:"provider"`
	// User is the account the session is for.
	User    string `json:"user"`
	Token   string `json:"token"`
	Expires int64  `json:"expires"`
	// Ticket names a person nobody is bound to, for the link-or-create
	// call. It is not a credential.
	Ticket string `json:"ticket"`
	// Name is what the provider called the person.
	Name string `json:"name"`
	// SuggestedUsername is the first name a new account would take —
	// empty when the profile offers none.
	SuggestedUsername string `json:"suggestedUsername"`
	// UsernameTaken is true when every name the profile offers is
	// somebody's already: binding is the only way on.
	UsernameTaken bool `json:"usernameTaken"`
}

// Providers lists what is configured, in order.
func (s *Service) Listing() []ProviderInfo {
	out := make([]ProviderInfo, 0, len(s.Providers))
	for _, p := range s.Providers {
		out = append(out, ProviderInfo{
			ID: p.ID, Kind: p.Kind, Label: p.Label, AuthorizeURL: p.Client.AuthorizeURL(),
			ClientID: p.Client.AppID, Scopes: strings.Join(p.Scopes, " "), AutoRegister: p.AutoRegister,
		})
	}
	return out
}

func (s *Service) provider(id string) (Provider, bool) {
	for _, p := range s.Providers {
		if p.ID == id {
			return p, true
		}
	}
	return Provider{}, false
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Login resolves the code a provider just answered: the person behind it
// is bound, and gets a session; or is not bound, and gets a ticket — or,
// with AutoRegister, an account and a session. linkOnly is a binding round
// trip (docs/web/web-layer.md §2a): the caller is an account already, so
// nobody is made an account here — the person comes back as a ticket for
// the caller to bind, whatever AutoRegister says.
func (s *Service) Login(ctx context.Context, providerID, code, redirectURI, verifier string, linkOnly bool) (Session, error) {
	p, ok := s.provider(providerID)
	if !ok {
		return Session{}, fmt.Errorf("%w: %s", ErrUnknownProvider, providerID)
	}
	u, err := s.resolve(ctx, p, code, redirectURI, verifier)
	if err != nil {
		return Session{}, err
	}
	return s.admit(ctx, p, u, linkOnly)
}

// resolve trades the code for the person behind it.
func (s *Service) resolve(ctx context.Context, p Provider, code, redirectURI, verifier string) (feishu.User, error) {
	tok, err := p.Client.ExchangeCode(ctx, code, redirectURI, verifier)
	if err != nil {
		return feishu.User{}, classified(err)
	}
	u, err := p.Client.UserInfo(ctx, tok.AccessToken)
	if err != nil {
		return feishu.User{}, classified(err)
	}
	if u.OpenID == "" {
		// No address at all is not a person the provider vouched for.
		return feishu.User{}, fmt.Errorf("%w: the provider named nobody", ErrDenied)
	}
	return u, nil
}

// classified sorts a provider failure: the platform not answering is
// unreachability, everything else is a refusal.
func classified(err error) error {
	if feishu.Platform.Transient(err) {
		return fmt.Errorf("%w: %v", ErrUnreachable, err)
	}
	return fmt.Errorf("%w: %v", ErrDenied, err)
}

// externalID is the provider's stable id for the person: the one that is
// the same across a developer's apps, falling back to the app's own.
func externalID(u feishu.User) string {
	if u.UnionID != "" {
		return u.UnionID
	}
	return u.OpenID
}

// admit decides what becomes of a person the provider vouched for.
func (s *Service) admit(ctx context.Context, p Provider, u feishu.User, linkOnly bool) (Session, error) {
	now := s.now()
	id, err := s.Identities.IdentityByExternal(ctx, p.ID, externalID(u))
	switch {
	case err == nil:
		// A later login moves the binding to the address of this app and
		// to the name the provider shows now.
		id.OpenID, id.Name, id.Updated = u.OpenID, clipName(u.Name), now.Unix()
		if err := s.Identities.PutIdentity(ctx, id); err != nil {
			return Session{}, refused(err)
		}
		return s.session(ctx, p, id.User, StateLinked, u.Name)
	case !errors.Is(err, meta.ErrIdentityUnknown):
		return Session{}, err
	}
	names := candidates(p, u)
	if p.AutoRegister && !linkOnly {
		for _, name := range names {
			free, err := s.nameFree(ctx, name)
			if err != nil {
				return Session{}, err
			}
			if !free {
				continue
			}
			err = s.create(ctx, p, u, name, now)
			if errors.Is(err, meta.ErrUserExists) {
				// Taken between the lookup and the insert: the next name.
				continue
			}
			if err != nil {
				return Session{}, err
			}
			return s.session(ctx, p, name, StateCreated, u.Name)
		}
		// Every name is somebody's: the person picks on the page.
	}
	ticket, err := s.ticket(p, u, now)
	if err != nil {
		return Session{}, err
	}
	sess := Session{State: StatePending, Provider: p.ID, Name: clipName(u.Name), Ticket: ticket}
	// The page offers the first name that is free, if the profile has one.
	for _, name := range names {
		free, err := s.nameFree(ctx, name)
		if err != nil {
			return Session{}, err
		}
		if free {
			sess.SuggestedUsername = name
			break
		}
	}
	sess.UsernameTaken = sess.SuggestedUsername == ""
	return sess, nil
}

// Create gives the person behind a ticket an account — `username`, or the
// first free name the profile offers — and answers their session. The
// identity must still be unbound: one bound since the ticket was issued
// signs in again instead.
func (s *Service) Create(ctx context.Context, providerID, ticket, username string) (Session, error) {
	p, u, err := s.claims(providerID, ticket)
	if err != nil {
		return Session{}, err
	}
	bound, user, err := s.boundTo(ctx, p.ID, externalID(u))
	if err != nil {
		return Session{}, err
	}
	if bound {
		return Session{}, fmt.Errorf("%w: %s, sign in again", ErrBound, user)
	}
	now := s.now()
	if username == "" {
		for _, name := range candidates(p, u) {
			free, err := s.nameFree(ctx, name)
			if err != nil {
				return Session{}, err
			}
			if free {
				username = name
				break
			}
		}
		if username == "" {
			return Session{}, ErrNameTaken
		}
	} else if err := s.checkName(ctx, username); err != nil {
		return Session{}, err
	}
	if err := s.create(ctx, p, u, username, now); err != nil {
		// The name went to a login a moment earlier: the same answer as a
		// name that was taken all along.
		if errors.Is(err, meta.ErrUserExists) {
			return Session{}, fmt.Errorf("%w: %s", ErrNameTaken, username)
		}
		return Session{}, err
	}
	return s.session(ctx, p, username, StateCreated, u.Name)
}

// Link binds the person behind a ticket to an account the caller has
// already proven control of, and answers a session for it.
func (s *Service) Link(ctx context.Context, providerID, ticket, user string) (Session, error) {
	p, u, err := s.claims(providerID, ticket)
	if err != nil {
		return Session{}, err
	}
	ext := externalID(u)
	bound, boundUser, err := s.boundTo(ctx, p.ID, ext)
	if err != nil {
		return Session{}, err
	}
	if bound {
		if boundUser != user {
			return Session{}, fmt.Errorf("%w: to %s", ErrBound, boundUser)
		}
		// Already this account's: the session is all that is asked for.
		return s.session(ctx, p, user, StateLinked, u.Name)
	}
	mine, err := s.Identities.IdentitiesByUser(ctx, user)
	if err != nil {
		return Session{}, err
	}
	for _, id := range mine {
		if id.Provider == p.ID {
			return Session{}, fmt.Errorf("%w: %s already holds a %s identity", ErrBound, user, p.ID)
		}
	}
	now := s.now()
	// The checks above word the refusals; the insert is the same rule for
	// two requests that pass them at once — a ticket used in two tabs.
	if err := s.Identities.CreateIdentity(ctx, meta.Identity{
		Provider: p.ID, ExternalID: ext, User: user, OpenID: u.OpenID,
		Name: clipName(u.Name), Created: now.Unix(), Updated: now.Unix(),
	}); err != nil {
		if errors.Is(err, meta.ErrIdentityTaken) {
			return Session{}, fmt.Errorf("%w: %s/%s", ErrBound, p.ID, ext)
		}
		return Session{}, refused(err)
	}
	return s.session(ctx, p, user, StateLinked, u.Name)
}

// Unlink drops the account's bindings to one provider.
func (s *Service) Unlink(ctx context.Context, user, providerID string) error {
	mine, err := s.Identities.IdentitiesByUser(ctx, user)
	if err != nil {
		return err
	}
	n := 0
	for _, id := range mine {
		if id.Provider == providerID {
			if err := s.Identities.DeleteIdentity(ctx, id.Provider, id.ExternalID); err != nil {
				return err
			}
			n++
		}
	}
	if n == 0 {
		return fmt.Errorf("%w: %s on %s", ErrNoBinding, providerID, user)
	}
	return nil
}

// create makes an account for the person and binds them to it, in one
// write: an account whose binding fails is not left behind. The account's
// password is random and its plaintext is dropped on purpose: the person
// signs in through the provider, and an administrator's reset
// (docs/gateway/authorization.md §2a) is the way to a password.
func (s *Service) create(ctx context.Context, p Provider, u feishu.User, name string, now time.Time) error {
	hash, err := auth.HashPassword(auth.RandomPassword())
	if err != nil {
		return err
	}
	err = s.Identities.CreateBoundUser(ctx, meta.User{Name: name, Password: hash, CreatedAt: now.Unix()}, meta.Identity{
		Provider: p.ID, ExternalID: externalID(u), User: name, OpenID: u.OpenID,
		Name: clipName(u.Name), Created: now.Unix(), Updated: now.Unix(),
	})
	if errors.Is(err, meta.ErrIdentityTaken) {
		return fmt.Errorf("%w: %s, sign in again", ErrBound, u.Name)
	}
	return refused(err)
}

// refused words the plane's own refusal to hold an identity as a refusal
// of the login: an id past its column is nobody the plane can bind, so the
// caller hears the plane's reason as a denial, not as a failure.
func refused(err error) error {
	if errors.Is(err, meta.ErrIdentityInvalid) {
		return fmt.Errorf("%w: %v", ErrDenied, err)
	}
	return err
}

// session mints the account's session: the scope of the account — an
// administrator's session administers, anyone else's writes. The config
// file's administrators and the account table's flag each grant it, as
// they do over a password.
func (s *Service) session(ctx context.Context, p Provider, user, state, name string) (Session, error) {
	ttl := s.TTL
	if ttl == 0 {
		ttl = auth.SessionTTL
	}
	scope := meta.ScopeWrite
	if s.ConfigAdmins[user] {
		scope = meta.ScopeAdmin
	} else if acct, err := s.Users.UserByName(ctx, user); err == nil && acct.Admin {
		scope = meta.ScopeAdmin
	}
	plain, info, err := auth.MintSessionAs(ctx, s.Tokens, user, scope, ttl, s.now(), "web-session", p.ID)
	if err != nil {
		return Session{}, err
	}
	return Session{State: state, Provider: p.ID, User: user, Token: plain, Expires: info.Expires, Name: clipName(name)}, nil
}

// boundTo answers whether the identity is bound, and to whom.
func (s *Service) boundTo(ctx context.Context, provider, ext string) (bool, string, error) {
	id, err := s.Identities.IdentityByExternal(ctx, provider, ext)
	if errors.Is(err, meta.ErrIdentityUnknown) {
		return false, "", nil
	}
	if err != nil {
		return false, "", err
	}
	return true, id.User, nil
}

// nameFree reports whether no account goes by that name — in the table
// or in the config file.
func (s *Service) nameFree(ctx context.Context, name string) (bool, error) {
	if s.ConfigUsers[name] {
		return false, nil
	}
	_, err := s.Users.UserByName(ctx, name)
	if errors.Is(err, meta.ErrUserUnknown) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, nil
}

// checkName validates a chosen name and refuses one that is taken.
func (s *Service) checkName(ctx context.Context, name string) error {
	if !validName(name) {
		return fmt.Errorf("%w: lower-case letters, digits, dot, underscore or dash — 1 to 64 bytes, not starting or ending with a dot or dash, no dot pair", ErrNameInvalid)
	}
	free, err := s.nameFree(ctx, name)
	if err != nil {
		return err
	}
	if !free {
		return fmt.Errorf("%w: %s", ErrNameTaken, name)
	}
	return nil
}

// validName is the one rule for an account's name that a login makes: a
// name the metadata plane takes (meta.ValidUserName — so a login never
// proposes what the plane would refuse) that is also what cleanName
// leaves behind — lower-case ASCII letters, digits, dot, underscore and
// dash — with no dot pair. A name is a person's own choice on the link
// page, so it is held to this whoever the person is: no markup a chat
// message would read, nothing a path would take twice.
func validName(name string) bool {
	return meta.ValidUserName(name) == nil && name == cleanName(name) && !strings.Contains(name, "..")
}

// candidates lists the user names a new account may take, best first —
// each one a name validName accepts.
func candidates(p Provider, u feishu.User) []string {
	bySource := []struct{ source, value string }{
		{"user_id", u.UserID},
		{"email", addressLocal(u.Email)},
		{"email", addressLocal(u.EnterpriseEmail)},
		{"name", u.Name},
		{"name", u.EnName},
		{"open_id", u.OpenID},
	}
	if p.UsernameFrom != "" && p.UsernameFrom != "user_id" {
		// The configured source leads; the rest keep their order.
		rest := bySource
		bySource = nil
		for _, f := range rest {
			if f.source == p.UsernameFrom {
				bySource = append(bySource, f)
			}
		}
		for _, f := range rest {
			if f.source != p.UsernameFrom {
				bySource = append(bySource, f)
			}
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, f := range bySource {
		name := cleanName(f.value)
		if !validName(name) || seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

// addressLocal is the part of a mail address before the @.
func addressLocal(addr string) string {
	local, _, _ := strings.Cut(addr, "@")
	return local
}

// cleanName turns a profile field into a user name: ASCII letters and
// digits in lower case with dot, underscore and dash. A "+tag" on an
// address is dropped, and so is everything else — a name written in
// another script offers nothing here, and the next candidate is asked.
func cleanName(s string) string {
	if plus := strings.Index(s, "+"); plus > 0 {
		s = s[:plus]
	}
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		}
	}
	out := strings.Trim(b.String(), ".-")
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

// clipName keeps a provider's display name inside its column.
func clipName(name string) string { return clipRunes(name, 190) }

// clipRunes keeps a profile string within max characters, on a boundary.
func clipRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n == max {
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// clipBytes keeps a profile string within max bytes, on a boundary.
func clipBytes(s string, max int) string {
	for len(s) > max {
		_, size := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-size]
	}
	return s
}

// --- the ticket ---

// ticketMaxLen is the longest ticket: the web tier parks a pending
// login's ticket in a 2048-wide column (docs/web/web-layer.md §2a), and a
// profile with long names and addresses would overflow it.
const ticketMaxLen = 2048

// ticketClaims is what a pending login carries between calls: who the
// provider vouched for, until when. It is readable by whoever holds it
// (their own profile) and writable by nobody — the signature is the
// provider's app secret.
type ticketClaims struct {
	Provider   string `json:"p"`
	ExternalID string `json:"e"`
	OpenID     string `json:"o"`
	Name       string `json:"n"`
	UserID     string `json:"u,omitempty"`
	Email      string `json:"m,omitempty"`
	EnName     string `json:"en,omitempty"`
	EntEmail   string `json:"ee,omitempty"`
	Expires    int64  `json:"x"`
}

func (c ticketClaims) user() feishu.User {
	return feishu.User{
		Name: c.Name, EnName: c.EnName, OpenID: c.OpenID, UnionID: c.ExternalID,
		UserID: c.UserID, Email: c.Email, EnterpriseEmail: c.EntEmail,
	}
}

func (s *Service) ticket(p Provider, u feishu.User, now time.Time) (string, error) {
	c := ticketClaims{
		Provider: p.ID, ExternalID: externalID(u), OpenID: u.OpenID, Name: clipName(u.Name),
		UserID: clipBytes(u.UserID, 64), Email: clipBytes(u.Email, 128),
		EnName: clipRunes(u.EnName, 128), EntEmail: clipBytes(u.EnterpriseEmail, 128),
		Expires: now.Add(TicketTTL).Unix(),
	}
	// A ticket over the column's width loses what only names a candidate
	// — the addresses first, then the ASCII name — until it fits. The
	// person, the display name and the address are never dropped.
	for {
		raw, err := json.Marshal(c)
		if err != nil {
			return "", err
		}
		payload := base64.RawURLEncoding.EncodeToString(raw)
		ticket := payload + "." + signTicket(p.Client.AppSecret, payload)
		switch {
		case len(ticket) <= ticketMaxLen:
			return ticket, nil
		case c.Email != "" || c.EntEmail != "":
			c.Email, c.EntEmail = "", ""
		case c.EnName != "":
			c.EnName = ""
		case c.UserID != "":
			c.UserID = ""
		default:
			// Nothing left to drop: the person is more than a ticket can
			// carry, and is told so rather than handed a broken one.
			return "", fmt.Errorf("%w: %s: the profile is too large to carry in a ticket", ErrDenied, p.ID)
		}
	}
}

// claims verifies a ticket and answers the person it names.
func (s *Service) claims(providerID, ticket string) (Provider, feishu.User, error) {
	p, ok := s.provider(providerID)
	if !ok {
		return Provider{}, feishu.User{}, fmt.Errorf("%w: %s", ErrUnknownProvider, providerID)
	}
	payload, sig, ok := strings.Cut(ticket, ".")
	if !ok {
		return Provider{}, feishu.User{}, fmt.Errorf("%w: %s", ErrTicket, providerID)
	}
	if !hmac.Equal([]byte(signTicket(p.Client.AppSecret, payload)), []byte(sig)) {
		return Provider{}, feishu.User{}, fmt.Errorf("%w: %s", ErrTicket, providerID)
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return Provider{}, feishu.User{}, fmt.Errorf("%w: %s", ErrTicket, providerID)
	}
	var c ticketClaims
	if err := json.Unmarshal(raw, &c); err != nil || c.Provider != p.ID || c.ExternalID == "" {
		return Provider{}, feishu.User{}, fmt.Errorf("%w: %s", ErrTicket, providerID)
	}
	if c.Expires <= s.now().Unix() {
		return Provider{}, feishu.User{}, fmt.Errorf("%w: %s, expired", ErrTicket, providerID)
	}
	return p, c.user(), nil
}

func signTicket(secret, payload string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
