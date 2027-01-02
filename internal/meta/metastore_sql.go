package meta

// The SQL MetaStore, shared by every backend dialect (docs/storage/storage.md §2, HA-2):
// SQLite for the single-binary default, MySQL and PostgreSQL for cluster
// deployments where the metadata plane's HA is the database ecosystem's to
// provide (v0.3 design: consensus stays in the control plane's store, packs
// are bytes). The dialect struct carries every backend divergence — DDL
// types, upsert spellings, placeholder rebinding, unique-violation
// detection, and the write-transaction discipline (SQLite takes the write
// lock upfront with BEGIN IMMEDIATE; the MVCC backends take row locks with
// SELECT ... FOR UPDATE and detect lost insert races by PK violation).

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/banyan-vcs/banyan/internal/ddl"
	"github.com/banyan-vcs/banyan/internal/model"

	_ "github.com/glebarez/go-sqlite"  // pure-Go SQLite driver (modernc engine), no cgo
	_ "github.com/jackc/pgx/v5/stdlib" // pure-Go PostgreSQL driver (database/sql)
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// SQLMetaStore persists all MetaStore state in one SQL database (docs/storage/storage.md
// §2.3). Immutable tables (packs, objects) insert-ignore — first writer
// wins; the head CAS runs on a dedicated connection inside a write
// transaction, the linearization point for ref updates.
//
// Data operations go through orm (GORM mounted on the same pool as db —
// gormstore.go); db stays the handle for raw DDL (applySchema,
// migrateColumn) and Backup.
type SQLMetaStore struct {
	db  *sql.DB
	orm *gorm.DB
	d   sqlDialect
}

// NewSQLMetaStore opens (creating if needed) the metadata database on the
// given backend ("sqlite" | "mysql" | "postgres") and applies the schema.
// SQLite expects a file path; MySQL/PostgreSQL expect a driver DSN (the
// database itself must exist; the schema is created here).
func NewSQLMetaStore(backend, target string) (*SQLMetaStore, error) {
	var d sqlDialect
	var dsn string
	switch backend {
	case "sqlite":
		d = sqliteDialect
		dsn = sqliteDSN(target)
		if dir := filepath.Dir(target); dir != "" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("sqlite meta: mkdir %s: %w", dir, err)
			}
		}
	case "mysql":
		d = mysqlDialect
		dsn = target
	case "postgres":
		d = postgresDialect
		dsn = target
	default:
		return nil, fmt.Errorf("sql meta: unknown backend %q", backend)
	}
	db, err := sql.Open(d.driver, dsn)
	if err != nil {
		return nil, fmt.Errorf("%s meta: open: %w", d.name, err)
	}
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s meta: ping: %w", d.name, err)
	}
	orm, err := gormOpen(backend, db)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("%s meta: gorm: %w", d.name, err)
	}
	s := &SQLMetaStore{db: db, orm: orm, d: d}
	if err := s.applySchema(context.Background()); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s meta: schema: %w", d.name, err)
	}
	return s, nil
}

// applySchema runs the ordered migrations on the shared ddl.Runner
// (metaSteps in migrations.go — replayable steps, the meta_migrations
// ledger). The ctx parameter is historical: the runner is boot-time and
// synchronous.
func (s *SQLMetaStore) applySchema(_ context.Context) error {
	return ddl.New(s.orm, "meta_migrations").Baseline(metaBaseline, "repos").Run(metaSteps)
}

func (s *SQLMetaStore) Close() error { return s.db.Close() }

func (s *SQLMetaStore) CreateRepo(ctx context.Context, repo string, algo model.HashAlgo) error {
	if err := s.ormFenceReject(s.orm.WithContext(ctx), repo); err != nil {
		return err
	}
	orm := s.orm.WithContext(ctx)
	// Rename tombstone (docs/storage/storage.md §6b): a name retired by a rename must not
	// be resurrected — a late push or auto-create under the dead name would
	// ack into a fresh, disconnected repository.
	var dst string
	err := orm.Model(&renameFenceRow{}).Select("dst").
		Where("frm = ? AND done = 1", repo).Limit(1).Row().Scan(&dst)
	switch {
	case err == nil:
		return fmt.Errorf("%w: %s was renamed to %s", ErrRepoRenamedAway, repo, dst)
	case !errors.Is(err, sql.ErrNoRows):
		return err
	}
	err = orm.Create(&repoRow{Name: repo, Algo: int(algo), DefaultBranch: "main", StorageID: NewStorageID()}).Error
	if errors.Is(err, gorm.ErrDuplicatedKey) {
		return fmt.Errorf("%w: %s", ErrRepoExists, repo)
	}
	return err
}

// BeginRename installs the fence row (docs/storage/storage.md §6b): fail-fast checks —
// source exists, target free, no overlapping fence — run here so a doomed
// rename never blocks the repo.
func (s *SQLMetaStore) BeginRename(ctx context.Context, from, to string) error {
	return s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var one int
		switch err := txq(tx).Model(&repoRow{}).Select("1").Where("name = ?", from).Limit(1).Row().Scan(&one); {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: %s", ErrRepoNotFound, from)
		case err != nil:
			return err
		}
		switch err := txq(tx).Model(&repoRow{}).Select("1").Where("name = ?", to).Limit(1).Row().Scan(&one); {
		case err == nil:
			return fmt.Errorf("%w: %s", ErrRepoExists, to)
		case errors.Is(err, sql.ErrNoRows):
			// target free
		default:
			return err
		}
		// Idempotent re-install of the SAME fence (rename re-run after a crash);
		// only a DIFFERENT overlapping rename is refused. Completed renames
		// (tombstones) never match: their source repo no longer exists.
		q := txq(tx).Model(&renameFenceRow{}).Select("dst").Where("frm = ? AND done = 0", from).Limit(1)
		q = s.locked(q)
		var dst string
		switch err := q.Row().Scan(&dst); {
		case err == nil:
			if dst == to {
				return nil // already fenced for this exact rename (commits)
			}
			return fmt.Errorf("%w: %s->%s", ErrRepoRenaming, from, to)
		case errors.Is(err, sql.ErrNoRows):
			// no fence row — continue
		default:
			return err
		}
		if hit, err := s.ormFenceHit(tx, from, to); err != nil {
			return err
		} else if hit {
			return fmt.Errorf("%w: %s->%s", ErrRepoRenaming, from, to)
		}
		return txq(tx).Create(&renameFenceRow{Frm: from, Dst: to}).Error
	})
}

