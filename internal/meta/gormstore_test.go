package meta

// The row models are pinned to the live schema (docs/storage/storage.md §2.3
// discipline): GORM's naming strategy is implicit convention — the registered
// trap is OID snake-casing to "o_id" — and AssertModelColumns turns a
// mismatch into an open-time test failure instead of a query-time surprise.
import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/banyan-vcs/banyan/internal/ddl"
)

func TestRowModelsMatchSchema(t *testing.T) {
	s, err := NewSQLiteMetaStore(filepath.Join(t.TempDir(), "models.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := ddl.AssertModelColumns(s.orm,
		repoRow{}, timelineRow{}, packRow{}, packNodeRow{}, objectRow{}, placementRow{},
		hookRow{}, repoBlobRow{}, repoPoolRow{}, renameFenceRow{}, tokenRow{}, subtreeRuleRow{},
		mergeRequestRow{}, mergeRequestApprovalRow{}, branchRuleRow{}, mergeRequestCommentRow{}, groupRow{}, repoGroupRow{}, groupMemberRow{}, repoMemberRow{},
		sshKeyRow{}, userRow{}, identityRow{}, outboxRow{},
	); err != nil {
		t.Fatal(err)
	}
}

// TestRepoKeyedTablesMatchTheSchema: RenameRepo moves and DeleteRepo drops
// the tables in repoKeyedTables, by name. A table with a repo column that
// is not in the list keeps its rows under a dead name — branch rules and
// merge requests did — so the schema is asked, on every SQL backend the
// matrix has, and not the row models.
func TestRepoKeyedTablesMatchTheSchema(t *testing.T) {
	for name, open := range metaOpeners() {
		m, done := open(t)
		s, ok := m.(*SQLMetaStore)
		if !ok {
			done()
			continue
		}
		t.Run(name, func(t *testing.T) {
			defer done()
			columns := schemaColumns(t, s)
			listed := map[string]bool{}
			for _, table := range repoKeyedTables {
				listed[table] = true
			}
			for table, cols := range columns {
				if slices.Contains(cols, "repo") && !listed[table] {
					t.Errorf("%s has a repo column and is not in repoKeyedTables: a rename leaves its rows under the old name", table)
				}
			}
			for table := range listed {
				if !slices.Contains(columns[table], "repo") {
					t.Errorf("repoKeyedTables lists %s: no such table with a repo column", table)
				}
			}
		})
	}
}

// schemaColumns lists the live schema's tables with the columns each
// carries.
func schemaColumns(t *testing.T, s *SQLMetaStore) map[string][]string {
	t.Helper()
	names := func(stmt string, args ...any) []string {
		t.Helper()
		rows, err := s.db.Query(stmt, args...)
		if err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				t.Fatalf("scan %s: %v", stmt, err)
			}
			out = append(out, name)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("read %s: %v", stmt, err)
		}
		return out
	}
	var tables, columns string
	switch s.orm.Dialector.Name() {
	case "sqlite":
		tables = "SELECT name FROM sqlite_master WHERE type = 'table'"
	case "mysql":
		tables = "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_TYPE = 'BASE TABLE'"
		columns = "SELECT COLUMN_NAME FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ?"
	default: // postgres — on the raw connection, without GORM's rebinding
		tables = "SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'"
		columns = "SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = $1"
	}
	out := map[string][]string{}
	for _, table := range names(tables) {
		if columns == "" { // sqlite: the pragma takes the table inline
			out[table] = names("SELECT name FROM pragma_table_info('" + table + "')")
			continue
		}
		out[table] = names(columns, table)
	}
	return out
}
