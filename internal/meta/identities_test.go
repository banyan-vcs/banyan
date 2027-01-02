package meta

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestIdentityStore runs the binding table against every backend the matrix
// has: the round trip, the three lookups, the upsert that moves a binding,
// and the delete.
func TestIdentityStore(t *testing.T) {
	for name, open := range metaOpeners() {
		store, done := open(t)
		is, ok := store.(IdentityStore)
		if !ok {
			done()
			t.Skipf("%s carries no identity store", name)
		}
		t.Run(name, func(t *testing.T) {
			defer done()
			ctx := context.Background()
			alice := Identity{Provider: "feishu", ExternalID: "on_1", User: "alice", OpenID: "ou_1", Name: "Alice", Created: 100, Updated: 100}
			bob := Identity{Provider: "feishu", ExternalID: "on_2", User: "bob", OpenID: "ou_2", Name: "Bob", Created: 100, Updated: 100}
			wecom := Identity{Provider: "wecom", ExternalID: "w_1", User: "alice", OpenID: "wo_1", Name: "Alice W", Created: 100, Updated: 100}
			for _, id := range []Identity{alice, bob, wecom} {
				if err := is.PutIdentity(ctx, id); err != nil {
					t.Fatalf("put %s/%s: %v", id.Provider, id.ExternalID, err)
				}
			}
			if got, err := is.IdentityByExternal(ctx, "feishu", "on_1"); err != nil || got != alice {
				t.Fatalf("by external = %+v, %v; want %+v", got, err, alice)
			}
			if got, err := is.IdentityByOpenID(ctx, "feishu", "ou_2"); err != nil || got != bob {
				t.Fatalf("by open id = %+v, %v; want %+v", got, err, bob)
			}
			// The same external id under another provider is another row.
			if _, err := is.IdentityByExternal(ctx, "wecom", "on_1"); !errors.Is(err, ErrIdentityUnknown) {
				t.Errorf("provider-scoped lookup: %v, want ErrIdentityUnknown", err)
			}

			// A later login moves the binding to another account and
			// address; the row keeps when it was first created, and the
			// old address is nobody's.
			moved := alice
			moved.User, moved.OpenID, moved.Name, moved.Updated = "carol", "ou_9", "Carol", 200
			if err := is.PutIdentity(ctx, moved); err != nil {
				t.Fatalf("upsert: %v", err)
			}
			if got, err := is.IdentityByExternal(ctx, "feishu", "on_1"); err != nil || got != moved {
				t.Fatalf("after upsert = %+v, %v; want %+v", got, err, moved)
			}
			if _, err := is.IdentityByOpenID(ctx, "feishu", "ou_1"); !errors.Is(err, ErrIdentityUnknown) {
				t.Errorf("the address a binding left behind: %v, want ErrIdentityUnknown", err)
			}
			if got, err := is.IdentityByOpenID(ctx, "feishu", "ou_9"); err != nil || got.User != "carol" {
				t.Errorf("by the new address = %+v, %v; want carol", got, err)
			}
			// A blank address is nobody's, however many rows carry one.
			if _, err := is.IdentityByOpenID(ctx, "feishu", ""); !errors.Is(err, ErrIdentityUnknown) {
				t.Errorf("blank open id: %v, want ErrIdentityUnknown", err)
			}

			// By account: what is left of alice, provider-sorted.
			aliceNow := wecom
			aliceNow.Provider = "feishu"
			aliceNow.ExternalID, aliceNow.OpenID, aliceNow.Name = "on_7", "ou_7", "Alice F"
			if err := is.PutIdentity(ctx, aliceNow); err != nil {
				t.Fatalf("put alice's second binding: %v", err)
			}
			list, err := is.IdentitiesByUser(ctx, "alice")
			if err != nil || len(list) != 2 || list[0] != aliceNow || list[1] != wecom {
				t.Fatalf("by user = %+v, %v; want feishu/on_7 then wecom/w_1", list, err)
			}
			if list, err := is.IdentitiesByUser(ctx, "nobody"); err != nil || len(list) != 0 {
				t.Errorf("unknown user = %+v, %v; want nothing", list, err)
			}

			// Delete takes the row and is idempotent.
			for i := 0; i < 2; i++ {
				if err := is.DeleteIdentity(ctx, "feishu", "on_1"); err != nil {
					t.Fatalf("delete #%d: %v", i+1, err)
				}
			}
			if _, err := is.IdentityByExternal(ctx, "feishu", "on_1"); !errors.Is(err, ErrIdentityUnknown) {
				t.Errorf("after delete: %v, want ErrIdentityUnknown", err)
			}
			if list, _ := is.IdentitiesByUser(ctx, "carol"); len(list) != 0 {
				t.Errorf("carol still holds %+v", list)
			}
		})
	}
}

