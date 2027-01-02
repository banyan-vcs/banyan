package meta

// The meta schema, spelled per dialect (docs/storage/storage.md §2.3):
// the baseline tables the store opens with, the tables the migration
// steps add after it (migrations.go calls the *DDL functions), and the
// sized string columns the three backends disagree on.

import "strconv"

const sqlChunk = 500 // rows per batched statement (safe under every driver's param limit)

type sqlDialect struct {
	name    string
	driver  string
	rowLock string // appended to locking reads on the MVCC backends (" FOR UPDATE")
}

var (
	sqliteDialect = sqlDialect{
		name:   "sqlite",
		driver: "sqlite",
	}
	mysqlDialect = sqlDialect{
		name:    "mysql",
		driver:  "mysql",
		rowLock: " FOR UPDATE",
	}
	postgresDialect = sqlDialect{
		name:    "postgres",
		driver:  "pgx",
		rowLock: " FOR UPDATE",
	}
)

// sqlSchema is the portable core; the dialect DDL builders below add types
// and options. Column set MUST stay identical across backends — the store
// code and the conformance suite treat them as one schema.
//
// MySQL notes: InnoDB index keys are byte-limited (3072 with utf8mb4), so
// indexed text columns get explicit VARCHAR sizes instead of TEXT; rows that
// exceed them fail at insert (strict mode) — repo names, anchors and ref
// names are admin/client-visible strings, not arbitrary blobs. Column names
// must dodge MySQL reserved words (why repo_blobs says blob_key, not key).