func (s *SQLMetaStore) AbortRename(ctx context.Context, from, to string) error {
	// Active fence only — a completed rename's tombstone is not abortable
	// (the rename happened; AbortRename only cleans up interrupted ones).
	return s.orm.WithContext(ctx).
		Where("frm = ? AND dst = ? AND done = 0", from, to).
		Delete(&renameFenceRow{}).Error
}

func (s *SQLMetaStore) GetRepo(ctx context.Context, repo string) (RepoInfo, error) {
	var r repoRow
	err := s.orm.WithContext(ctx).Where("name = ?", repo).Take(&r).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return RepoInfo{}, fmt.Errorf("%w: %s", ErrRepoNotFound, repo)
	}
	if err != nil {
		return RepoInfo{}, err
	}
	return r.info(), nil
}

func (s *SQLMetaStore) SetForcePush(ctx context.Context, repo string, enabled bool) error {
	if err := s.ormFenceReject(s.orm.WithContext(ctx), repo); err != nil {
		return err
	}
	res := s.orm.WithContext(ctx).Model(&repoRow{}).
		Where("name = ?", repo).Update("force_push", boolInt(enabled))
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("%w: %s", ErrRepoNotFound, repo)
	}
	return nil
}

func (s *SQLMetaStore) SetDefaultBranch(ctx context.Context, repo string, branch string) error {
	if err := s.ormFenceReject(s.orm.WithContext(ctx), repo); err != nil {
		return err
	}
	// MySQL reports an unchanged UPDATE as 0 affected rows, so existence is
	// probed explicitly rather than inferred from the write.
	var one int
	err := s.orm.WithContext(ctx).Model(&repoRow{}).Select("1").
		Where("name = ?", repo).Limit(1).Row().Scan(&one)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("%w: %s", ErrRepoNotFound, repo)
	case err != nil:
		return err
	}
	return s.orm.WithContext(ctx).Model(&repoRow{}).
		Where("name = ?", repo).Update("default_branch", branch).Error
}

// lockRepoRow is the locked existence check every fenced repo write shares:
// the repo row is locked and must be there. On the MVCC backends two writers
// to one repo take their turn on that lock; SQLite serializes writers on the
// file lock, so a deferred tx is equally safe there.
func (s *SQLMetaStore) lockRepoRow(tx *gorm.DB, repo string) error {
	q := s.locked(txq(tx).Model(&repoRow{}).Select("1").Where("name = ?", repo).Limit(1))
	var one int
	switch err := q.Row().Scan(&one); {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("%w: %s", ErrRepoNotFound, repo)
	case err != nil:
		return err
	}
	return nil
}

// updateRepoColumn is the fenced single-column update: the rename fence is
// probed, the repo row is locked and must exist, then the column is set.
func (s *SQLMetaStore) updateRepoColumn(ctx context.Context, repo, column string, value any) error {
	return s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.ormFenceReject(tx, repo); err != nil {
			return err
		}
		if err := s.lockRepoRow(tx, repo); err != nil {
			return err
		}
		return txq(tx).Model(&repoRow{}).Where("name = ?", repo).Update(column, value).Error
	})
}

// SetRepoParent re-homes a repo in the hierarchy (docs/design/data-model.md §14). The
// ancestor walk and the UPDATE share one transaction whose chain reads take
// row locks on the MVCC backends: two opposite-direction links racing each
// other deadlock on the row locks instead of committing a loop (one side
// aborts with the error). SQLite serializes writers on the file lock, so a
// deferred tx is equally safe there.
func (s *SQLMetaStore) SetRepoParent(ctx context.Context, repo string, parent string) error {
	return s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.ormFenceReject(tx, repo); err != nil {
			return err
		}
		if err := s.lockRepoRow(tx, repo); err != nil {
			return err
		}
		var walkErr error
		if err := ValidateReparent(repo, parent, func(name string) (string, bool) {
			q := txq(tx).Model(&repoRow{}).Select("parent").Where("name = ?", name).Limit(1)
			q = s.locked(q)
			var p string
			switch err := q.Row().Scan(&p); {
			case err == nil:
				return p, true
			case errors.Is(err, sql.ErrNoRows):
				return "", false
			default:
				walkErr = err // a real query failure must not read as "no such repo"
				return "", false
			}
		}); err != nil {
			if walkErr != nil {
				return walkErr
			}
			return err
		}
		return txq(tx).Model(&repoRow{}).Where("name = ?", repo).Update("parent", parent).Error
	})
}

// SetRepoDescription sets the display one-liner; SetRepoOwner records the
// repository owner. Both are the fenced column update.
func (s *SQLMetaStore) SetRepoDescription(ctx context.Context, repo string, description string) error {
	return s.updateRepoColumn(ctx, repo, "description", description)
}

