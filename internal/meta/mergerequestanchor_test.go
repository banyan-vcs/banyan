package meta

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Step 0021 (docs/design/subtree-parity.md §4): merge_requests.anchor. On
// every SQL backend the matrix has, a table from before the column is
// upgraded by the step, and the rows already there read as the root's — the
// default is the backfill. A record opened at a directory keeps its anchor.
func TestMergeRequestAnchorUpgrade(t *testing.T) {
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
			rs := MergeRequestStore(s)
			exec := func(stmt string) {
				t.Helper()
				if _, err := s.db.Exec(stmt); err != nil {
					t.Fatalf("%s: %v", stmt, err)
				}
			}
			// The ledger forgets the step; the next apply replays it against
			// whatever shape the table has.
			replay := func() {
				t.Helper()
				exec("DELETE FROM meta_migrations WHERE name = '0021-merge-request-anchor'")
				if err := s.applySchema(ctx); err != nil {
					t.Fatalf("re-apply the schema: %v", err)
				}
			}

			// The shape before the column: today's DDL without the anchor
			// line, which is where the step put it.
			var old []string
			for _, stmt := range mergeRequestsDDL(s.d.name) {
				var lines []string
				for _, line := range strings.Split(stmt, "\n") {
					if !strings.HasPrefix(line, "anchor") {
						lines = append(lines, line)
					}
				}
				old = append(old, strings.Join(lines, "\n"))
			}
			exec("DROP TABLE merge_requests")
			for _, stmt := range old {
				exec(stmt)
			}
			exec("INSERT INTO merge_requests(repo, iid, title, description, source, target, state, author, created_at, updated_at)" +
				" VALUES ('r', 1, 'before the column', '', 'feat', 'main', 'merged', 'alice', 1, 2)")

			replay()
			mr, err := rs.MergeRequestByIID(ctx, "r", 1)
			if err != nil || mr.Anchor != "/" {
				t.Fatalf("upgraded record = %+v err=%v, want the root's anchor", mr, err)
			}
			// A record opened at a directory keeps its anchor through the
			// same column.
			at, err := rs.CreateMergeRequest(ctx, MergeRequestInfo{
				Repo: "r", Title: "in lib", Source: "feat", Target: "main", Anchor: "/lib",
				State: MergeRequestStateOpen, Author: "bob", CreatedAt: 3, UpdatedAt: 3,
			})
			require.NoError(t, err)
			back, err := rs.MergeRequestByIID(ctx, "r", at.IID)
			require.NoError(t, err)
			require.Equal(t, "/lib", back.Anchor)
			// An empty anchor is the root's, as a caller from before the
			// column would leave it.
			root, err := rs.CreateMergeRequest(ctx, MergeRequestInfo{
				Repo: "r", Title: "root", Source: "feat", Target: "main",
				State: MergeRequestStateOpen, Author: "bob", CreatedAt: 4, UpdatedAt: 4,
			})
			require.NoError(t, err)
			require.Equal(t, "/", root.Anchor)
		})
	}
}
