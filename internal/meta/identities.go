// The external identities (docs/design/data-model.md §19): the binding
// between an identity provider's stable id for a person and a banyan
// account. One row per (provider, external id). The login that resolves a
// code reads it, the notification dispatcher reads it to address a
// message, and a card callback reads it backwards — from the app-scoped
// open id the provider names to the account. Like UserStore and
// TokenRegistry: deliberately NOT part of the MetaStore composite;
// consumers type-assert so remote-meta gateways compile unchanged.
package meta

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrIdentityUnknown answers lookups of an identity nobody bound.
var ErrIdentityUnknown = errors.New("identity unknown")

// ErrIdentityInvalid is the validation refusal.
var ErrIdentityInvalid = errors.New("invalid identity")

// ErrIdentityTaken answers a binding the table cannot hold: the person is
// bound already — to this account or another — or the account holds an
// identity of this provider already. The checks before a binding word it
// for the caller; this is the same rule when two requests pass the checks
// at once.
var ErrIdentityTaken = errors.New("identity already bound")

// Identity is one bound external identity. Provider and ExternalID are the
// key — the provider's stable id for the person. OpenID is the provider's
// app-scoped address: what a message is sent to and what a card callback
// names. Name is what the provider showed at the last login. The provider's
// ids never cross the JSON face (json:"-").
type Identity struct {
	Provider   string `json:"provider"`
	ExternalID string `json:"-"`
	User       string `json:"user"`
	OpenID     string `json:"-"`
	Name       string `json:"name"`
	Created    int64  `json:"created"`
	Updated    int64  `json:"updated"`
}

func identityValid(id Identity) error {
	switch {
	case id.Provider == "" || len(id.Provider) > 64:
		return fmt.Errorf("%w: provider required, at most 64 bytes", ErrIdentityInvalid)
	case id.ExternalID == "" || len(id.ExternalID) > 126:
		// Sized with the provider into MySQL's index-width budget.
		return fmt.Errorf("%w: external id required, at most 126 bytes", ErrIdentityInvalid)
	case id.User == "" || len(id.User) > MaxUserName:
		// The account table's own bound on a name.
		return fmt.Errorf("%w: user required, at most %d bytes", ErrIdentityInvalid, MaxUserName)
	case len(id.OpenID) > 128:
		return fmt.Errorf("%w: open id too long (max 128 bytes)", ErrIdentityInvalid)
	case utf8.RuneCountInString(id.Name) > 190:
		return fmt.Errorf("%w: name too long (max 190 characters)", ErrIdentityInvalid)
	}
	return nil
}

// IdentityStore manages the bindings. All methods are safe for concurrent
// use; DeleteIdentity is idempotent.
type IdentityStore interface {
	// PutIdentity stores one binding (upsert by provider and external id):
	// the address and the display name follow the latest login.
	PutIdentity(ctx context.Context, id Identity) error
	// CreateIdentity stores a binding that must be new on both ends — the
	// person not bound yet, the account holding no identity of this
	// provider — in one write (ErrIdentityTaken otherwise): two requests
	// racing to bind one person cannot both land.
	CreateIdentity(ctx context.Context, id Identity) error
	// CreateBoundUser makes an account and its first binding in one write:
	// ErrUserExists when the name is taken, ErrIdentityTaken when the
	// binding is. Neither is left behind when the other fails.
	CreateBoundUser(ctx context.Context, u User, id Identity) error
	// IdentityByExternal answers one binding (ErrIdentityUnknown otherwise).
	IdentityByExternal(ctx context.Context, provider, externalID string) (Identity, error)
	// IdentityByOpenID answers the binding an app-scoped address belongs
	// to (ErrIdentityUnknown otherwise).
	IdentityByOpenID(ctx context.Context, provider, openID string) (Identity, error)
	// IdentitiesByUser answers an account's bindings, provider-sorted.
	IdentitiesByUser(ctx context.Context, user string) ([]Identity, error)
	// DeleteIdentity removes one binding (idempotent).
	DeleteIdentity(ctx context.Context, provider, externalID string) error
}

// --- memory implementation ---

func identityKey(provider, externalID string) string { return provider + "\x00" + externalID }

func (m *MemoryMetaStore) PutIdentity(_ context.Context, id Identity) error {
	if err := identityValid(id); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	c := id
	// The binding was created when it was first seen; a later login moves
	// it, it does not recreate it (the SQL upsert leaves created_at alone).
	if old, ok := m.identities[identityKey(id.Provider, id.ExternalID)]; ok {
		c.Created = old.Created
	}
	m.identities[identityKey(id.Provider, id.ExternalID)] = &c
	return nil
}

func (m *MemoryMetaStore) CreateIdentity(_ context.Context, id Identity) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.createIdentity(id)
}

// createIdentity is CreateIdentity under the store's lock.
func (m *MemoryMetaStore) createIdentity(id Identity) error {
	if err := identityValid(id); err != nil {
		return err
	}
	if _, bound := m.identities[identityKey(id.Provider, id.ExternalID)]; bound {
		return fmt.Errorf("%w: %s/%s", ErrIdentityTaken, id.Provider, id.ExternalID)
	}
	for _, other := range m.identities {
		if other.Provider == id.Provider && other.User == id.User {
			return fmt.Errorf("%w: %s already holds a %s identity", ErrIdentityTaken, id.User, id.Provider)
		}
	}
	c := id
	m.identities[identityKey(id.Provider, id.ExternalID)] = &c
	return nil
}

