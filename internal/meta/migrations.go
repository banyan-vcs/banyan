package meta

// The metadata plane's ordered migrations on the shared ddl.Runner
// (docs/storage/storage.md §2.4): every step replays cleanly — IF NOT
// EXISTS tables, existence-guarded ALTERs, probe-guarded indexes — so a
// database predating the ledger replays history as no-ops and lands on the
// new tail without baseline stamping. Fresh databases get the LATEST shape
// from step 0001; the guarded steps behind it are the historical column
// additions, kept verbatim. Append-only: never edit a shipped step.

import (
	"strconv"

	"github.com/banyan-vcs/banyan/internal/ddl"
)

// metaTablesUp is step 0001 (and the table half of the baseline snapshot).
func metaTablesUp(q ddl.Q) error {
	for _, stmt := range tableDDL(q.Dialect()) {
		if err := q.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// metaIndexesUp is step 0006 (and the index half of the baseline snapshot).
func metaIndexesUp(q ddl.Q) error {
	if err := q.EnsureIndex("idx_objects_pack",
		"CREATE INDEX idx_objects_pack ON objects(repo, pack_oid)"); err != nil {
		return err
	}
	// DeletePoolRecords / the pool side of DeleteRepo delete by pool.
	if err := q.EnsureIndex("idx_repo_pools_pool",
		"CREATE INDEX idx_repo_pools_pool ON repo_pools(pool)"); err != nil {
		return err
	}
	// ListTokens(user) filters owner and sorts by created_at.
	if err := q.EnsureIndex("idx_tokens_owner",
		"CREATE INDEX idx_tokens_owner ON tokens(owner, created_at)"); err != nil {
		return err
	}
	// ListMergeRequests(repo, state) filters and orders by IID.
	if err := q.EnsureIndex("idx_merge_requests_state",
		"CREATE INDEX idx_merge_requests_state ON merge_requests(repo, state, iid)"); err != nil {
		return err
	}
	// Step 0022's lookups and step 0023's due scan: the steps' own closures,
	// so the two tracks cannot drift.
	if err := identitiesIndexes(q); err != nil {
		return err
	}
	return notifyOutboxIndex(q)
}

// identitiesIndexes are the identities table's lookups — by account, and by
// the app's address — and the one binding per account per provider: the
// unique index is the rule when two requests pass the service's checks at
// once. Step 0022 and the baseline both run them.
func identitiesIndexes(q ddl.Q) error {
	if err := q.EnsureIndex("idx_identities_user",
		"CREATE INDEX idx_identities_user ON identities(username)"); err != nil {
		return err
	}
	if err := q.EnsureIndex("idx_identities_open",
		"CREATE INDEX idx_identities_open ON identities(provider, open_id)"); err != nil {
		return err
	}
	return q.EnsureIndex("idx_identities_account",
		"CREATE UNIQUE INDEX idx_identities_account ON identities(provider, username)")
}

// notifyOutboxIndex is the index the worker's due scan reads. Step 0023 and
// the baseline both run it.
func notifyOutboxIndex(q ddl.Q) error {
	return q.EnsureIndex("idx_notify_outbox_due",
		"CREATE INDEX idx_notify_outbox_due ON notify_outbox(status, next_attempt)")
}

// metaBaseline is the authoritative full shape for FRESH databases — tables
// AND indexes, stamped with the whole history, never replayed. It shares
// the step closures so the two tracks cannot drift (pinned by
// TestBaselineEqualsIncremental).
func metaBaseline(q ddl.Q) error {
	if err := metaTablesUp(q); err != nil {
		return err
	}
	return metaIndexesUp(q)
}

// metaSteps is the migration history (ledger: meta_migrations).
var metaSteps = []ddl.Step{
	{Name: "0001-tables", Up: metaTablesUp},
	// The historical column additions (formerly migrateColumn calls): fresh
	// databases already carry these in 0001's shape; the guards make replay
	// a no-op for them and a real ALTER for pre-existing deployments.
	{Name: "0002-repos-storage-id", Up: func(q ddl.Q) error {
		if err := addColumn(q, "repos", "storage_id", varchar(q, 64)); err != nil {
			return err
		}
		if q.Dialect() != "sqlite" {
			return nil // the MVCC backends never shipped without the column
		}
		// Backfill the hashed-addressing identity for rows predating it.
		names, err := q.Names("SELECT name FROM repos WHERE storage_id=''")
		if err != nil {
			return err
		}
		for _, n := range names {
			if err := q.Exec("UPDATE repos SET storage_id=? WHERE name=?", NewStorageID(), n); err != nil {
				return err
			}
		}
		return nil
	}},
	{Name: "0003-repos-force-push", Up: func(q ddl.Q) error {
		return addColumn(q, "repos", "force_push", "INTEGER NOT NULL DEFAULT 0")
	}},
	{Name: "0004-fence-done", Up: func(q ddl.Q) error {
		return addColumn(q, "rename_fence", "done", "INTEGER NOT NULL DEFAULT 0")
	}},
	{Name: "0005-repos-parent", Up: func(q ddl.Q) error {
		// The hierarchy link (docs/design/data-model.md §14). MySQL can't DEFAULT a TEXT
		// column, so the ALTER spells a VARCHAR like the schema.
		return addColumn(q, "repos", "parent", varchar(q, 190))
	}},
	// Query-driven indexes (see docs/storage/storage.md §2.4 for the
	// rationale, including the deliberately un-indexed small tables).
	{Name: "0006-indexes", Up: metaIndexesUp},
	// The merge-request tables (docs/design/merge-requests.md). Fresh
	// databases already carry them in 0001's living tableDDL; this step
	// lands them on pre-merge request deployments (IF NOT EXISTS makes replay a no-op).
	{Name: "0007-mr-tables", Up: mergeRequestTablesUp},
	// The group tables (docs/design/data-model.md §15) — same baseline/
	// incremental split as the merge request tables.
	{Name: "0008-group-tables", Up: groupTablesUp},
	// The repository display one-liner (the list page shows it truncated).
	{Name: "0009-repos-description", Up: func(q ddl.Q) error {
		if q.Dialect() == "mysql" {
			return addColumn(q, "repos", "description", "VARCHAR(500) NOT NULL DEFAULT ''")
		}
		return addColumn(q, "repos", "description", "TEXT NOT NULL DEFAULT ''")
	}},
	// The member tables (docs/design/data-model.md §16) — same baseline/
	// incremental split as the group tables.
	{Name: "0010-member-tables", Up: memberTablesUp},
	// The user SSH key table (docs/design/data-model.md §17) — the
	// console-managed key table behind the git-over-SSH transport.
	{Name: "0011-ssh-keys", Up: sshKeysUp},
	// The account table (docs/design/data-model.md §18) — server-managed
	// users with bcrypt hashes: first-boot administrator, password
	// self-service.
	{Name: "0012-users", Up: usersUp},
	// The must-change flag an administrator's password reset raises; the
	// user's own password change clears it.
	{Name: "0013-users-must-change", Up: usersMustChangeUp},
	// The merge request discussion ledger (docs/design/merge-requests.md §review):
	// comments, replies, review submissions — same baseline/incremental
	// split as the merge request tables.
	{Name: "0014-mr-comments", Up: mergeRequestCommentsUp},
	// The account avatar: a data: or https: URL; empty = the name-initial
	// default the console renders. MySQL sizes a VARCHAR (TEXT cannot
	// DEFAULT there), the others take TEXT.
	{Name: "0015-users-avatar", Up: func(q ddl.Q) error {
		if q.Dialect() == "mysql" {
			return addColumn(q, "users", "avatar_url", "VARCHAR(4000) NOT NULL DEFAULT ''")
		}
		return addColumn(q, "users", "avatar_url", "TEXT NOT NULL DEFAULT ''")
	}},
	// The abbreviation cleanup: the discussion and approval tables spell
	// "merge request" out (mr_comments → merge_request_comments,
	// mr_approvals → merge_request_approvals) and the branch-rule level
	// value follows (mr-only → merge-request-only). Fresh databases never
	// see the old names — 0001's living DDL creates the new ones — so the
	// guards no-op there; a database that recorded the old names (the steps
	// above keep their historical ledger names for replay) moves them here.
	{Name: "0016-merge-request-table-names", Up: func(q ddl.Q) error {
		for _, rename := range [][2]string{
			{"mr_comments", "merge_request_comments"},
			{"mr_approvals", "merge_request_approvals"},
		} {
			old, want := rename[0], rename[1]
			hasOld, err := q.HasTable(old)
			if err != nil {
				return err
			}
			hasNew, err := q.HasTable(want)
			if err != nil {
				return err
			}
			if hasOld && !hasNew {
				if err := q.Exec("ALTER TABLE " + old + " RENAME TO " + want); err != nil {
					return err
				}
			}
		}
		// The level value grew past shortCol's width — bring older schemas
		// along (idempotent: re-stating the same width is a no-op alter).
		// Step 0017 drops the level column, so the cleanup only runs where
		// the column still is: a fresh database replaying history without
		// its ledger already carries the settings.
		hasLevel, err := q.HasColumn("branch_rules", "level")
		if err != nil {
			return err
		}
		if !hasLevel {
			return nil
		}
		switch q.Dialect() {
		case "mysql":
			if err := q.Exec("ALTER TABLE branch_rules MODIFY level VARCHAR(24) NOT NULL"); err != nil {
				return err
			}
		case "postgres":
			if err := q.Exec("ALTER TABLE branch_rules ALTER COLUMN level TYPE VARCHAR(24)"); err != nil {
				return err
			}
		}
		return q.Exec("UPDATE branch_rules SET level='merge-request-only' WHERE level='mr-only'")
	}},
	// The branch protection redesign (docs/design/branch-protection.md §9):
	// the rule's key gains the anchor and the two-level column becomes
	// three settings. Fresh databases carry the shape from 0001's living
	// DDL; this step lands it on databases that recorded the two levels.
	{Name: "0017-branch-rule-settings", Up: branchRuleSettingsUp},
	// The repository owner (docs/design/branch-protection.md §6): who
	// created the repository, the one who may protect it. Repositories
	// that predate the column keep an empty owner — the administrator
	// manages their rules, exactly as before.
	{Name: "0018-repos-owner", Up: func(q ddl.Q) error {
		return addColumn(q, "repos", "owner", varchar(q, 190))
	}},
	// The block group (docs/storage/distribution.md §4.2): a stored pack
	// names the larger pack it was cut from and its place in it. Fresh
	// databases carry the columns from 0001's living DDL.
	{Name: "0019-pack-groups", Up: packGroupsUp},
	// What a chunk copied in from its pack's other chunks
	// (docs/storage/distribution.md §4.2 step 3): a clone that splices the
	// group back together skips the copies by it.
	{Name: "0020-pack-copies", Up: packCopiesUp},
	// A merge request's directory (docs/design/subtree-parity.md §4): the
	// anchor both its branches are read at. Fresh databases carry the column
	// from 0001's living DDL; rows predating it take the default, the root.
	{Name: "0021-merge-request-anchor", Up: mergeRequestAnchorUp},
	// The external identities and the notification outbox
	// (docs/design/data-model.md §19, §20). Fresh databases carry both from
	// 0001's living DDL; the steps create them for deployments that predate
	// them, with the same index guards the baseline track runs.
	{Name: "0022-identities", Up: identitiesUp},
	{Name: "0023-notification-outbox", Up: notifyOutboxUp},
}

// identitiesUp is step 0022: the identities table, its two lookup indexes
// and the one that keeps an account to one binding per provider.
func identitiesUp(q ddl.Q) error {
	for _, stmt := range identitiesDDL(q.Dialect()) {
		if err := q.Exec(stmt); err != nil {
			return err
		}
	}
	return identitiesIndexes(q)
}

// notifyOutboxUp is step 0023: the outbox table and the index the worker's
// due scan reads.
func notifyOutboxUp(q ddl.Q) error {
	for _, stmt := range notifyOutboxDDL(q.Dialect()) {
		if err := q.Exec(stmt); err != nil {
			return err
		}
	}
	return notifyOutboxIndex(q)
}

// mergeRequestAnchorUp is step 0021: merge_requests.anchor, defaulting to the
// root repository — the default is what backfills the rows already there.
func mergeRequestAnchorUp(q ddl.Q) error {
	return addColumn(q, "merge_requests", "anchor", anchorCol(q.Dialect())+" NOT NULL DEFAULT '/'")
}

// packCopiesUp is step 0020: the copy record of a chunk, on the packs row.
// A pack stored whole has none.
func packCopiesUp(q ddl.Q) error {
	typ := "BLOB"
	switch q.Dialect() {
	case "mysql":
		typ = "LONGBLOB"
	case "postgres":
		typ = "BYTEA"
	}
	return addColumn(q, "packs", "copies", typ)
}

// packGroupsUp is step 0019: the two group columns on packs. A pack that
// was never cut keeps the empty group.
func packGroupsUp(q ddl.Q) error {
	if err := addColumn(q, "packs", "group_oid", varchar(q, 64)); err != nil {
		return err
	}
	return addColumn(q, "packs", "group_seq", "INTEGER NOT NULL DEFAULT 0")
}

// branchRuleStage is where step 0017 parks the two-level rows while the
// table is rebuilt; it exists only inside the step.
const branchRuleStage = "branch_rules_0017"

// branchRuleSettingsUp is step 0017: the rule's key gains the anchor and
// the two-level column becomes three settings. SQLite cannot drop a
// primary-key column in place and PostgreSQL keeps the old primary key's
// index name after a rename, so every dialect takes one route: park the
// rows, drop the table, create the living shape, copy the rows back with
// the backfill. Each statement stands behind a probe, because a MySQL boot
// that dies mid-step (its DDL commits on its own) replays the step against
// whatever state it left.
//
// The backfill keeps what the old levels meant: merge-request-only becomes
// "nobody pushes, nobody deletes, no force push" with the approval count it
// had, and protected — or any value the redesign does not know — becomes
// the four defaults.
func branchRuleSettingsUp(q ddl.Q) error {
	hasTable, err := q.HasTable("branch_rules")
	if err != nil {
		return err
	}
	hasAnchor, err := q.HasColumn("branch_rules", "anchor")
	if err != nil {
		return err
	}
	if hasTable && !hasAnchor {
		if err := q.Exec("CREATE TABLE IF NOT EXISTS " + branchRuleStage +
			" AS SELECT repo, branch, level, approvals FROM branch_rules"); err != nil {
			return err
		}
		if err := q.Exec("DROP TABLE branch_rules"); err != nil {
			return err
		}
	}
	for _, stmt := range branchRulesDDL(q.Dialect()) {
		if err := q.Exec(stmt); err != nil {
			return err
		}
	}
	staged, err := q.HasTable(branchRuleStage)
	if err != nil || !staged {
		return err
	}
	// NOT EXISTS keeps a replay from doubling rows the last attempt already
	// copied.
	if err := q.Exec(`INSERT INTO branch_rules (repo, anchor, branch, direct_push, delete_rank, force_push, approvals)
SELECT s.repo, '/', s.branch,
       CASE WHEN s.level = 'merge-request-only' THEN 'none' ELSE 'owner' END,
       'none', 0,
       CASE WHEN s.level = 'merge-request-only' THEN s.approvals ELSE ` + strconv.Itoa(DefaultRuleApprovals) + ` END
FROM ` + branchRuleStage + ` s
WHERE NOT EXISTS (SELECT 1 FROM branch_rules n WHERE n.repo = s.repo AND n.anchor = '/' AND n.branch = s.branch)`); err != nil {
		return err
	}
	return q.Exec("DROP TABLE " + branchRuleStage)
}

// usersMustChangeUp is step 0013: the users.must_change_password column.
func usersMustChangeUp(q ddl.Q) error {
	return addColumn(q, "users", "must_change_password", "INTEGER NOT NULL DEFAULT 0")
}

// memberTablesUp is step 0010: the group and repository member tables.
func memberTablesUp(q ddl.Q) error {
	for _, stmt := range membersDDL(q.Dialect()) {
		if err := q.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// sshKeysUp is step 0011: the ssh_keys table.
func sshKeysUp(q ddl.Q) error {
	for _, stmt := range sshKeysDDL(q.Dialect()) {
		if err := q.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// usersUp is step 0012: the users table.
func usersUp(q ddl.Q) error {
	for _, stmt := range usersDDL(q.Dialect()) {
		if err := q.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// groupTablesUp is step 0008: the groups and repo_groups tables.
func groupTablesUp(q ddl.Q) error {
	for _, stmt := range groupsDDL(q.Dialect()) {
		if err := q.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// mergeRequestCommentsUp is step 0014: the discussion ledger table.
func mergeRequestCommentsUp(q ddl.Q) error {
	for _, stmt := range mergeRequestCommentsDDL(q.Dialect()) {
		if err := q.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// mergeRequestTablesUp is step 0007: the three merge request tables plus the ListMergeRequests index
// (existence-guarded — metaIndexesUp carries the same index for the
// baseline track, pinned equal by TestBaselineEqualsIncremental).
func mergeRequestTablesUp(q ddl.Q) error {
	for _, stmt := range mergeRequestsDDL(q.Dialect()) {
		if err := q.Exec(stmt); err != nil {
			return err
		}
	}
	return q.EnsureIndex("idx_merge_requests_state",
		"CREATE INDEX idx_merge_requests_state ON merge_requests(repo, state, iid)")
}

// addColumn is the guarded ALTER every column step is written against.
func addColumn(q ddl.Q, table, column, colType string) error {
	ok, err := q.HasColumn(table, column)
	if err != nil {
		return err
	}
	if ok {
		return nil
	}
	return q.Exec("ALTER TABLE " + table + " ADD COLUMN " + column + " " + colType)
}

// varchar spells a defaulted string column per dialect (MySQL cannot
// DEFAULT a TEXT column; the others take TEXT).
func varchar(q ddl.Q, size int) string {
	if q.Dialect() == "mysql" {
		return "VARCHAR(" + strconv.Itoa(size) + ") NOT NULL DEFAULT ''"
	}
	return "TEXT NOT NULL DEFAULT ''"
}

// tableDDL answers the dialect's full CURRENT table set — tables only;
// indexes live in the index step so every dialect gets the same
// existence-guarded treatment (MySQL has no CREATE INDEX IF NOT EXISTS).
func tableDDL(dialect string) []string {
	var base []string
	switch dialect {
	case "mysql":
		base = ddlMySQL()
	case "postgres":
		base = ddlPostgres()
	default:
		base = ddlSQLite()
	}
	return append(append(append(append(append(append(append(append(append(append(base, tokensDDL(dialect), subtreeRulesDDL(dialect)), mergeRequestsDDL(dialect)...), branchRulesDDL(dialect)...), mergeRequestCommentsDDL(dialect)...), groupsDDL(dialect)...), membersDDL(dialect)...), sshKeysDDL(dialect)...), usersDDL(dialect)...), identitiesDDL(dialect)...), notifyOutboxDDL(dialect)...)
}
