package cli

// `branch rule` flags are checked in the client before a request is made
// (docs/client/cli.md §5b): the ranks have to be the API's, the level and
// its direct-push spelling have to agree, and the merge-request gate
// belongs at the root — a directory timeline has no merge request for a
// way in (docs/design/branch-protection.md §3).
import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRuleFlagsRefuseTheGateOffTheRoot(t *testing.T) {
	cases := []struct {
		name string
		f    ruleFlags
		want string
	}{
		{"nobody pushes a directory", ruleFlags{sub: "/lib", directPush: "none"}, "--sub /lib"},
		{"the shorthand on a directory", ruleFlags{sub: "/lib/nested", level: "merge-request-only"}, "--sub /lib/nested"},
		{"the owner's line on a directory", ruleFlags{sub: "/lib", directPush: "owner"}, ""},
		{"the gate at the root", ruleFlags{directPush: "none"}, ""},
		{"the gate on the root spelled as a directory", ruleFlags{sub: "/", directPush: "none"}, ""},
		{"the gate with the root's empty spelling", ruleFlags{sub: "", level: "merge-request-only"}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := checkRuleFlags("set", "main", tc.f, false)
			if tc.want == "" {
				assert.NoError(t, err)
				return
			}
			usage, ok := err.(*usageError)
			if !ok {
				t.Fatalf("error = %v, want a usage error", err)
			}
			assert.Contains(t, usage.msg, tc.want)
		})
	}
}
