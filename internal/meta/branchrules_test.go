package meta

// Branch-rule store conformance (docs/design/branch-protection.md §2, §9):
// the same battery on every backend — the key is (repo, anchor, branch), the
// four settings round-trip, the two-level shorthand fills the same way
// everywhere — and the step that carries a two-level database to the four
// settings lands the same rows everywhere.
import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/banyan-vcs/banyan/internal/model"
)

func TestBranchRuleStoreConformance(t *testing.T) {
	for name, o := range metaOpeners() {
		t.Run(name, func(t *testing.T) {
			ms, done := o(t)
			defer done()
			rs, ok := ms.(BranchRuleStore)
			if !ok {
				t.Fatalf("backend %s does not implement BranchRuleStore", name)
			}
			runBranchRuleConformance(t, rs)
		})
	}
}

// runBranchRuleConformance is the battery over any BranchRuleStore: the
// backends behind metaOpeners, and the refs RPC through RemoteMeta
// (wire_conformance_test.go).
func runBranchRuleConformance(t *testing.T, rs BranchRuleStore) {
	t.Helper()
	ctx := context.Background()

	// --- the two-level shorthand fills the settings ---
	if err := rs.PutBranchRule(ctx, BranchRule{Repo: "r", Branch: "main", Level: RuleMergeRequestOnly, Approvals: 2}); err != nil {
		t.Fatalf("put merge-request-only: %v", err)
	}
	if err := rs.PutBranchRule(ctx, BranchRule{Repo: "r", Branch: "rel", Level: RuleProtected}); err != nil {
		t.Fatalf("put protected: %v", err)
	}
	main, ok, err := rs.BranchRuleOf(ctx, "r", "", "main")
	if err != nil || !ok {
		t.Fatalf("rule of main: ok=%v err=%v", ok, err)
	}
	if want := (BranchRule{Repo: "r", Anchor: "/", Branch: "main", Level: RuleMergeRequestOnly,
		Approvals: 2, DirectPush: RuleNone, Delete: RuleNone}); main != want {
		t.Fatalf("merge-request-only shorthand = %+v, want %+v", main, want)
	}
	rel, _, err := rs.BranchRuleOf(ctx, "r", "/", "rel")
	if err != nil {
		t.Fatalf("rule of rel: %v", err)
	}
	if want := (BranchRule{Repo: "r", Anchor: "/", Branch: "rel", Level: RuleProtected,
		DirectPush: RuleOwner, Delete: RuleNone}); rel != want {
		t.Fatalf("protected shorthand = %+v, want %+v", rel, want)
	}

	// --- the four settings round-trip on their own ---
	if err := rs.PutBranchRule(ctx, BranchRule{Repo: "r", Branch: "feat", DirectPush: RuleDeveloper,
		Delete: RuleOwner, ForcePush: true, Approvals: 3}); err != nil {
		t.Fatalf("put explicit: %v", err)
	}
	feat, ok, err := rs.BranchRuleOf(ctx, "r", "/", "feat")
	if err != nil || !ok {
		t.Fatalf("rule of feat: ok=%v err=%v", ok, err)
	}
	if want := (BranchRule{Repo: "r", Anchor: "/", Branch: "feat", Level: RuleProtected,
		Approvals: 3, DirectPush: RuleDeveloper, Delete: RuleOwner, ForcePush: true}); feat != want {
		t.Fatalf("explicit settings = %+v, want %+v", feat, want)
	}

	// --- one branch, two anchors: the key tells them apart ---
	if err := rs.PutBranchRule(ctx, BranchRule{Repo: "r", Anchor: "/lib", Branch: "main", DirectPush: RuleDeveloper}); err != nil {
		t.Fatalf("put subtree rule: %v", err)
	}
	lib, ok, err := rs.BranchRuleOf(ctx, "r", "/lib", "main")
	if err != nil || !ok || lib.DirectPush != RuleDeveloper || lib.Approvals != 0 {
		t.Fatalf("rule of /lib main = %+v ok=%v err=%v", lib, ok, err)
	}
	if again, _, _ := rs.BranchRuleOf(ctx, "r", "/", "main"); again != main {
		t.Fatalf("the root's rule moved under a subtree write: %+v", again)
	}
	// Upsert is by the whole key.
	if err := rs.PutBranchRule(ctx, BranchRule{Repo: "r", Anchor: "/lib", Branch: "main", Delete: RuleDeveloper}); err != nil {
		t.Fatalf("upsert subtree rule: %v", err)
	}
	if lib, _, _ = rs.BranchRuleOf(ctx, "r", "/lib", "main"); lib.Delete != RuleDeveloper || lib.DirectPush != RuleOwner {
		t.Fatalf("upserted subtree rule = %+v", lib)
	}

	// --- listing: the root's rules first, anchor then branch ---
	rules, err := rs.BranchRules(ctx, "r")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var got []string
	for _, rule := range rules {
		got = append(got, string(rule.Anchor)+":"+rule.Branch)
	}
	if want := []string{"/:feat", "/:main", "/:rel", "/lib:main"}; !slices.Equal(got, want) {
		t.Fatalf("rule order = %v, want %v", got, want)
	}
	if rules, err = rs.BranchRules(ctx, "none"); err != nil || len(rules) != 0 {
		t.Fatalf("rules of an unknown repo = %+v err=%v", rules, err)
	}
	if _, ok, err = rs.BranchRuleOf(ctx, "r", "/", "none"); err != nil || ok {
		t.Fatalf("rule of a missing branch: ok=%v err=%v", ok, err)
	}
	if _, ok, err = rs.BranchRuleOf(ctx, "none", "/", "main"); err != nil || ok {
		t.Fatalf("rule under another repo: ok=%v err=%v", ok, err)
	}

	// --- a refused write leaves the stored rule alone ---
	for name, bad := range map[string]BranchRule{
		"relative anchor":                     {Repo: "r", Anchor: "lib", Branch: "main", DirectPush: RuleDeveloper},
		"empty segment":                       {Repo: "r", Anchor: "/lib//src", Branch: "main", DirectPush: RuleDeveloper},
		"trailing slash":                      {Repo: "r", Anchor: "/lib/", Branch: "main", DirectPush: RuleDeveloper},
		"unknown rank":                        {Repo: "r", Branch: "main", DirectPush: "viewer"},
		"unknown deletion":                    {Repo: "r", Branch: "main", Delete: "viewer"},
		"unknown level":                       {Repo: "r", Branch: "main", Level: "sacred"},
		"too many approvals":                  {Repo: "r", Branch: "main", DirectPush: RuleDeveloper, Approvals: 10},
		"level disagrees":                     {Repo: "r", Branch: "main", Level: RuleMergeRequestOnly, DirectPush: RuleOwner},
		"no approval behind the gate":         {Repo: "r", Branch: "main", DirectPush: RuleNone},
		"nobody pushes a directory":           {Repo: "r", Anchor: "/lib", Branch: "gate", DirectPush: RuleNone, Approvals: 2},
		"the gate's shorthand on a directory": {Repo: "r", Anchor: "/lib", Branch: "gate", Level: RuleMergeRequestOnly, Approvals: 2},
		"no branch":                           {Repo: "r", Branch: ""},
	} {
		if err := rs.PutBranchRule(ctx, bad); err == nil {
			t.Fatalf("%s: the store took %+v", name, bad)
		}
	}
	if after, _, _ := rs.BranchRuleOf(ctx, "r", "/", "main"); after != main {
		t.Fatalf("a refused write disturbed the stored rule: %+v", after)
	}
	if _, ok, _ := rs.BranchRuleOf(ctx, "r", "/lib", "gate"); ok {
		t.Fatal("a refused write left a rule on the directory timeline")
	}

	// --- delete by the whole key, idempotent ---
	if err := rs.DeleteBranchRule(ctx, "r", "/lib", "main"); err != nil {
		t.Fatalf("delete subtree rule: %v", err)
	}
	if err := rs.DeleteBranchRule(ctx, "r", "/lib", "main"); err != nil {
		t.Fatalf("delete subtree rule again: %v", err)
	}
	if _, ok, _ = rs.BranchRuleOf(ctx, "r", "/lib", "main"); ok {
		t.Fatal("the subtree rule survived its delete")
	}
	if _, ok, _ = rs.BranchRuleOf(ctx, "r", "", "main"); !ok {
		t.Fatal("deleting the subtree rule took the root's")
	}
	// Deleting under an anchor that has no rule touches nothing.
	if err := rs.DeleteBranchRule(ctx, "r", "/lib", "feat"); err != nil {
		t.Fatalf("delete a rule that is not there: %v", err)
	}
	if rules, err = rs.BranchRules(ctx, "r"); err != nil || len(rules) != 3 {
		t.Fatalf("rules after the deletes = %+v err=%v", rules, err)
	}

	// --- a rule from the one home of the defaults lands whole ---
	if err := rs.PutBranchRule(ctx, DefaultBranchRule("r", model.RootAnchor, "wip")); err != nil {
		t.Fatalf("put the default rule: %v", err)
	}
	want := BranchRule{Repo: "r", Anchor: "/", Branch: "wip", Level: RuleProtected,
		Approvals: 1, DirectPush: RuleOwner, Delete: RuleNone}
	if wip, ok, err := rs.BranchRuleOf(ctx, "r", "/", "wip"); err != nil || !ok || wip != want {
		t.Fatalf("the default rule read back = %+v ok=%v err=%v, want %+v", wip, ok, err, want)
	}
}