func (s *SQLMetaStore) SetRepoOwner(ctx context.Context, repo string, owner string) error {
	return s.updateRepoColumn(ctx, repo, "owner", owner)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *SQLMetaStore) ListHooks(ctx context.Context, repo string) ([]HookInfo, error) {
	var rows []hookRow
	if err := s.orm.WithContext(ctx).Where("repo = ?", repo).Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]HookInfo, 0, len(rows))
	for _, r := range rows {
		out = append(out, HookInfo{
			ID: r.ID, Dir: r.Dir, Events: strings.Split(r.Events, ","),
			URL: r.URL, Secret: r.Secret, TimeoutMS: r.TimeoutMS,
		})
	}
	return out, nil
}

func (s *SQLMetaStore) SetHook(ctx context.Context, repo string, h HookInfo) error {
	if err := h.Valid(); err != nil {
		return err
	}
	if err := s.ormFenceReject(s.orm.WithContext(ctx), repo); err != nil {
		return err
	}
	var one int
	switch err := s.orm.WithContext(ctx).Model(&repoRow{}).Select("1").
		Where("name = ?", repo).Limit(1).Row().Scan(&one); {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("%w: %s", ErrRepoNotFound, repo)
	case err != nil:
		return err
	}
	// Upsert by (repo, id) — the OnConflict form replaces the three
	// per-dialect REPLACE spellings.
	return s.orm.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "repo"}, {Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{"dir", "events", "url", "secret", "timeout_ms"}),
	}).Create(&hookRow{
		Repo: repo, ID: h.ID, Dir: h.Dir, Events: strings.Join(h.Events, ","),
		URL: h.URL, Secret: h.Secret, TimeoutMS: h.TimeoutMS,
	}).Error
}

func (s *SQLMetaStore) DeleteHook(ctx context.Context, repo, id string) error {
	if err := s.ormFenceReject(s.orm.WithContext(ctx), repo); err != nil {
		return err
	}
	return s.orm.WithContext(ctx).
		Where("repo = ? AND id = ?", repo, id).Delete(&hookRow{}).Error
}

func (s *SQLMetaStore) SetRepoBlob(ctx context.Context, repo, key string, data []byte) error {
	if err := s.ormFenceReject(s.orm.WithContext(ctx), repo); err != nil {
		return err
	}
	return s.orm.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "repo"}, {Name: "blob_key"}},
		DoUpdates: clause.AssignmentColumns([]string{"data"}),
	}).Create(&repoBlobRow{Repo: repo, BlobKey: key, Data: data}).Error
}

func (s *SQLMetaStore) GetRepoBlob(ctx context.Context, repo, key string) ([]byte, bool, error) {
	var row repoBlobRow
	err := s.orm.WithContext(ctx).
		Where("repo = ? AND blob_key = ?", repo, key).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return row.Data, true, nil
}

func (s *SQLMetaStore) LinkPool(ctx context.Context, member, pool string, upstream bool) error {
	if err := s.ormFenceReject(s.orm.WithContext(ctx), member, pool); err != nil {
		return err
	}
	return s.orm.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "member"}},
		DoUpdates: clause.AssignmentColumns([]string{"pool", "upstream"}),
	}).Create(&repoPoolRow{Member: member, Pool: pool, Upstream: boolInt(upstream)}).Error
}

func (s *SQLMetaStore) UnlinkPool(ctx context.Context, member string) error {
	if err := s.ormFenceReject(s.orm.WithContext(ctx), member); err != nil {
		return err
	}
	return s.orm.WithContext(ctx).Where("member = ?", member).Delete(&repoPoolRow{}).Error
}

func (s *SQLMetaStore) PoolOf(ctx context.Context, member string) (string, bool, error) {
	var row repoPoolRow
	err := s.orm.WithContext(ctx).Where("member = ?", member).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return row.Pool, true, nil
}

func (s *SQLMetaStore) ListPoolMembers(ctx context.Context) ([]PoolInfo, error) {
	var rows []repoPoolRow
	if err := s.orm.WithContext(ctx).Order("member").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]PoolInfo, 0, len(rows))
	for _, r := range rows {
		out = append(out, PoolInfo{Member: r.Member, Pool: r.Pool, Upstream: r.Upstream != 0})
	}
	return out, nil
}

func (s *SQLMetaStore) DeletePoolRecords(ctx context.Context, pool string) error {
	if err := s.ormFenceReject(s.orm.WithContext(ctx), pool); err != nil {
		return err
	}
	return s.orm.WithContext(ctx).Where("pool = ?", pool).Delete(&repoPoolRow{}).Error
}

func (s *SQLMetaStore) ListRepos(ctx context.Context) ([]RepoInfo, error) {
	var rows []repoRow
	if err := s.orm.WithContext(ctx).Order("name").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]RepoInfo, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.info())
	}
	return out, nil
}

// repoKeyedTables are the tables whose rows hang off a repository by its
// name in a column called repo: a rename moves them to the new name, a
// delete drops them. The tables that name a repository under another
// column are handled where they are — repos (the registry row itself),
// repo_pools (member, pool) and rename_fence (frm, dst).
// TestRepoKeyedTablesMatchTheSchema holds this list against the schema.
var repoKeyedTables = []string{
	"objects", "pack_nodes", "packs", "timelines", "placement", "hooks",
	"repo_blobs", "subtree_rules",
	"merge_requests", "merge_request_comments", "merge_request_approvals",
	"branch_rules", "repo_group_labels", "repo_members",
	"notify_outbox",
}

