package auth

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
)

// optsInner implements the core Service plus EVERY optional capability.
// It records the calls that reach it, so the test can tell delegation
// apart from a wrapper that merely satisfies the interface.
type optsInner struct{ calls []string }

func (f *optsInner) Identify(*http.Request) Identity               { return Identity{} }
func (f *optsInner) IdentifyKey(string, []byte) Identity           { return Identity{} }
func (f *optsInner) VisibleRefs(Identity, string, []Ref) []Ref     { return nil }
func (f *optsInner) CanFetch(Identity, string, string) bool        { return true }
func (f *optsInner) CanPush(Identity, string, string, string) bool { return true }
func (f *optsInner) CanAdmin(Identity, string) bool {
	f.calls = append(f.calls, "admin")
	return true
}
func (f *optsInner) RepoOwner(Identity, string) bool {
	f.calls = append(f.calls, "owner")
	return true
}
func (f *optsInner) InvalidateCredentials() {
	f.calls = append(f.calls, "invalidate")
}

// ungovernedMembers is a ledger with no rows and no repository records:
// the member gate passes through, and the owner question falls to the
// inner policy.
type ungovernedMembers struct{}

func (ungovernedMembers) SetGroupMember(context.Context, string, meta.Member) error { return nil }
func (ungovernedMembers) GroupMembers(context.Context, string) ([]meta.Member, error) {
	return nil, nil
}
func (ungovernedMembers) SetRepoMember(context.Context, string, meta.Member) error { return nil }
func (ungovernedMembers) RepoMembers(context.Context, string) ([]meta.Member, error) {
	return nil, nil
}
func (ungovernedMembers) RepoEffectiveMembers(context.Context, string) ([]meta.EffectiveMember, error) {
	return nil, nil
}
func (ungovernedMembers) MemberRank(context.Context, string, string) (string, bool, error) {
	return "", false, nil
}

// TestDecoratorForwardingKeepsOptionalCapabilities: every decorator must
// keep every optional capability its inner implements reachable — the RPC
// management gates, the branch-rule gate and the password-change path all
// find them by type assertion on the OUTERMOST policy, so a missing
// forwarder silently drops the capability from the whole stack.
func TestDecoratorForwardingKeepsOptionalCapabilities(t *testing.T) {
	stacks := []struct {
		name string
		wrap func(*optsInner) Service
	}{
		{"TokenPolicy", func(in *optsInner) Service { return &TokenPolicy{Inner: in} }},
		{"KeyPolicy", func(in *optsInner) Service { return &KeyPolicy{Inner: in} }},
		{"SubtreeRulePolicy", func(in *optsInner) Service {
			// An empty rule store: no covering rule, so the git decisions
			// delegate to the inner policy unchanged.
			return &SubtreeRulePolicy{Inner: in, Rules: meta.NewMemoryMetaStore()}
		}},
		{"MemberPolicy", func(in *optsInner) Service { return &MemberPolicy{Inner: in, Members: ungovernedMembers{}} }},
	}

	for _, st := range stacks {
		t.Run(st.name, func(t *testing.T) {
			in := &optsInner{}
			svc := st.wrap(in)

			ac, ok := svc.(AdminChecker)
			require.True(t, ok, "AdminChecker lost through %s", st.name)
			require.True(t, ac.CanAdmin(Identity{User: "u"}, "r"), "%s must forward CanAdmin", st.name)
			require.Contains(t, in.calls, "admin", "%s must ASK the inner policy", st.name)

			oc, ok := svc.(OwnerChecker)
			require.True(t, ok, "OwnerChecker lost through %s", st.name)
			require.True(t, oc.RepoOwner(Identity{User: "u"}, "r"), "%s must forward RepoOwner", st.name)
			require.Contains(t, in.calls, "owner", "%s must ASK the inner policy", st.name)

			ci, ok := svc.(CredentialInvalidator)
			require.True(t, ok, "CredentialInvalidator lost through %s", st.name)
			ci.InvalidateCredentials()
			require.Contains(t, in.calls, "invalidate", "%s must ASK the inner policy", st.name)

			// The core questions still reach the inner policy too.
			require.True(t, svc.CanFetch(Identity{User: "u"}, "r", ""), "%s must forward CanFetch", st.name)
		})
	}
}

// TestTokenPolicyScopeStillCapsAdminAndPush: the forwarding refactor must
// not touch the one decision the token decorator keeps — any non-empty
// scope answers before the inner policy is ever asked (a ceiling, never a
// bypass); only an unscoped token identity defers to the inner policy.
func TestTokenPolicyScopeStillCapsAdminAndPush(t *testing.T) {
	in := &optsInner{}
	svc := &TokenPolicy{Inner: in}
	read := Identity{User: "u", Scope: meta.ScopeRead}

	require.False(t, svc.CanPush(read, "r", "", "main"), "a read-scoped token can never push")
	require.False(t, svc.CanAdmin(read, "r"), "a read-scoped token can never administer")

	write := Identity{User: "u", Scope: meta.ScopeWrite}
	require.True(t, svc.CanPush(write, "r", "", "main"), "write scope clears the ceiling")
	require.False(t, svc.CanAdmin(write, "r"), "write scope still cannot administer")
	require.Empty(t, in.calls, "a scoped identity never reaches the inner policy's admin answer")

	unscoped := Identity{User: "u"}
	require.True(t, svc.CanAdmin(unscoped, "r"), "no scope: the inner policy's admins answer")
	require.Contains(t, in.calls, "admin", "the unscoped question must reach the inner policy")
}