func ddlSQLite() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS repos(
	name           TEXT PRIMARY KEY,
	algo           INTEGER NOT NULL,
	default_branch TEXT NOT NULL,
	storage_id     TEXT NOT NULL DEFAULT '',
	force_push     INTEGER NOT NULL DEFAULT 0,
	parent         TEXT NOT NULL DEFAULT '',
	description    TEXT NOT NULL DEFAULT '',
	owner          TEXT NOT NULL DEFAULT ''
)`,
		`CREATE TABLE IF NOT EXISTS timelines(
	repo   TEXT NOT NULL,
	anchor TEXT NOT NULL,
	name   TEXT NOT NULL,
	head   TEXT NOT NULL,
	base   TEXT NOT NULL DEFAULT '',
	PRIMARY KEY(repo, anchor, name)
)`,
		`CREATE TABLE IF NOT EXISTS packs(
	repo      TEXT NOT NULL,
	pack_oid  TEXT NOT NULL,
	group_oid TEXT NOT NULL DEFAULT '',
	group_seq INTEGER NOT NULL DEFAULT 0,
	copies    BLOB,
	PRIMARY KEY(repo, pack_oid)
)`,
		`CREATE TABLE IF NOT EXISTS pack_nodes(
	repo     TEXT NOT NULL,
	pack_oid TEXT NOT NULL,
	node_id  TEXT NOT NULL,
	PRIMARY KEY(repo, pack_oid, node_id)
)`,
		`CREATE TABLE IF NOT EXISTS objects(
	repo   TEXT NOT NULL,
	oid    TEXT NOT NULL,
	pack_oid TEXT NOT NULL,
	node_id  TEXT NOT NULL,
	offset   INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(repo, oid)
	) WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS placement(
	repo     TEXT PRIMARY KEY,
	replicas INTEGER NOT NULL DEFAULT 0
)`,
		`CREATE TABLE IF NOT EXISTS hooks(
	repo       TEXT NOT NULL,
	id         TEXT NOT NULL,
	dir        TEXT NOT NULL DEFAULT '',
	events     TEXT NOT NULL,
	url        TEXT NOT NULL,
	secret     TEXT NOT NULL DEFAULT '',
	timeout_ms INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(repo, id)
) WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS repo_blobs(
	repo TEXT NOT NULL,
	blob_key TEXT NOT NULL,
	data BLOB NOT NULL,
	PRIMARY KEY(repo, blob_key)
) WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS repo_pools(
	member   TEXT NOT NULL PRIMARY KEY,
	pool     TEXT NOT NULL,
	upstream INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS rename_fence(
	frm TEXT NOT NULL PRIMARY KEY,
	dst TEXT NOT NULL,
	done INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID`,
	}
}

func ddlMySQL() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS repos(
	name           VARCHAR(190) NOT NULL PRIMARY KEY,
	algo           INTEGER NOT NULL,
	default_branch VARCHAR(120) NOT NULL,
	storage_id     VARCHAR(64) NOT NULL DEFAULT '',
	force_push     INTEGER NOT NULL DEFAULT 0,
	parent         VARCHAR(190) NOT NULL DEFAULT '',
	description    VARCHAR(500) NOT NULL DEFAULT '',
	owner          VARCHAR(190) NOT NULL DEFAULT ''
)`,
		`CREATE TABLE IF NOT EXISTS timelines(
	repo   VARCHAR(190) NOT NULL,
	anchor VARCHAR(400) NOT NULL,
	name   VARCHAR(120) NOT NULL,
	head   VARCHAR(64) NOT NULL,
	base   VARCHAR(64) NOT NULL DEFAULT '',
	PRIMARY KEY(repo, anchor, name)
)`,
		`CREATE TABLE IF NOT EXISTS packs(
	repo      VARCHAR(190) NOT NULL,
	pack_oid  VARCHAR(64) NOT NULL,
	group_oid VARCHAR(64) NOT NULL DEFAULT '',
	group_seq INTEGER NOT NULL DEFAULT 0,
	copies    LONGBLOB,
	PRIMARY KEY(repo, pack_oid)
)`,
		`CREATE TABLE IF NOT EXISTS pack_nodes(
	repo     VARCHAR(190) NOT NULL,
	pack_oid VARCHAR(64) NOT NULL,
	node_id  VARCHAR(64) NOT NULL,
	PRIMARY KEY(repo, pack_oid, node_id)
)`,
		`CREATE TABLE IF NOT EXISTS objects(
	repo     VARCHAR(190) NOT NULL,
	oid      VARCHAR(64) NOT NULL,
	pack_oid VARCHAR(64) NOT NULL,
	node_id  VARCHAR(64) NOT NULL,
	offset   INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(repo, oid)
)`,
		`CREATE TABLE IF NOT EXISTS placement(
	repo     VARCHAR(190) NOT NULL PRIMARY KEY,
	replicas INTEGER NOT NULL DEFAULT 0
)`,
		`CREATE TABLE IF NOT EXISTS hooks(
	repo       VARCHAR(190) NOT NULL,
	id         VARCHAR(120) NOT NULL,
	dir        VARCHAR(400) NOT NULL DEFAULT '',
	events     VARCHAR(255) NOT NULL,
	url        VARCHAR(512) NOT NULL,
	secret     VARCHAR(512) NOT NULL DEFAULT '',
	timeout_ms INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(repo, id)
)`,
		`CREATE TABLE IF NOT EXISTS repo_blobs(
	repo VARCHAR(190) NOT NULL,
	blob_key VARCHAR(120) NOT NULL,
	data LONGBLOB NOT NULL,
	PRIMARY KEY(repo, blob_key)
)`,
		`CREATE TABLE IF NOT EXISTS repo_pools(
	member   VARCHAR(190) NOT NULL PRIMARY KEY,
	pool     VARCHAR(190) NOT NULL,
	upstream TINYINT NOT NULL DEFAULT 0
)`,
		`CREATE TABLE IF NOT EXISTS rename_fence(
	frm VARCHAR(190) NOT NULL PRIMARY KEY,
	dst VARCHAR(190) NOT NULL,
	done INTEGER NOT NULL DEFAULT 0
)`,
	}
}