// RenameRepo moves every repo-keyed row in one transaction (docs/storage/storage.md §6).
// The storage_id column rides along untouched — hashed addressing keys stay
// stable across renames by construction.
func (s *SQLMetaStore) RenameRepo(ctx context.Context, from, to string) error {
	return s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var one int
		switch err := txq(tx).Model(&repoRow{}).Select("1").Where("name = ?", from).Limit(1).Row().Scan(&one); {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: %s", ErrRepoNotFound, from)
		case err != nil:
			return err
		}
		switch err := txq(tx).Model(&repoRow{}).Select("1").Where("name = ?", to).Limit(1).Row().Scan(&one); {
		case err == nil:
			return fmt.Errorf("%w: %s", ErrRepoExists, to)
		case errors.Is(err, sql.ErrNoRows):
			// target free
		default:
			return err
		}
		// The per-table moves are bulk statements over admin-paced tables —
		// plain Exec through the transaction; builder-shaped SQL adds nothing.
		for _, table := range repoKeyedTables {
			if err := txq(tx).Exec("UPDATE "+table+" SET repo = ? WHERE repo = ?", to, from).Error; err != nil {
				return err
			}
		}
		// repo_pools keys by member, not repo: rename the membership side; the
		// pool side keeps pointing at the (unchanged) pool repository.
		if err := txq(tx).Model(&repoPoolRow{}).
			Where("member = ?", from).Update("member", to).Error; err != nil {
			return err
		}
		// Children follow the renamed parent — the hierarchy link is name-keyed,
		// and `to` was just confirmed absent, so no child can already point at it.
		if err := txq(tx).Model(&repoRow{}).
			Where("parent = ?", from).Update("parent", to).Error; err != nil {
			return err
		}
		if err := txq(tx).Model(&repoRow{}).
			Where("name = ?", from).Update("name", to).Error; err != nil {
			return err
		}
		// The flip retires the fence into a tombstone inside the same
		// transaction: mutations under `to` are legal the moment the rename
		// commits, while re-creating `from` stays refused (a late push under the
		// dead name must not ack into a disconnected fresh repo). Tombstones
		// pointing at the old name retarget to the new one — the hazard chain
		// follows the data.
		if err := txq(tx).Model(&renameFenceRow{}).
			Where("frm = ?", from).Update("done", 1).Error; err != nil {
			return err
		}
		return txq(tx).Model(&renameFenceRow{}).
			Where("dst = ? AND done = 1", from).Update("dst", to).Error
	})
}

// DeleteRepo drops every repo-keyed row in one transaction. Missing = no-op
// (idempotent). Storage bytes are reclaimed via ObjectService.DeleteRepo.
func (s *SQLMetaStore) DeleteRepo(ctx context.Context, repo string) error {
	return s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.ormFenceReject(tx, repo); err != nil {
			return err
		}
		// Deleting a parent re-homes its children one level up (to the deleted
		// repo's own parent) — directory semantics, the tree stays connected
		// instead of sprouting roots that point at a vanished name. A missing
		// repo keeps deletion idempotent: the deletes below are no-ops anyway.
		var orphanTo string
		if err := txq(tx).Model(&repoRow{}).Select("parent").
			Where("name = ?", repo).Limit(1).Row().Scan(&orphanTo); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		for _, table := range repoKeyedTables {
			if err := txq(tx).Exec("DELETE FROM "+table+" WHERE repo = ?", repo).Error; err != nil {
				return err
			}
		}
		// The repo leaves its pool (member row) and, when it was a pool, every
		// membership record pointing at it goes too.
		if err := txq(tx).Exec("DELETE FROM repo_pools WHERE member = ? OR pool = ?", repo, repo).Error; err != nil {
			return err
		}
		// Deletion retires the name for real: tombstones blocking older names
		// (retired into this repo) lift — the recycled name is creatable again.
		if err := txq(tx).Exec("DELETE FROM rename_fence WHERE frm = ? OR dst = ?", repo, repo).Error; err != nil {
			return err
		}
		if err := txq(tx).Where("name = ?", repo).Delete(&repoRow{}).Error; err != nil {
			return err
		}
		// Children re-home to the deleted repo's parent.
		return txq(tx).Model(&repoRow{}).
			Where("parent = ?", repo).Update("parent", orphanTo).Error
	})
}

func (s *SQLMetaStore) PutPack(ctx context.Context, repo string, packOID model.OID, objects []model.OID, nodes []string) error {
	if len(nodes) == 0 {
		return fmt.Errorf("putpack %s/%s: no nodes", repo, packOID)
	}
	return s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.ormFenceReject(tx, repo); err != nil {
			return err
		}
		var one int
		switch err := txq(tx).Model(&repoRow{}).Select("1").Where("name = ?", repo).Limit(1).Row().Scan(&one); {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: %s", ErrRepoNotFound, repo)
		case err != nil:
			return err
		}
		// Immutable shards: registration is INSERT-ONLY and idempotent —
		// first writer wins (OnConflict DoNothing is the dialect-neutral
		// insert-ignore).
		if err := txq(tx).Clauses(clause.OnConflict{DoNothing: true}).
			Create(&packRow{Repo: repo, PackOID: string(packOID)}).Error; err != nil {
			return err
		}
		holderRows := make([]packNodeRow, len(nodes))
		for i, n := range nodes {
			holderRows[i] = packNodeRow{Repo: repo, PackOID: string(packOID), NodeID: n}
		}
		if err := txq(tx).Clauses(clause.OnConflict{DoNothing: true}).
			CreateInBatches(holderRows, sqlChunk).Error; err != nil {
			return err
		}
		// UPSERT (not insert-ignore): repack registers a merged pack while
		// object rows still point at the old shards — they must re-point to
		// the newly registered pack, or the subsequent DropPack deletes them.
		primary := nodes[0]
		objRows := make([]objectRow, len(objects))
		for i, o := range objects {
			objRows[i] = objectRow{Repo: repo, OID: string(o), PackOID: string(packOID), NodeID: primary}
		}
		return txq(tx).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "repo"}, {Name: "oid"}},
			DoUpdates: clause.Assignments(map[string]any{"pack_oid": string(packOID), "node_id": primary}),
		}).CreateInBatches(objRows, sqlChunk).Error
	})
}