// TestIdentityCreateIsOneWrite: a binding that must be new is an insert,
// never an upsert — a person bound already, or an account already holding
// this provider, is refused on every backend; and an account with its
// first binding lands together or not at all.
func TestIdentityCreateIsOneWrite(t *testing.T) {
	for name, open := range metaOpeners() {
		store, done := open(t)
		is, ok := store.(IdentityStore)
		if !ok {
			done()
			t.Skipf("%s carries no identity store", name)
		}
		us, hasUsers := store.(UserStore)
		t.Run(name, func(t *testing.T) {
			defer done()
			ctx := context.Background()
			alice := Identity{Provider: "feishu", ExternalID: "on_1", User: "alice", OpenID: "ou_1", Created: 100, Updated: 100}
			if err := is.CreateIdentity(ctx, alice); err != nil {
				t.Fatalf("create: %v", err)
			}
			for name, again := range map[string]Identity{
				"the person again, to another account":                {Provider: "feishu", ExternalID: "on_1", User: "bob", OpenID: "ou_1", Created: 100, Updated: 100},
				"the person again, to the same account":               alice,
				"another person, an account that holds this provider": {Provider: "feishu", ExternalID: "on_2", User: "alice", OpenID: "ou_2", Created: 100, Updated: 100},
			} {
				if err := is.CreateIdentity(ctx, again); !errors.Is(err, ErrIdentityTaken) {
					t.Errorf("%s: %v, want ErrIdentityTaken", name, err)
				}
			}
			// The refusals moved nothing: the row that was there still is.
			if got, err := is.IdentityByExternal(ctx, "feishu", "on_1"); err != nil || got != alice {
				t.Errorf("after the refusals = %+v, %v; want the first binding", got, err)
			}
			if _, err := is.IdentityByExternal(ctx, "feishu", "on_2"); !errors.Is(err, ErrIdentityUnknown) {
				t.Errorf("the refused person left a row: %v", err)
			}
			// Another provider is another slot: one binding each.
			if err := is.CreateIdentity(ctx, Identity{Provider: "wecom", ExternalID: "on_2", User: "alice", OpenID: "wo_2", Created: 100, Updated: 100}); err != nil {
				t.Errorf("a second provider for one account: %v", err)
			}
			if !hasUsers {
				return
			}
			// An account and its first binding land together.
			carol := User{Name: "carol", Password: "hash", CreatedAt: 100}
			if err := is.CreateBoundUser(ctx, carol, Identity{Provider: "feishu", ExternalID: "on_3", User: "carol", OpenID: "ou_3", Created: 100, Updated: 100}); err != nil {
				t.Fatalf("create a bound account: %v", err)
			}
			if got, err := us.UserByName(ctx, "carol"); err != nil || got.Name != "carol" {
				t.Errorf("the account = %+v, %v; want carol", got, err)
			}
			// A name that is taken: no binding is left behind.
			if err := is.CreateBoundUser(ctx, carol, Identity{Provider: "feishu", ExternalID: "on_4", User: "carol", OpenID: "ou_4", Created: 100, Updated: 100}); !errors.Is(err, ErrUserExists) {
				t.Errorf("a taken name: %v, want ErrUserExists", err)
			}
			if _, err := is.IdentityByExternal(ctx, "feishu", "on_4"); !errors.Is(err, ErrIdentityUnknown) {
				t.Errorf("a refused account left a binding behind: %v", err)
			}
			// A binding that is taken: no account is left behind.
			dave := User{Name: "dave", Password: "hash", CreatedAt: 100}
			if err := is.CreateBoundUser(ctx, dave, Identity{Provider: "feishu", ExternalID: "on_3", User: "dave", OpenID: "ou_3", Created: 100, Updated: 100}); !errors.Is(err, ErrIdentityTaken) {
				t.Errorf("a taken binding: %v, want ErrIdentityTaken", err)
			}
			if _, err := us.UserByName(ctx, "dave"); !errors.Is(err, ErrUserUnknown) {
				t.Errorf("a refused binding left an account behind: %v", err)
			}
		})
	}
}

// TestIdentityValidation: the shapes the store refuses, and the longest
// ones it takes.
func TestIdentityValidation(t *testing.T) {
	m := NewMemoryMetaStore()
	ctx := context.Background()
	for name, bad := range map[string]Identity{
		"no provider":          {ExternalID: "on_1", User: "alice"},
		"provider too long":    {Provider: strings.Repeat("p", 65), ExternalID: "on_1", User: "alice"},
		"no external id":       {Provider: "feishu", User: "alice"},
		"external id too long": {Provider: "feishu", ExternalID: strings.Repeat("x", 127), User: "alice"},
		"no user":              {Provider: "feishu", ExternalID: "on_1"},
		"user too long":        {Provider: "feishu", ExternalID: "on_1", User: strings.Repeat("u", 65)},
		"open id too long":     {Provider: "feishu", ExternalID: "on_1", User: "alice", OpenID: strings.Repeat("o", 129)},
		"name too long":        {Provider: "feishu", ExternalID: "on_1", User: "alice", Name: strings.Repeat("名", 191)},
	} {
		if err := m.PutIdentity(ctx, bad); !errors.Is(err, ErrIdentityInvalid) {
			t.Errorf("%s: %v, want ErrIdentityInvalid", name, err)
		}
	}
	longest := Identity{
		Provider: strings.Repeat("p", 64), ExternalID: strings.Repeat("x", 126), User: "alice",
		OpenID: strings.Repeat("o", 128), Name: strings.Repeat("名", 190),
	}
	if err := m.PutIdentity(ctx, longest); err != nil {
		t.Errorf("the longest accepted shape: %v", err)
	}
	// The account is not checked here: the store holds bindings, the
	// account table says who exists, and the login asks before it binds.
}
