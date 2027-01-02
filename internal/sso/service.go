// Package sso runs the external-identity login (docs/gateway/authorization.md
// §8g): the code a provider answered becomes the person behind it, the
// person becomes a banyan account through the binding table
// (docs/design/data-model.md §19), and the account gets a session the
// gateway mints itself. The provider's tokens never leave this package:
// they are read once and dropped.
package sso

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
)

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
	// first: one of the sources the provider's connector offers — Feishu
	// user_id, name or email; WeCom userid, alias or name. Empty is the
	// provider's own first choice, the others follow in that order.
	UsernameFrom string
	// Scopes is what the authorization request asks for beyond the
	// provider's minimum, space-separated.
	Scopes []string
	// Conn talks to the provider; its secret also signs the tickets.
	Conn Connector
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
	// AgentID is the WeCom app's id; empty for the others.
	AgentID      string `json:"agentId"`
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
			ID: p.ID, Kind: p.Kind, Label: p.Label, AuthorizeURL: p.Conn.authorizeURL(),
			ClientID: p.Conn.clientID(), AgentID: p.Conn.agentID(), Scopes: strings.Join(p.Scopes, " "), AutoRegister: p.AutoRegister,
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

// resolve trades the code for the person behind it, in the service's own
// terms (connector.go).
func (s *Service) resolve(ctx context.Context, p Provider, code, redirectURI, verifier string) (Identity, error) {
	who, err := p.Conn.identity(ctx, code, redirectURI, verifier)
	if err != nil {
		return Identity{}, err
	}
	if who.Address == "" {
		// No address at all is not a person the provider vouched for.
		return Identity{}, fmt.Errorf("%w: the provider named nobody", ErrDenied)
	}
	return who, nil
}

// admit decides what becomes of a person the provider vouched for.
func (s *Service) admit(ctx context.Context, p Provider, who Identity, linkOnly bool) (Session, error) {
	now := s.now()
	row, err := s.Identities.IdentityByExternal(ctx, p.ID, who.Key)
	switch {
	case err == nil:
		// A later login moves the binding to the address of this app and
		// to the name the provider shows now.
		row.OpenID, row.Name, row.Updated = who.Address, clipName(who.Name), now.Unix()
		if err := s.Identities.PutIdentity(ctx, row); err != nil {
			return Session{}, refused(err)
		}
		return s.session(ctx, p, row.User, StateLinked, who.Name)
	case !errors.Is(err, meta.ErrIdentityUnknown):
		return Session{}, err
	}
	names := candidates(p, who)
	if p.AutoRegister && !linkOnly {
		for _, name := range names {
			free, err := s.nameFree(ctx, name)
			if err != nil {
				return Session{}, err
			}
			if !free {
				continue
			}
			err = s.create(ctx, p, who, name, now)
			if errors.Is(err, meta.ErrUserExists) {
				// Taken between the lookup and the insert: the next name.
				continue
			}
			if err != nil {
				return Session{}, err
			}
			return s.session(ctx, p, name, StateCreated, who.Name)
		}
		// Every name is somebody's: the person picks on the page.
	}
	ticket, err := s.ticket(p, who, now)
	if err != nil {
		return Session{}, err
	}
	sess := Session{State: StatePending, Provider: p.ID, Name: clipName(who.Name), Ticket: ticket}
	// The page offers the first name that is free, if the profile has one.
	sess.SuggestedUsername, err = s.firstFreeName(ctx, names)
	if err != nil {
		return Session{}, err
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
	bound, user, err := s.boundTo(ctx, p.ID, u.Key)
	if err != nil {
		return Session{}, err
	}
	if bound {
		return Session{}, fmt.Errorf("%w: %s, sign in again", ErrBound, user)
	}
	now := s.now()
	if username == "" {
		var err error
		if username, err = s.firstFreeName(ctx, candidates(p, u)); err != nil {
			return Session{}, err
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
	ext := u.Key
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
	if err := s.Identities.CreateIdentity(ctx, newBinding(p, u, user, now)); err != nil {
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

// newBinding is the identity row that binds who to the account under the
// provider: the provider's key for the person, the app's address for them
// and the name it shows.
func newBinding(p Provider, who Identity, user string, now time.Time) meta.Identity {
	return meta.Identity{
		Provider: p.ID, ExternalID: who.Key, User: user, OpenID: who.Address,
		Name: clipName(who.Name), Created: now.Unix(), Updated: now.Unix(),
	}
}

// create makes an account for the person and binds them to it, in one
// write: an account whose binding fails is not left behind. The account's
// password is random and its plaintext is dropped on purpose: the person
// signs in through the provider, and an administrator's reset
// (docs/gateway/authorization.md §2a) is the way to a password.
func (s *Service) create(ctx context.Context, p Provider, who Identity, name string, now time.Time) error {
	hash, err := auth.HashPassword(auth.RandomPassword())
	if err != nil {
		return err
	}
	err = s.Identities.CreateBoundUser(ctx, meta.User{Name: name, Password: hash, CreatedAt: now.Unix()}, newBinding(p, who, name, now))
	if errors.Is(err, meta.ErrIdentityTaken) {
		return fmt.Errorf("%w: %s, sign in again", ErrBound, who.Name)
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