func (s *SQLMetaStore) GetPack(ctx context.Context, repo string, packOID model.OID) (PackInfo, error) {
	orm := s.orm.WithContext(ctx)
	var nodes []string
	if err := orm.Model(&packNodeRow{}).
		Where("repo = ? AND pack_oid = ?", repo, string(packOID)).
		Order("node_id").Pluck("node_id", &nodes).Error; err != nil {
		return PackInfo{}, err
	}
	// Holders without a pack row: a staged pack, readable like any other —
	// and without a group, which only a pack row carries. The copy record
	// is not read here: PackGroup serves it, to the clones that need it.
	var row packRow
	live := orm.Model(&packRow{}).Select("repo", "pack_oid", "group_oid", "group_seq").
		Where("repo = ? AND pack_oid = ?", repo, string(packOID)).Limit(1).Find(&row).Error == nil && row.PackOID != ""
	if !live && len(nodes) == 0 {
		return PackInfo{}, fmt.Errorf("%w: %s/%s", ErrPackNotFound, repo, packOID)
	}
	return PackInfo{PackOID: packOID, Nodes: nodes, GroupOID: model.OID(row.GroupOID), GroupSeq: row.GroupSeq}, nil
}

func (s *SQLMetaStore) ListPacks(ctx context.Context, repo string) ([]PackInfo, error) {
	var rows []struct {
		PackOID  string `gorm:"column:pack_oid"`
		NodeID   string `gorm:"column:node_id"`
		GroupOID string `gorm:"column:group_oid"`
		GroupSeq int    `gorm:"column:group_seq"`
	}
	err := s.orm.WithContext(ctx).Raw(
		"SELECT p.pack_oid, n.node_id, p.group_oid, p.group_seq FROM packs p JOIN pack_nodes n ON p.repo = n.repo AND p.pack_oid = n.pack_oid WHERE p.repo = ?",
		repo).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	byOID := map[model.OID]PackInfo{}
	for _, r := range rows {
		p := byOID[model.OID(r.PackOID)]
		p.PackOID, p.GroupOID, p.GroupSeq = model.OID(r.PackOID), model.OID(r.GroupOID), r.GroupSeq
		p.Nodes = append(p.Nodes, r.NodeID)
		byOID[p.PackOID] = p
	}
	out := make([]PackInfo, 0, len(byOID))
	for _, p := range byOID {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PackOID < out[j].PackOID })
	return out, nil
}

func (s *SQLMetaStore) PackObjects(ctx context.Context, repo string, packOID model.OID) ([]model.OID, error) {
	orm := s.orm.WithContext(ctx)
	var one int
	switch err := orm.Model(&packRow{}).Select("1").
		Where("repo = ? AND pack_oid = ?", repo, string(packOID)).Limit(1).Row().Scan(&one); {
	case errors.Is(err, sql.ErrNoRows):
		return nil, fmt.Errorf("%w: %s/%s", ErrPackNotFound, repo, packOID)
	case err != nil:
		return nil, err
	}
	var oids []string
	if err := orm.Model(&objectRow{}).
		Where("repo = ? AND pack_oid = ?", repo, string(packOID)).
		Pluck("oid", &oids).Error; err != nil {
		return nil, err
	}
	out := make([]model.OID, 0, len(oids))
	for _, o := range oids {
		out = append(out, model.OID(o))
	}
	return out, nil
}

// DropPack unregisters the pack and its object locations in one transaction.
// Missing-object rows are tolerated (they may have been re-registered to the
// replacement pack already); a missing pack row is ErrPackNotFound.
func (s *SQLMetaStore) DropPack(ctx context.Context, repo string, packOID model.OID) error {
	var one int
	switch err := s.orm.WithContext(ctx).Model(&packRow{}).Select("1").
		Where("repo = ? AND pack_oid = ?", repo, string(packOID)).Limit(1).Row().Scan(&one); {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("%w: %s/%s", ErrPackNotFound, repo, packOID)
	case err != nil:
		return err
	}
	return s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.ormFenceReject(tx, repo); err != nil {
			return err
		}
		// Object rows pointing at this pack are deleted only when they still do:
		// the replacement pack's registration may have already re-pointed them.
		for _, m := range []any{&objectRow{}, &packNodeRow{}, &packRow{}} {
			if err := txq(tx).Where("repo = ? AND pack_oid = ?", repo, string(packOID)).Delete(m).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// SetPackNodes atomically replaces the holder set (reconciler swap, docs/storage/ha.md §8.3).
func (s *SQLMetaStore) SetPackNodes(ctx context.Context, repo string, packOID model.OID, nodes []string) error {
	var one int
	switch err := s.orm.WithContext(ctx).Model(&packRow{}).Select("1").
		Where("repo = ? AND pack_oid = ?", repo, string(packOID)).Limit(1).Row().Scan(&one); {
	case errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("%w: %s/%s", ErrPackNotFound, repo, packOID)
	case err != nil:
		return err
	}
	return s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.ormFenceReject(tx, repo); err != nil {
			return err
		}
		if err := txq(tx).Where("repo = ? AND pack_oid = ?", repo, string(packOID)).
			Delete(&packNodeRow{}).Error; err != nil {
			return err
		}
		holderRows := make([]packNodeRow, len(nodes))
		for i, n := range nodes {
			holderRows[i] = packNodeRow{Repo: repo, PackOID: string(packOID), NodeID: n}
		}
		if len(holderRows) > 0 {
			// Plain insert (not insert-ignore): a duplicate node in the
			// replacement set is a caller bug that should surface.
			if err := txq(tx).CreateInBatches(holderRows, sqlChunk).Error; err != nil {
				return err
			}
		}
		if len(nodes) > 0 {
			return txq(tx).Model(&objectRow{}).
				Where("repo = ? AND pack_oid = ?", repo, string(packOID)).
				Update("node_id", nodes[0]).Error
		}
		return nil
	})
}