func ddlPostgres() []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS repos(
	name           TEXT PRIMARY KEY,
	algo           INTEGER NOT NULL,
	default_branch TEXT NOT NULL,
	storage_id     TEXT NOT NULL DEFAULT '',
	force_push     INTEGER NOT NULL DEFAULT 0,
	parent         TEXT NOT NULL DEFAULT '',
	description    TEXT NOT NULL DEFAULT '',
	owner          TEXT NOT NULL DEFAULT ''
)`,
		`CREATE TABLE IF NOT EXISTS timelines(
	repo   TEXT NOT NULL,
	anchor TEXT NOT NULL,
	name   TEXT NOT NULL,
	head   TEXT NOT NULL,
	base   TEXT NOT NULL DEFAULT '',
	PRIMARY KEY(repo, anchor, name)
)`,
		`CREATE TABLE IF NOT EXISTS packs(
	repo      TEXT NOT NULL,
	pack_oid  TEXT NOT NULL,
	group_oid TEXT NOT NULL DEFAULT '',
	group_seq INTEGER NOT NULL DEFAULT 0,
	copies    BYTEA,
	PRIMARY KEY(repo, pack_oid)
)`,
		`CREATE TABLE IF NOT EXISTS pack_nodes(
	repo     TEXT NOT NULL,
	pack_oid TEXT NOT NULL,
	node_id  TEXT NOT NULL,
	PRIMARY KEY(repo, pack_oid, node_id)
)`,
		`CREATE TABLE IF NOT EXISTS objects(
	repo     TEXT NOT NULL,
	oid      TEXT NOT NULL,
	pack_oid TEXT NOT NULL,
	node_id  TEXT NOT NULL,
	"offset" INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(repo, oid)
)`,
		`CREATE TABLE IF NOT EXISTS placement(
	repo     TEXT PRIMARY KEY,
	replicas INTEGER NOT NULL DEFAULT 0
)`,
		`CREATE TABLE IF NOT EXISTS hooks(
	repo       TEXT NOT NULL,
	id         TEXT NOT NULL,
	dir        TEXT NOT NULL DEFAULT '',
	events     TEXT NOT NULL,
	url        TEXT NOT NULL,
	secret     TEXT NOT NULL DEFAULT '',
	timeout_ms INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(repo, id)
)`,
		`CREATE TABLE IF NOT EXISTS repo_blobs(
	repo VARCHAR(190) NOT NULL,
	blob_key VARCHAR(120) NOT NULL,
	data BYTEA NOT NULL,
	PRIMARY KEY(repo, blob_key)
)`,
		`CREATE TABLE IF NOT EXISTS repo_pools(
	member   TEXT NOT NULL PRIMARY KEY,
	pool     TEXT NOT NULL,
	upstream INTEGER NOT NULL DEFAULT 0
)`,
		`CREATE TABLE IF NOT EXISTS rename_fence(
	frm VARCHAR(190) NOT NULL PRIMARY KEY,
	dst VARCHAR(190) NOT NULL,
	done INTEGER NOT NULL DEFAULT 0
)`,
	}
}

// subtreeRulesDDL is the runtime directory-access-rule table (docs/gateway/authorization.md §8)
// in this backend's dialect — column names avoid MySQL reserved words.
func subtreeRulesDDL(dialect string) string {
	switch dialect {
	case "mysql":
		return `CREATE TABLE IF NOT EXISTS subtree_rules(
	repo  VARCHAR(190) NOT NULL,
	path  VARCHAR(400) NOT NULL,
	users TEXT NOT NULL,
	PRIMARY KEY(repo, path)
)`
	case "postgres":
		return `CREATE TABLE IF NOT EXISTS subtree_rules(
	repo  VARCHAR(190) NOT NULL,
	path  VARCHAR(400) NOT NULL,
	users TEXT NOT NULL,
	PRIMARY KEY(repo, path)
)`
	default:
		return `CREATE TABLE IF NOT EXISTS subtree_rules(
	repo  TEXT NOT NULL,
	path  TEXT NOT NULL,
	users TEXT NOT NULL,
	PRIMARY KEY(repo, path)
) WITHOUT ROWID`
	}
}

// tokensDDL is the personal-access-token table (docs/gateway/authorization.md §6) in this
// backend's dialect — column names avoid MySQL reserved words.
func tokensDDL(dialect string) string {
	switch dialect {
	case "mysql":
		return `CREATE TABLE IF NOT EXISTS tokens(
	token_hash CHAR(64) NOT NULL PRIMARY KEY,
	owner      VARCHAR(120) NOT NULL,
	name       VARCHAR(190) NOT NULL DEFAULT '',
	scope      VARCHAR(16) NOT NULL,
	expires_at BIGINT NOT NULL DEFAULT 0,
	revoked    INTEGER NOT NULL DEFAULT 0,
	created_at BIGINT NOT NULL,
	INDEX idx_tokens_owner (owner)
)`
	case "postgres":
		return `CREATE TABLE IF NOT EXISTS tokens(
	token_hash CHAR(64) PRIMARY KEY,
	owner      VARCHAR(120) NOT NULL,
	name       VARCHAR(190) NOT NULL DEFAULT '',
	scope      VARCHAR(16) NOT NULL,
	expires_at BIGINT NOT NULL DEFAULT 0,
	revoked    INTEGER NOT NULL DEFAULT 0,
	created_at BIGINT NOT NULL
)`
	default:
		return `CREATE TABLE IF NOT EXISTS tokens(
	token_hash TEXT PRIMARY KEY,
	owner      TEXT NOT NULL,
	name       TEXT NOT NULL DEFAULT '',
	scope      TEXT NOT NULL,
	expires_at INTEGER NOT NULL DEFAULT 0,
	revoked    INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL
) WITHOUT ROWID`
	}
}

// mergeRequestsDDL answers the merge-request tables (docs/design/merge-requests.md):
// the merge request ledger and its approvals. Identity is natural composite
// keys — (repo, iid) with per-repo monotonically allocated IIDs, (repo, iid,
// username) — no auto-increment anywhere, so all three dialects share one
// shape. The branch protection rules have their own DDL (branchRulesDDL).
func mergeRequestsDDL(dialect string) []string {
	var oidType, textType string
	switch dialect {
	case "mysql", "postgres":
		oidType = "VARCHAR(64) NOT NULL DEFAULT ''"
		textType = "TEXT NOT NULL"
	default:
		oidType = "TEXT NOT NULL DEFAULT ''"
		textType = "TEXT NOT NULL"
	}
	userCol := "VARCHAR(120) NOT NULL"
	if dialect == "sqlite" {
		userCol = "TEXT NOT NULL"
	}
	return []string{
		`CREATE TABLE IF NOT EXISTS merge_requests(
repo         ` + nameCol(dialect) + ` NOT NULL,
iid          BIGINT NOT NULL,
title        ` + titleCol(dialect) + ` NOT NULL,
description  ` + textType + `,
source       ` + titleCol(dialect) + ` NOT NULL,
target       ` + titleCol(dialect) + ` NOT NULL,
anchor       ` + anchorCol(dialect) + ` NOT NULL DEFAULT '/',
state        ` + shortCol(dialect) + ` NOT NULL,
author       ` + userCol + `,
source_head  ` + oidType + `,
merge_commit ` + oidType + `,
merged_by    ` + userCol + ` DEFAULT '',
created_at   BIGINT NOT NULL,
updated_at   BIGINT NOT NULL,
PRIMARY KEY(repo, iid)
)`,
		`CREATE TABLE IF NOT EXISTS merge_request_approvals(
	repo        ` + nameCol(dialect) + ` NOT NULL,
	iid         BIGINT NOT NULL,
	username    ` + userCol + `,
	approved_at BIGINT NOT NULL,
	PRIMARY KEY(repo, iid, username)
)`,
	}
}

// branchRulesDDL answers the branch protection rules (docs/design/branch-protection.md
// §2): one row per (repo, anchor, branch) with the four settings as plain
// columns. Branch names get the same VARCHAR(400) headroom subtree paths
// use; the anchor is sized to keep MySQL's composite key inside InnoDB's
// 3072-byte limit next to it (see anchorCol).
func branchRulesDDL(dialect string) []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS branch_rules(
	repo        ` + nameCol(dialect) + ` NOT NULL,
	anchor      ` + anchorCol(dialect) + ` NOT NULL DEFAULT '/',
	branch      ` + titleCol(dialect) + ` NOT NULL,
	direct_push ` + shortCol(dialect) + ` NOT NULL DEFAULT 'owner',
	delete_rank ` + shortCol(dialect) + ` NOT NULL DEFAULT 'none',
	force_push  INTEGER NOT NULL DEFAULT 0,
	approvals   INTEGER NOT NULL DEFAULT ` + strconv.Itoa(DefaultRuleApprovals) + `,
	PRIMARY KEY(repo, anchor, branch)
)`,
	}
}