func (m *MemoryMetaStore) CreateBoundUser(_ context.Context, u User, id Identity) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := userValid(u); err != nil {
		return err
	}
	if _, exists := m.users[u.Name]; exists {
		return fmt.Errorf("%w: %s", ErrUserExists, u.Name)
	}
	if err := m.createIdentity(id); err != nil {
		return err
	}
	c := u
	m.users[u.Name] = &c
	return nil
}

func (m *MemoryMetaStore) IdentityByExternal(_ context.Context, provider, externalID string) (Identity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id, ok := m.identities[identityKey(provider, externalID)]
	if !ok {
		return Identity{}, fmt.Errorf("%w: %s/%s", ErrIdentityUnknown, provider, externalID)
	}
	return *id, nil
}

func (m *MemoryMetaStore) IdentityByOpenID(_ context.Context, provider, openID string) (Identity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// The blank address is nobody's: an unlinked provider's row would
	// otherwise answer for every lookup that carries nothing.
	if openID == "" {
		return Identity{}, fmt.Errorf("%w: %s has no such address", ErrIdentityUnknown, provider)
	}
	for _, id := range m.identities {
		if id.Provider == provider && id.OpenID == openID {
			return *id, nil
		}
	}
	return Identity{}, fmt.Errorf("%w: %s has no such address", ErrIdentityUnknown, provider)
}

func (m *MemoryMetaStore) IdentitiesByUser(_ context.Context, user string) ([]Identity, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Identity
	for _, id := range m.identities {
		if id.User == user {
			out = append(out, *id)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return out[i].ExternalID < out[j].ExternalID
	})
	return out, nil
}

func (m *MemoryMetaStore) DeleteIdentity(_ context.Context, provider, externalID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.identities, identityKey(provider, externalID))
	return nil
}

// --- SQL implementation (sqlite / mysql / postgres share it) ---

func identityRowOf(id Identity) identityRow {
	return identityRow{
		Provider: id.Provider, ExternalID: id.ExternalID, Username: id.User, OpenID: id.OpenID,
		DisplayName: id.Name, CreatedAt: id.Created, UpdatedAt: id.Updated,
	}
}

func (s *SQLMetaStore) PutIdentity(ctx context.Context, id Identity) error {
	if err := identityValid(id); err != nil {
		return err
	}
	return s.orm.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "provider"}, {Name: "external_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"username", "open_id", "display_name", "updated_at"}),
	}).Create(identityRowOf(id)).Error
}

// CreateIdentity is an insert, never an upsert: the primary key and the
// unique (provider, username) index (idx_identities_account) each refuse
// one end of a binding that is not new, and the answer is the same for both.
func (s *SQLMetaStore) CreateIdentity(ctx context.Context, id Identity) error {
	if err := identityValid(id); err != nil {
		return err
	}
	row := identityRowOf(id)
	if err := s.orm.WithContext(ctx).Create(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrDuplicatedKey) {
			return fmt.Errorf("%w: %s/%s or %s already holds one", ErrIdentityTaken, id.Provider, id.ExternalID, id.User)
		}
		return err
	}
	return nil
}

func (s *SQLMetaStore) CreateBoundUser(ctx context.Context, u User, id Identity) error {
	if err := userValid(u); err != nil {
		return err
	}
	if err := identityValid(id); err != nil {
		return err
	}
	userRow, idRow := userRowOf(u), identityRowOf(id)
	return s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// The account first: its name is the likelier race — two first
		// logins offered the same candidate.
		if err := tx.Create(&userRow).Error; err != nil {
			if errors.Is(err, gorm.ErrDuplicatedKey) {
				return fmt.Errorf("%w: %s", ErrUserExists, u.Name)
			}
			return err
		}
		if err := tx.Create(&idRow).Error; err != nil {
			if errors.Is(err, gorm.ErrDuplicatedKey) {
				return fmt.Errorf("%w: %s/%s or %s already holds one", ErrIdentityTaken, id.Provider, id.ExternalID, id.User)
			}
			return err
		}
		return nil
	})
}

func (s *SQLMetaStore) IdentityByExternal(ctx context.Context, provider, externalID string) (Identity, error) {
	var row identityRow
	err := s.orm.WithContext(ctx).Where("provider = ? AND external_id = ?", provider, externalID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Identity{}, fmt.Errorf("%w: %s/%s", ErrIdentityUnknown, provider, externalID)
	}
	if err != nil {
		return Identity{}, err
	}
	return row.identity(), nil
}

func (s *SQLMetaStore) IdentityByOpenID(ctx context.Context, provider, openID string) (Identity, error) {
	if openID == "" {
		return Identity{}, fmt.Errorf("%w: %s has no such address", ErrIdentityUnknown, provider)
	}
	var row identityRow
	err := s.orm.WithContext(ctx).Where("provider = ? AND open_id = ?", provider, openID).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Identity{}, fmt.Errorf("%w: %s has no such address", ErrIdentityUnknown, provider)
	}
	if err != nil {
		return Identity{}, err
	}
	return row.identity(), nil
}

func (s *SQLMetaStore) IdentitiesByUser(ctx context.Context, user string) ([]Identity, error) {
	var rows []identityRow
	if err := s.orm.WithContext(ctx).Where("username = ?", user).Order("provider, external_id").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]Identity, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.identity())
	}
	return out, nil
}

func (s *SQLMetaStore) DeleteIdentity(ctx context.Context, provider, externalID string) error {
	return s.orm.WithContext(ctx).
		Where("provider = ? AND external_id = ?", provider, externalID).Delete(&identityRow{}).Error
}