// SetPackGroup names the pack a stored pack was cut from, its place in it
// and what it copied in (docs/storage/distribution.md §4.2). The row goes
// with the pack: a dropped pack's group needs no separate cleanup.
func (s *SQLMetaStore) SetPackGroup(ctx context.Context, repo string, packOID, group model.OID, seq int, copies []byte) error {
	return s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.ormFenceReject(tx, repo); err != nil {
			return err
		}
		var one int
		switch err := txq(tx).Model(&packRow{}).Select("1").
			Where("repo = ? AND pack_oid = ?", repo, string(packOID)).Limit(1).Row().Scan(&one); {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: %s/%s", ErrPackNotFound, repo, packOID)
		case err != nil:
			return err
		}
		return txq(tx).Model(&packRow{}).
			Where("repo = ? AND pack_oid = ?", repo, string(packOID)).
			Updates(map[string]any{"group_oid": string(group), "group_seq": seq, "copies": copies}).Error
	})
}

func (s *SQLMetaStore) PackGroup(ctx context.Context, repo string, group model.OID) ([]GroupChunk, error) {
	var rows []struct {
		PackOID  string `gorm:"column:pack_oid"`
		GroupSeq int    `gorm:"column:group_seq"`
		NodeID   string `gorm:"column:node_id"`
		Copies   []byte `gorm:"column:copies"`
	}
	err := s.orm.WithContext(ctx).Raw(
		"SELECT p.pack_oid, p.group_seq, n.node_id, p.copies FROM packs p JOIN pack_nodes n ON p.repo = n.repo AND p.pack_oid = n.pack_oid WHERE p.repo = ? AND p.group_oid = ? ORDER BY p.group_seq, n.node_id",
		repo, string(group)).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	var out []GroupChunk
	for _, r := range rows {
		if len(out) == 0 || out[len(out)-1].Seq != r.GroupSeq {
			out = append(out, GroupChunk{PackOID: model.OID(r.PackOID), Seq: r.GroupSeq, Copies: r.Copies})
		}
		out[len(out)-1].Nodes = append(out[len(out)-1].Nodes, r.NodeID)
	}
	return out, nil
}

// StagePack, CommitPack and DropStagedPack are a received pack's quarantine
// (docs/storage/distribution.md §5). A staged pack is holders without a pack
// row: readable by every request, invisible to the maintenance that walks
// the pack table.
func (s *SQLMetaStore) StagePack(ctx context.Context, repo string, packOID model.OID, objects []model.OID, nodes []string) (bool, error) {
	if len(nodes) == 0 {
		return false, fmt.Errorf("stagepack %s/%s: no nodes", repo, packOID)
	}
	err := s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.ormFenceReject(tx, repo); err != nil {
			return err
		}
		var one int
		switch err := txq(tx).Model(&repoRow{}).Select("1").Where("name = ?", repo).Limit(1).Row().Scan(&one); {
		case errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("%w: %s", ErrRepoNotFound, repo)
		case err != nil:
			return err
		}
		holderRows := make([]packNodeRow, len(nodes))
		for i, n := range nodes {
			holderRows[i] = packNodeRow{Repo: repo, PackOID: string(packOID), NodeID: n}
		}
		if err := txq(tx).Clauses(clause.OnConflict{DoNothing: true}).
			CreateInBatches(holderRows, sqlChunk).Error; err != nil {
			return err
		}
		if len(objects) == 0 {
			return nil
		}
		objRows := make([]objectRow, len(objects))
		for i, o := range objects {
			objRows[i] = objectRow{Repo: repo, OID: string(o), PackOID: string(packOID), NodeID: nodes[0]}
		}
		// Insert-ignore where PutPack upserts: an object the repository
		// already locates keeps its row.
		return txq(tx).Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(objRows, sqlChunk).Error
	})
	return true, err
}

func (s *SQLMetaStore) CommitPack(ctx context.Context, repo string, packOID model.OID, objects []model.OID) (owned bool, err error) {
	err = s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.ormFenceReject(tx, repo); err != nil {
			return err
		}
		var nodes []string
		if err := txq(tx).Model(&packNodeRow{}).
			Where("repo = ? AND pack_oid = ?", repo, string(packOID)).
			Order("node_id").Pluck("node_id", &nodes).Error; err != nil {
			return err
		}
		if len(nodes) == 0 {
			return fmt.Errorf("%w: %s/%s: the staged pack is gone", ErrPackNotFound, repo, packOID)
		}
		live := false // committed already: a retried call keeps it as it is
		switch err := txq(tx).Model(&packRow{}).Select("1").
			Where("repo = ? AND pack_oid = ?", repo, string(packOID)).Limit(1).Row().Scan(new(int)); {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		default:
			live = true
		}
		for start := 0; start < len(objects); start += sqlChunk {
			batch := objects[start:min(start+sqlChunk, len(objects))]
			// A row that points at another staged pack leaves it for this
			// pack; one at a live pack stays, and so does the row staging
			// already wrote for this one. Committing rewrites only what
			// moved — the rows it does not touch are written once, at staging.
			if derr := txq(tx).Where("repo = ? AND oid IN ? AND objects.pack_oid <> ? AND NOT EXISTS (SELECT 1 FROM packs p WHERE p.repo = objects.repo AND p.pack_oid = objects.pack_oid)",
				repo, batch, string(packOID)).Delete(&objectRow{}).Error; derr != nil {
				return derr
			}
			objRows := make([]objectRow, len(batch))
			for i, o := range batch {
				objRows[i] = objectRow{Repo: repo, OID: string(o), PackOID: string(packOID), NodeID: nodes[0]}
			}
			if ierr := txq(tx).Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(objRows, sqlChunk).Error; ierr != nil {
				return ierr
			}
		}
		if live {
			owned = true
			return nil
		}
		var n int64
		if cerr := txq(tx).Model(&objectRow{}).
			Where("repo = ? AND pack_oid = ?", repo, string(packOID)).Count(&n).Error; cerr != nil {
			return cerr
		}
		if n == 0 {
			// The repository already had every object: nothing names the
			// pack. It is not the repository's, and no longer staged — the
			// caller takes its bytes back.
			return txq(tx).Where("repo = ? AND pack_oid = ?", repo, string(packOID)).Delete(&packNodeRow{}).Error
		}
		if perr := txq(tx).Clauses(clause.OnConflict{DoNothing: true}).
			Create(&packRow{Repo: repo, PackOID: string(packOID)}).Error; perr != nil {
			return perr
		}
		owned = true
		return nil
	})
	return owned, err
}