// mergeRequestCommentsDDL answers the discussion ledger (docs/design/merge-requests.md
// §review): comments, replies, and review submissions in one table — the ID
// allocates per merge request (MAX+1 under lock, the mergeRequestRow protocol), so the
// composite key (repo, iid, id) is also the timeline order. The short
// VARCHARs carry defaults for every dialect (MySQL cannot DEFAULT a TEXT
// column) so the guarded re-run stays replayable.
func mergeRequestCommentsDDL(dialect string) []string {
	var oidType, userCol, sideCol, verdictCol, pathCol string
	switch dialect {
	case "mysql":
		oidType = "VARCHAR(64) NOT NULL DEFAULT ''"
		userCol = "VARCHAR(120) NOT NULL DEFAULT ''"
		sideCol = "VARCHAR(8) NOT NULL DEFAULT ''"
		verdictCol = "VARCHAR(16) NOT NULL DEFAULT ''"
		pathCol = "VARCHAR(400) NOT NULL DEFAULT ''"
	case "postgres":
		oidType = "VARCHAR(64) NOT NULL DEFAULT ''"
		userCol = "VARCHAR(120) NOT NULL DEFAULT ''"
		sideCol = "VARCHAR(8) NOT NULL DEFAULT ''"
		verdictCol = "VARCHAR(16) NOT NULL DEFAULT ''"
		pathCol = "TEXT NOT NULL DEFAULT ''"
	default:
		oidType = "TEXT NOT NULL DEFAULT ''"
		userCol = "TEXT NOT NULL DEFAULT ''"
		sideCol = "TEXT NOT NULL DEFAULT ''"
		verdictCol = "TEXT NOT NULL DEFAULT ''"
		pathCol = "TEXT NOT NULL DEFAULT ''"
	}
	return []string{
		`CREATE TABLE IF NOT EXISTS merge_request_comments(
repo        ` + nameCol(dialect) + ` NOT NULL,
iid         BIGINT NOT NULL,
id          BIGINT NOT NULL,
parent_id   BIGINT NOT NULL DEFAULT 0,
author      ` + userCol + `,
body        TEXT NOT NULL,
kind        ` + shortCol(dialect) + ` NOT NULL,
verdict     ` + verdictCol + `,
path        ` + pathCol + `,
line        INTEGER NOT NULL DEFAULT 0,
side        ` + sideCol + `,
anchor_oid  ` + oidType + `,
resolved    INTEGER NOT NULL DEFAULT 0,
resolved_by ` + userCol + `,
created_at  BIGINT NOT NULL,
PRIMARY KEY(repo, iid, id)
)`,
	}
}