// TestDefaultBranchRuleIsTheDocumentsDefault pins the one home of a rule's
// defaults (docs/design/branch-protection.md §2, §9): a rule with nothing
// said is the design's four settings. The store does not second-guess a
// count — zero approvals is a setting, so a rule that leaves it out reads
// zero — which is why DefaultBranchRule carries the count and every writer
// starts from it.
func TestDefaultBranchRuleIsTheDocumentsDefault(t *testing.T) {
	rule := DefaultBranchRule("r", model.RootAnchor, "main")
	if rule.Approvals != DefaultRuleApprovals {
		t.Fatalf("default rule = %+v, want the count %d", rule, DefaultRuleApprovals)
	}
	filled := rule
	if err := filled.normalize(); err != nil {
		t.Fatalf("the default rule does not normalize: %v", err)
	}
	if want := (BranchRule{Repo: "r", Anchor: "/", Branch: "main", Level: RuleProtected,
		Approvals: 1, DirectPush: RuleOwner, Delete: RuleNone}); filled != want {
		t.Fatalf("default rule = %+v, want %+v", filled, want)
	}
	// Under a directory the same settings stand: §2's exception is about
	// direct_push none, which the default does not use.
	if err := DefaultBranchRule("r", "/lib", "main").Valid(); err != nil {
		t.Fatalf("the default rule under a directory: %v", err)
	}

	// The store fills what has no zero setting of its own and leaves the
	// count as written.
	bare := BranchRule{Repo: "r", Branch: "main"}
	if err := bare.normalize(); err != nil {
		t.Fatalf("the bare rule: %v", err)
	}
	if bare.Approvals != 0 || bare.DirectPush != RuleOwner || bare.Delete != RuleNone {
		t.Fatalf("the bare rule after the fill = %+v", bare)
	}
}