func (s *SQLMetaStore) DropStagedPack(ctx context.Context, repo string, packOID model.OID) error {
	return s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.ormFenceReject(tx, repo); err != nil {
			return err
		}
		var one int
		switch err := txq(tx).Model(&packRow{}).Select("1").
			Where("repo = ? AND pack_oid = ?", repo, string(packOID)).Limit(1).Row().Scan(&one); {
		case err == nil:
			return fmt.Errorf("%w: %s/%s", ErrPackNotStaged, repo, packOID)
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		}
		for _, m := range []any{&objectRow{}, &packNodeRow{}} {
			if err := txq(tx).Where("repo = ? AND pack_oid = ?", repo, string(packOID)).Delete(m).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *SQLMetaStore) StagedPacks(ctx context.Context, repo string) ([]model.OID, error) {
	var oids []string
	err := s.orm.WithContext(ctx).Raw(
		"SELECT DISTINCT n.pack_oid FROM pack_nodes n LEFT JOIN packs p ON p.repo = n.repo AND p.pack_oid = n.pack_oid WHERE n.repo = ? AND p.pack_oid IS NULL",
		repo).Scan(&oids).Error
	if err != nil {
		return nil, err
	}
	sort.Strings(oids)
	out := make([]model.OID, len(oids))
	for i, o := range oids {
		out[i] = model.OID(o)
	}
	return out, nil
}

func (s *SQLMetaStore) SetPlacement(ctx context.Context, repo string, replicas int) error {
	if err := s.ormFenceReject(s.orm.WithContext(ctx), repo); err != nil {
		return err
	}
	if _, err := s.GetRepo(ctx, repo); err != nil {
		return err
	}
	// The dialect-neutral upsert (ON CONFLICT / ON DUPLICATE KEY — GORM
	// renders per backend) replaces the per-dialect spellings.
	return s.orm.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "repo"}},
		DoUpdates: clause.AssignmentColumns([]string{"replicas"}),
	}).Create(&placementRow{Repo: repo, Replicas: replicas}).Error
}

func (s *SQLMetaStore) GetPlacement(ctx context.Context, repo string) (int, error) {
	if _, err := s.GetRepo(ctx, repo); err != nil {
		return 0, err
	}
	var p placementRow
	err := s.orm.WithContext(ctx).Where("repo = ?", repo).Take(&p).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, nil // no row = cluster default
	}
	if err != nil {
		return 0, err
	}
	return p.Replicas, nil
}

func (s *SQLMetaStore) LocateObjects(ctx context.Context, repo string, oids []model.OID) (map[model.OID]ObjectLocation, error) {
	out := map[model.OID]ObjectLocation{}
	keys := make([]model.OID, 0, len(oids))
	seen := map[model.OID]bool{}
	for _, oid := range oids {
		if !seen[oid] {
			seen[oid] = true
			keys = append(keys, oid)
		}
	}
	for start := 0; start < len(keys); start += sqlChunk {
		end := start + sqlChunk
		if end > len(keys) {
			end = len(keys)
		}
		var rows []objectRow
		// A fresh chain per chunk: a reused chain would accumulate one
		// `oid IN` clause per iteration (the txq discipline, non-tx flavor).
		if err := s.orm.WithContext(ctx).Model(&objectRow{}).
			Where("repo = ?", repo).
			Where("oid IN ?", keys[start:end]).
			Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			out[model.OID(r.OID)] = ObjectLocation{PackOID: model.OID(r.PackOID), NodeID: r.NodeID}
		}
	}
	return out, nil
}

func (s *SQLMetaStore) Timeline(ctx context.Context, tl model.Timeline) (model.TimelineState, error) {
	var row timelineRow
	err := s.orm.WithContext(ctx).
		Where("repo = ? AND anchor = ? AND name = ?", tl.Repo, string(tl.Anchor), tl.Name).
		Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return model.TimelineState{}, ErrTimelineUnknown
	}
	if err != nil {
		return model.TimelineState{}, err
	}
	return model.TimelineState{Head: model.OID(row.Head), Base: model.OID(row.Base)}, nil
}