// groupsDDL answers the group tables (docs/design/data-model.md §15): the
// groups themselves and the repo→group assignment table. One optional label
// per repo — natural keys, no auto-increment, the same shape on all three
// dialects. GROUPS is a reserved word on MySQL 8+ (and GROUP always was),
// so the tables spell their names out: repo_groups and repo_group_labels,
// the assignment column group_name.
func groupsDDL(dialect string) []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS repo_groups(
name         ` + nameCol(dialect) + ` NOT NULL,
description  TEXT NOT NULL,
created_by   ` + nameCol(dialect) + ` NOT NULL,
created_at   BIGINT NOT NULL,
PRIMARY KEY(name)
)`,
		`CREATE TABLE IF NOT EXISTS repo_group_labels(
repo        ` + nameCol(dialect) + ` NOT NULL,
group_name  ` + nameCol(dialect) + ` NOT NULL,
PRIMARY KEY(repo)
)`,
	}
}

// membersDDL answers the member tables (docs/design/data-model.md §16):
// the group member table (inherited grants) and the repository's direct
// member table. Composite primary keys double as the query paths
// (group_name+ prefix, repo+ prefix), so no extra indexes — the small-table
// precedent. The user column is username (USER is reserved on PostgreSQL)
// and the rank column member_rank (RANK is reserved on MySQL 8+ — the
// GROUPS pitfall's sibling).
func membersDDL(dialect string) []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS repo_group_members(
group_name  ` + nameCol(dialect) + ` NOT NULL,
username    ` + nameCol(dialect) + ` NOT NULL,
member_rank ` + nameCol(dialect) + ` NOT NULL,
added_by    ` + nameCol(dialect) + ` NOT NULL,
added_at    BIGINT NOT NULL,
PRIMARY KEY(group_name, username)
)`,
		`CREATE TABLE IF NOT EXISTS repo_members(
repo        ` + nameCol(dialect) + ` NOT NULL,
username    ` + nameCol(dialect) + ` NOT NULL,
member_rank ` + nameCol(dialect) + ` NOT NULL,
added_by    ` + nameCol(dialect) + ` NOT NULL,
added_at    BIGINT NOT NULL,
PRIMARY KEY(repo, username)
)`,
	}
}