// TestBranchRuleUpgradeFromTwoLevels is T160's upgrade half: step 0017
// carries a database that still records the two levels to the four settings,
// and a replay — the ledger row lost, a boot that died between statements —
// lands the same rows without doubling any.
func TestBranchRuleUpgradeFromTwoLevels(t *testing.T) {
	for name, open := range metaOpeners() {
		m, done := open(t)
		s, ok := m.(*SQLMetaStore)
		if !ok {
			done()
			continue // the memory store has no shape to upgrade
		}
		t.Run(name, func(t *testing.T) {
			defer done()
			ctx := context.Background()
			rs := BranchRuleStore(s)
			exec := func(stmt string) {
				t.Helper()
				if _, err := s.db.Exec(stmt); err != nil {
					t.Fatalf("%s: %v", stmt, err)
				}
			}
			// The ledger forgets the step; the next open replays it against
			// whatever shape the table has.
			replay := func() {
				t.Helper()
				exec("DELETE FROM meta_migrations WHERE name = '0017-branch-rule-settings'")
				if err := s.applySchema(ctx); err != nil {
					t.Fatalf("re-apply the schema: %v", err)
				}
			}

			// --- the two-level shape, as a deployment before the redesign recorded it ---
			exec("DROP TABLE branch_rules")
			// The old DDL sized the key columns for the cluster backends; a
			// TEXT key would be over InnoDB's limit.
			key := "VARCHAR(190) NOT NULL, branch VARCHAR(400) NOT NULL"
			if s.d.name == "sqlite" {
				key = "TEXT NOT NULL, branch TEXT NOT NULL"
			}
			exec("CREATE TABLE branch_rules(repo " + key + "," +
				" level VARCHAR(24) NOT NULL, approvals INTEGER NOT NULL DEFAULT 1, PRIMARY KEY(repo, branch))")
			exec("INSERT INTO branch_rules(repo, branch, level, approvals) VALUES ('r', 'main', 'merge-request-only', 2)")
			exec("INSERT INTO branch_rules(repo, branch, level, approvals) VALUES ('r', 'release', 'protected', 0)")
			exec("INSERT INTO branch_rules(repo, branch, level, approvals) VALUES ('r2', 'main', 'sacred', 3)")

			replay()
			want := []BranchRule{
				{Repo: "r", Anchor: "/", Branch: "main", Level: RuleMergeRequestOnly, Approvals: 2, DirectPush: RuleNone, Delete: RuleNone},
				{Repo: "r", Anchor: "/", Branch: "release", Level: RuleProtected, Approvals: 1, DirectPush: RuleOwner, Delete: RuleNone},
			}
			rules, err := rs.BranchRules(ctx, "r")
			if err != nil || !slices.Equal(rules, want) {
				t.Fatalf("upgraded rules = %+v err=%v, want %+v", rules, err, want)
			}
			// A level the redesign does not know keeps the rule and takes
			// the four defaults.
			if rules, err = rs.BranchRules(ctx, "r2"); err != nil || len(rules) != 1 ||
				rules[0] != (BranchRule{Repo: "r2", Anchor: "/", Branch: "main", Level: RuleProtected, Approvals: 1, DirectPush: RuleOwner, Delete: RuleNone}) {
				t.Fatalf("unknown level = %+v err=%v", rules, err)
			}
			columns := schemaColumns(t, s)
			if slices.Contains(columns["branch_rules"], "level") {
				t.Fatalf("the level column survived: %v", columns["branch_rules"])
			}
			cols := columns["branch_rules"]
			slices.Sort(cols)
			if want := []string{"anchor", "approvals", "branch", "delete_rank", "direct_push", "force_push", "repo"}; !slices.Equal(cols, want) {
				t.Fatalf("branch_rules columns = %v, want %v", cols, want)
			}
			if _, staged := columns[branchRuleStage]; staged {
				t.Fatalf("the parking table %s survived the step", branchRuleStage)
			}

			// --- a replay on the settled shape changes nothing ---
			replay()
			if rules, err = rs.BranchRules(ctx, "r"); err != nil || !slices.Equal(rules, want) {
				t.Fatalf("rules after a settled replay = %+v err=%v", rules, err)
			}

			// --- a boot that died after the rows were parked and the table dropped ---
			exec("DROP TABLE branch_rules")
			exec("CREATE TABLE " + branchRuleStage + "(repo TEXT NOT NULL, branch TEXT NOT NULL, level TEXT NOT NULL, approvals INTEGER NOT NULL)")
			exec("INSERT INTO " + branchRuleStage + "(repo, branch, level, approvals) VALUES ('r', 'main', 'merge-request-only', 2)")
			exec("INSERT INTO " + branchRuleStage + "(repo, branch, level, approvals) VALUES ('r', 'release', 'protected', 0)")
			replay()
			if rules, err = rs.BranchRules(ctx, "r"); err != nil || !slices.Equal(rules, want) {
				t.Fatalf("rules restored from the parked rows = %+v err=%v", rules, err)
			}

			// --- a boot that died after the first row was copied back ---
			exec("DELETE FROM branch_rules WHERE branch = 'release'")
			exec("CREATE TABLE " + branchRuleStage + "(repo TEXT NOT NULL, branch TEXT NOT NULL, level TEXT NOT NULL, approvals INTEGER NOT NULL)")
			exec("INSERT INTO " + branchRuleStage + "(repo, branch, level, approvals) VALUES ('r', 'main', 'merge-request-only', 2)")
			exec("INSERT INTO " + branchRuleStage + "(repo, branch, level, approvals) VALUES ('r', 'release', 'protected', 0)")
			replay()
			if rules, err = rs.BranchRules(ctx, "r"); err != nil || !slices.Equal(rules, want) {
				t.Fatalf("rules after a half-copied replay = %+v err=%v", rules, err)
			}
			if columns = schemaColumns(t, s); slices.Contains(slices.Collect(maps.Keys(columns)), branchRuleStage) {
				t.Fatalf("the parking table %s survived the replay", branchRuleStage)
			}
		})
	}
}

// TestBranchRuleJSONIsTheContract pins the wire: the contract's BranchRule
// (api/proto/banyan/v1, docs/design/branch-protection.md §8) — the anchor
// and the four settings beside the derived label, in the struct's order.
func TestBranchRuleJSONIsTheContract(t *testing.T) {
	wire, err := json.Marshal(BranchRule{Repo: "r", Branch: "main", Level: RuleProtected, Approvals: 1,
		Anchor: "/lib", DirectPush: RuleDeveloper, Delete: RuleOwner, ForcePush: true})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"repo":"r","branch":"main","level":"protected","approvals":1,"anchor":"/lib","direct_push":"developer","delete":"owner","force_push":true}`
	if string(wire) != want {
		t.Fatalf("wire = %s, want %s", wire, want)
	}
	// The same shape reads back.
	var back BranchRule
	if err := json.Unmarshal(wire, &back); err != nil {
		t.Fatal(err)
	}
	if back.Anchor != "/lib" || back.DirectPush != RuleDeveloper || back.Delete != RuleOwner || !back.ForcePush {
		t.Fatalf("decoded = %+v", back)
	}
}