// CASHead runs the compare-and-set inside one write transaction — the
// linearization point for ref updates. SQLite: every BEGIN is IMMEDIATE
// (_txlock=immediate in the DSN), so the write lock precedes the read;
// MySQL/PostgreSQL: the row is locked with SELECT ... FOR UPDATE, and a lost
// insert race on a timeline that did not exist surfaces as the PK unique
// violation it is (translated to gorm.ErrDuplicatedKey).
func (s *SQLMetaStore) CASHead(ctx context.Context, tl model.Timeline, expected, next model.OID) error {
	expected = expected.NormalizeZero()
	next = next.NormalizeZero()
	return s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Fence probe inside the write transaction: a rename whose fence went in
		// after this CAS began cannot slip its flip in before COMMIT.
		if err := s.ormFenceReject(tx, tl.Repo); err != nil {
			return err
		}
		q := txq(tx).Model(&timelineRow{}).
			Where("repo = ? AND anchor = ? AND name = ?", tl.Repo, string(tl.Anchor), tl.Name)
		q = s.locked(q)
		var row timelineRow
		err := q.Take(&row).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			if expected != "" {
				mCASConflicts.With().Inc()
				return ErrNonFastForward // creating requires expected=zero
			}
			if next == "" {
				return nil // delete of a missing timeline is a no-op
			}
			err = txq(tx).Create(&timelineRow{
				Repo: tl.Repo, Anchor: string(tl.Anchor), Name: tl.Name, Head: string(next),
			}).Error
			if errors.Is(err, gorm.ErrDuplicatedKey) {
				mCASConflicts.With().Inc()
				return ErrNonFastForward // another writer created it first
			}
			return err
		}
		if err != nil {
			return err
		}
		if model.OID(row.Head).NormalizeZero() != expected {
			mCASConflicts.With().Inc()
			return ErrNonFastForward
		}
		if next == "" {
			// ref deletion: zeroing the head removes the timeline entry.
			return txq(tx).
				Where("repo = ? AND anchor = ? AND name = ?", tl.Repo, string(tl.Anchor), tl.Name).
				Delete(&timelineRow{}).Error
		}
		return txq(tx).Model(&timelineRow{}).
			Where("repo = ? AND anchor = ? AND name = ?", tl.Repo, string(tl.Anchor), tl.Name).
			Update("head", string(next)).Error
	})
}

func (s *SQLMetaStore) EnsureTimeline(ctx context.Context, tl model.Timeline, head, base model.OID) error {
	return s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.ormFenceReject(tx, tl.Repo); err != nil {
			return err
		}
		var one int
		switch err := txq(tx).Model(&timelineRow{}).Select("1").
			Where("repo = ? AND anchor = ? AND name = ?", tl.Repo, string(tl.Anchor), tl.Name).
			Limit(1).Row().Scan(&one); {
		case err == nil:
			return nil // already exists (incl. locally committed): don't overwrite
		case errors.Is(err, sql.ErrNoRows):
			return txq(tx).Create(&timelineRow{
				Repo: tl.Repo, Anchor: string(tl.Anchor), Name: tl.Name,
				Head: string(head), Base: string(base),
			}).Error
		default:
			return err
		}
	})
}

// SetTimelineBase advances an existing timeline's fork point (explicit-rebase
// bookkeeping, docs/design/data-model.md §12). RowsAffected distinguishes the unknown-timeline
// rejection across all three dialects.
func (s *SQLMetaStore) SetTimelineBase(ctx context.Context, tl model.Timeline, base model.OID) error {
	return s.orm.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := s.ormFenceReject(tx, tl.Repo); err != nil {
			return err
		}
		res := txq(tx).Model(&timelineRow{}).
			Where("repo = ? AND anchor = ? AND name = ?", tl.Repo, string(tl.Anchor), tl.Name).
			Update("base", string(base))
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrTimelineUnknown
		}
		return nil
	})
}

func (s *SQLMetaStore) ListTimelines(ctx context.Context, repo string, anchor model.AnchorPath) ([]model.Timeline, error) {
	var rows []timelineRow
	err := s.orm.WithContext(ctx).
		Where("repo = ? AND anchor = ?", repo, string(anchor)).
		Order("name").Find(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]model.Timeline, 0, len(rows))
	for _, r := range rows {
		out = append(out, model.Timeline{Repo: repo, Anchor: model.AnchorPath(r.Anchor), Name: r.Name})
	}
	return out, nil
}

func (s *SQLMetaStore) ListAllTimelines(ctx context.Context, repo string) ([]model.Timeline, error) {
	var rows []timelineRow
	err := s.orm.WithContext(ctx).
		Where("repo = ?", repo).
		Order("anchor, name").Find(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]model.Timeline, 0, len(rows))
	for _, r := range rows {
		out = append(out, model.Timeline{Repo: repo, Anchor: model.AnchorPath(r.Anchor), Name: r.Name})
	}
	return out, nil
}

func (s *SQLMetaStore) ListTimelineTips(ctx context.Context, repo string) ([]model.TimelineTip, error) {
	var rows []timelineRow
	err := s.orm.WithContext(ctx).
		Where("repo = ?", repo).
		Order("anchor, name").Find(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]model.TimelineTip, 0, len(rows))
	for _, r := range rows {
		out = append(out, model.TimelineTip{
			Timeline: model.Timeline{Repo: repo, Anchor: model.AnchorPath(r.Anchor), Name: r.Name},
			Head:     model.OID(r.Head),
			Base:     model.OID(r.Base),
		})
	}
	return out, nil
}

// ErrBackupUnsupported is Backup's refusal on a backend other than
// SQLite: its backups belong to the database's own tooling.
var ErrBackupUnsupported = errors.New("meta backup: backend is not SQLite, use the database's own backup tooling")

// ErrBackupExists is Backup's refusal to write over a path that is there
// already: a snapshot is never overwritten.
var ErrBackupExists = errors.New("meta backup: path already exists")

// Backup writes a consistent snapshot of a SQLite metadata database to path
// (VACUUM INTO — online, readers and the writer keep running). MySQL and
// PostgreSQL deployments take their backups with the database ecosystem's
// own tooling — that HA is theirs to provide (docs/storage/ha.md); Backup
// says so with ErrBackupUnsupported. A path that exists is refused with
// ErrBackupExists.
func (s *SQLMetaStore) Backup(path string) error {
	if s.d.name != "sqlite" {
		return fmt.Errorf("%w (%s)", ErrBackupUnsupported, s.d.name)
	}
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%w: %s", ErrBackupExists, path)
	}
	return s.orm.Exec("VACUUM INTO ?", path).Error
}
