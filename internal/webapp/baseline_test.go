package webapp

// The web tier's two install tracks cannot drift, as the metadata plane's
// (internal/meta/baseline_test.go): a fresh database shaped by the baseline
// snapshot must end up with the same tables, columns and indexes as one
// that replayed the full step history — down to the statements they were
// made by. Adding a step without folding it into webBaseline fails here
// first.
import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/banyan-vcs/banyan/internal/ddl"
	"github.com/banyan-vcs/banyan/internal/meta"
)

// openUnshaped opens a SQLite web database with no table in it yet.
func openUnshaped(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := sql.Open("sqlite", meta.SQLiteDSN(filepath.Join(t.TempDir(), "web.db")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	orm, err := meta.GormOpen("sqlite", db)
	require.NoError(t, err)
	return orm
}

// shape is what the database holds, table by table and index by index, as
// the statements that made them.
func shape(t *testing.T, orm *gorm.DB) []string {
	t.Helper()
	var out []string
	require.NoError(t, orm.Raw(
		"SELECT type || '|' || name || '|' || sql FROM sqlite_master WHERE name NOT LIKE 'sqlite_%' AND name != 'web_migrations' ORDER BY type, name",
	).Scan(&out).Error)
	return out
}

func TestBaselineEqualsIncremental(t *testing.T) {
	incremental := openUnshaped(t)
	require.NoError(t, ddl.New(incremental, "web_migrations").Run(webSteps)) // no baseline: the full history

	baseline := openUnshaped(t)
	require.NoError(t, ddl.New(baseline, "web_migrations").Baseline(webBaseline, "web_sessions").Run(webSteps))

	assert.Equal(t, shape(t, incremental), shape(t, baseline),
		"fresh installs on the two tracks must produce the same shape")
	var nInc, nBase int64
	require.NoError(t, incremental.Raw("SELECT COUNT(*) FROM web_migrations").Scan(&nInc).Error)
	require.NoError(t, baseline.Raw("SELECT COUNT(*) FROM web_migrations").Scan(&nBase).Error)
	assert.Equal(t, nInc, nBase, "both tracks stamp the full history")
}
