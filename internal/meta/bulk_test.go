package meta

// The bulk reads answer what the per-repository reads answer (T214), on
// every backend: MemberRanks is MemberRank for a list, RootSubtreeRules is
// the "/" row of SubtreeRules. A listing asks them once where it would
// otherwise ask the per-repository form for every row.
import (
	"context"
	"testing"

	"github.com/banyan-vcs/banyan/internal/model"
)

func TestBulkReadsMatchThePerRepositoryReads(t *testing.T) {
	for name, open := range metaOpeners() {
		t.Run(name, func(t *testing.T) {
			store, done := open(t)
			defer done()
			ctx := context.Background()
			ms, ok := store.(MemberStore)
			if !ok {
				t.Fatalf("backend %s does not implement MemberStore", name)
			}
			gs := store.(GroupStore)
			rs := store.(SubtreeRuleStore)
			batch, ok := ms.(MemberRankBatch)
			if !ok {
				t.Fatalf("backend %s does not implement MemberRankBatch", name)
			}
			roots, ok := rs.(SubtreeRootRules)
			if !ok {
				t.Fatalf("backend %s does not implement SubtreeRootRules", name)
			}

			// The world: a group with members and one without; repositories
			// governed directly, through the group, both ways and not at all;
			// a rule at the root, one deeper down, and one on a labeled repo.
			repos := []string{"labeled", "direct", "both", "plain", "ruled", "ruled-labeled", "gone"}
			for _, repo := range repos {
				if err := store.CreateRepo(ctx, repo, model.SHA1); err != nil {
					t.Fatalf("create %s: %v", repo, err)
				}
			}
			for _, group := range []string{"eng", "empty"} {
				if err := gs.CreateGroup(ctx, GroupInfo{Name: group, CreatedBy: "alice", CreatedAt: 1}); err != nil {
					t.Fatalf("create group %s: %v", group, err)
				}
			}
			for repo, group := range map[string]string{"labeled": "eng", "both": "eng", "ruled-labeled": "empty", "gone": "eng"} {
				if err := gs.SetRepoGroup(ctx, repo, group); err != nil {
					t.Fatalf("label %s: %v", repo, err)
				}
			}
			if err := ms.SetGroupMember(ctx, "eng", Member{User: "alice", Rank: RankOwner, AddedBy: "admin", AddedAt: 1}); err != nil {
				t.Fatalf("group member: %v", err)
			}
			if err := ms.SetGroupMember(ctx, "eng", Member{User: "bob", Rank: RankViewer, AddedBy: "admin", AddedAt: 1}); err != nil {
				t.Fatalf("group member: %v", err)
			}
			if err := ms.SetRepoMember(ctx, "direct", Member{User: "carol", Rank: RankDeveloper, AddedBy: "admin", AddedAt: 1}); err != nil {
				t.Fatalf("repo member: %v", err)
			}
			if err := ms.SetRepoMember(ctx, "both", Member{User: "bob", Rank: RankOwner, AddedBy: "admin", AddedAt: 1}); err != nil {
				t.Fatalf("repo member: %v", err)
			}
			for repo, rule := range map[string]SubtreeRule{
				"ruled":         {Path: "/", Users: []string{"alice"}},
				"both":          {Path: "/lib", Users: []string{"bob"}},
				"ruled-labeled": {Path: "/", Users: []string{"carol", "dana"}},
			} {
				if err := rs.SetSubtreeRule(ctx, repo, rule); err != nil {
					t.Fatalf("rule on %s: %v", repo, err)
				}
			}
			// "gone" loses its label again: a label that went away governs nothing.
			if err := gs.SetRepoGroup(ctx, "gone", ""); err != nil {
				t.Fatalf("unlabel gone: %v", err)
			}
			asked := append([]string(nil), repos...)
			asked = append(asked, "nowhere", "direct", "ruled") // asked twice, and a name that is no repository

			for _, user := range []string{"alice", "bob", "carol", "dana"} {
				ranks, err := batch.MemberRanks(ctx, user, asked)
				if err != nil {
					t.Fatalf("MemberRanks(%s): %v", user, err)
				}
				for _, repo := range asked {
					rank, governed, err := ms.MemberRank(ctx, user, repo)
					if err != nil {
						t.Fatalf("MemberRank(%s, %s): %v", user, repo, err)
					}
					if got, in := ranks[repo]; governed != in || rank != got {
						t.Fatalf("%s on %s: MemberRanks says %q governed=%v, MemberRank says %q governed=%v", user, repo, got, in, rank, governed)
					}
				}
			}

			gotRoots, err := roots.RootSubtreeRules(ctx, asked)
			if err != nil {
				t.Fatalf("RootSubtreeRules: %v", err)
			}
			for _, repo := range asked {
				rules, err := rs.SubtreeRules(ctx, repo)
				if err != nil {
					t.Fatalf("SubtreeRules(%s): %v", repo, err)
				}
				var want []string
				for _, rule := range rules {
					if rule.Path == "/" {
						want = rule.Users
					}
				}
				gotRule, ruled := gotRoots[repo]
				if ruled != (want != nil) || (ruled && gotRule.Path != "/") {
					t.Fatalf("%s: RootSubtreeRules says ruled=%v %+v, SubtreeRules lists %v", repo, ruled, gotRule, rules)
				}
				if len(gotRule.Users) != len(want) {
					t.Fatalf("%s: root rule users %v, want %v", repo, gotRule.Users, want)
				}
				for i := range want {
					if gotRule.Users[i] != want[i] {
						t.Fatalf("%s: root rule users %v, want %v", repo, gotRule.Users, want)
					}
				}
			}
		})
	}
}