// sshKeysDDL answers the user SSH key table (docs/design/data-model.md
// §17): the fingerprint is the primary key — one key, one account — and
// identification queries by key_blob (the wire-format key, base64). Same
// small-table precedent as the member tables: no extra indexes, the
// username column is the members' spelling.
func sshKeysDDL(dialect string) []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS ssh_keys(
fingerprint ` + nameCol(dialect) + ` NOT NULL,
username    ` + nameCol(dialect) + ` NOT NULL,
key_type    ` + nameCol(dialect) + ` NOT NULL,
key_blob    TEXT NOT NULL,
key_comment TEXT NOT NULL,
added_at    BIGINT NOT NULL,
PRIMARY KEY(fingerprint)
)`,
	}
}

// usersDDL answers the account table (docs/design/data-model.md §18):
// bcrypt hashes, one admin flag (INTEGER — the PG-boolean pitfall, the
// tokens table's revoked precedent), and the must-change flag an
// administrator's password reset raises (cleared by the user's own
// password change). No delete path: the writers are bootstrap, password
// self-service, and the admin reset.
func usersDDL(dialect string) []string {
	// The avatar string is a sized VARCHAR on MySQL (TEXT cannot DEFAULT
	// there) sized to MaxAvatarURL; the row-size budget stays comfortable.
	avatarCol := "TEXT NOT NULL DEFAULT ''"
	if dialect == "mysql" {
		avatarCol = "VARCHAR(4000) NOT NULL DEFAULT ''"
	}
	return []string{
		`CREATE TABLE IF NOT EXISTS users(
username             ` + nameCol(dialect) + ` NOT NULL,
password_hash        TEXT NOT NULL,
is_admin             INTEGER NOT NULL DEFAULT 0,
must_change_password INTEGER NOT NULL DEFAULT 0,
avatar_url           ` + avatarCol + `,
created_at           BIGINT NOT NULL,
PRIMARY KEY(username)
)`,
	}
}

// identitiesDDL is the external-identity table (docs/design/data-model.md
// §19): one row per provider and stable id. The key's two VARCHARs are
// sized into one MySQL index entry (64 + 126 = 190 characters).
func identitiesDDL(dialect string) []string {
	return []string{
		`CREATE TABLE IF NOT EXISTS identities(
provider     ` + idCol(dialect, 64) + ` NOT NULL,
external_id  ` + idCol(dialect, 126) + ` NOT NULL,
username     ` + nameCol(dialect) + ` NOT NULL,
open_id      ` + idCol(dialect, 128) + ` NOT NULL DEFAULT '',
display_name ` + nameCol(dialect) + ` NOT NULL DEFAULT '',
created_at   BIGINT NOT NULL,
updated_at   BIGINT NOT NULL,
PRIMARY KEY(provider, external_id)
)`,
	}
}

// notifyOutboxDDL is the notification outbox (docs/design/data-model.md
// §20). Payload is the message as its sink sends it, rendered before the
// row is queued; MySQL's TEXT would cap it below what a message may
// carry, so it takes MEDIUMTEXT there. The two time columns default to 0:
// due at once, created by a caller that does not say when.
func notifyOutboxDDL(dialect string) []string {
	payload := "TEXT"
	if dialect == "mysql" {
		payload = "MEDIUMTEXT"
	}
	return []string{
		`CREATE TABLE IF NOT EXISTS notify_outbox(
id            ` + idCol(dialect, 32) + ` NOT NULL PRIMARY KEY,
event         ` + idCol(dialect, 32) + ` NOT NULL,
repo          ` + nameCol(dialect) + ` NOT NULL DEFAULT '',
iid           BIGINT NOT NULL DEFAULT 0,
sink          ` + idCol(dialect, 64) + ` NOT NULL,
receive_id    ` + idCol(dialect, 128) + ` NOT NULL,
msg_type      ` + idCol(dialect, 16) + ` NOT NULL,
payload       ` + payload + ` NOT NULL,
attempts      INTEGER NOT NULL DEFAULT 0,
next_attempt  BIGINT NOT NULL DEFAULT 0,
created_at    BIGINT NOT NULL DEFAULT 0,
sent_at       BIGINT NOT NULL DEFAULT 0,
status        ` + idCol(dialect, 16) + ` NOT NULL,
last_error    ` + idCol(dialect, 512) + ` NOT NULL DEFAULT ''
)`,
	}
}

// nameCol/titleCol/shortCol spell the sized string columns per dialect —
// MySQL cannot DEFAULT a TEXT column and keeps index-width-friendly
// VARCHARs; the others take TEXT.
func nameCol(dialect string) string {
	if dialect == "sqlite" {
		return "TEXT"
	}
	return "VARCHAR(190)"
}

func titleCol(dialect string) string {
	if dialect == "sqlite" {
		return "TEXT"
	}
	return "VARCHAR(400)"
}

func shortCol(dialect string) string {
	if dialect == "sqlite" {
		return "TEXT"
	}
	return "VARCHAR(16)"
}

// idCol spells a key or code column: TEXT on SQLite, a sized VARCHAR
// elsewhere. The caller adds NOT NULL and any default.
func idCol(dialect string, size int) string {
	if dialect == "sqlite" {
		return "TEXT"
	}
	return "VARCHAR(" + strconv.Itoa(size) + ")"
}

// anchorCol spells the branch rule's anchor column. MySQL's InnoDB caps an
// index key at 3072 bytes and utf8mb4 takes four per character: the rule's
// key holds a 190-wide repo name, the anchor and a 400-wide branch name, so
// the anchor gets the 170 that are left.
func anchorCol(dialect string) string {
	if dialect == "mysql" {
		return "VARCHAR(170)"
	}
	return "TEXT"
}
