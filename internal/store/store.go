// Package store 管理额度快照的 SQLite 存储。
//
// 库文件默认在项目内 data/quota.db（--db / BAILIAN_DB 可改），WAL 模式；
// schema 由 migrations/*.sql 管理（Open 时按版本台账 schema_migrations
// 顺序执行，存量库走基线判定）；首次打开时会把旧版 JSON 归档
// （~/.local/share/bailian-quota/free-quota-*.json）一次性迁移进来，
// 旧文件保留不动。
package store

import (
	"database/sql"
	"embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	_ "modernc.org/sqlite" // 注册 database/sql 驱动 "sqlite"

	"github.com/HulnotHutu/dashscope-call/internal/bailian"
)

// 数据库初始化（DDL）从 Go 代码分离：全部 schema 定义在 migrations/*.sql，
// Open 时按版本号顺序执行，台账记录于 schema_migrations 表。
//
//go:embed migrations/*.sql
var migrationsFS embed.FS

const dbFileName = "quota.db"

// legacyDir 返回旧版 JSON 归档目录，仅用于一次性迁移；测试中可替换。
var legacyDir = func() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "bailian-quota")
}

// Store 是 SQLite 存储句柄。
type Store struct {
	db     *sql.DB
	DBPath string
}

// Open 打开（必要时创建）SQLite 库并确保 schema 就绪。
func Open(path string) (*Store, error) {
	if path == "" {
		return nil, fmt.Errorf("database path is empty")
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	dsn := "file:" + path +
		"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // 本地单写者场景，规避并发写锁竞争
	s := &Store{db: db, DBPath: path}
	if err := s.Migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("init schema failed: %w", err)
	}
	if err := s.ImportLegacyJSON(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// Close 关闭数据库连接。
func (s *Store) Close() error { return s.db.Close() }

// Migrate applies the embedded SQL 迁移：DDL 全部位于 migrations/*.sql（与 Go 代码
// 分离），已应用版本记录于 schema_migrations 台账，按版本号顺序补跑缺失项。
//
// 存量库基线：由旧版 Go 内联 DDL 创建的库没有台账——按实际结构判定
// 0001（snapshots 表存在即视为已应用）与 0002（free_tier_only 列存在即视为
// 已应用，否则补跑 ALTER），保证任何历史形态的库都能无损升级。
func (s *Store) Migrate() error {
	created, err := s.EnsureSchemaMigrations()
	if err != nil {
		return err
	}
	applied := map[int]bool{}
	if !created { // 台账已存在：读取已应用版本；新建台账时为空集，走基线判定
		rows, err := s.db.Query(`SELECT version FROM schema_migrations`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var v int
			if err := rows.Scan(&v); err != nil {
				return err
			}
			applied[v] = true
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	if created {
		hasSnapshots, err := s.TableExists("snapshots")
		if err != nil {
			return err
		}
		if hasSnapshots {
			applied[1] = true
			hasFT, err := s.ColumnExists("model_quotas", "free_tier_only")
			if err != nil {
				return err
			}
			if hasFT {
				applied[2] = true
			}
		}
		// 基线判定结果写入台账：后续打开直接读台账，不再重复判定
		for v := range applied {
			if _, err := s.db.Exec(`INSERT INTO schema_migrations (version) VALUES (?)`, v); err != nil {
				return err
			}
		}
	}

	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		version, err := MigrationVersion(entry.Name())
		if err != nil {
			return err
		}
		if applied[version] {
			continue
		}
		sqlBytes, err := migrationsFS.ReadFile("migrations/" + entry.Name())
		if err != nil {
			return err
		}
		// 单个迁移与其台账记录同事务：失败不产生半应用的迁移
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(string(sqlBytes)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s failed: %w", entry.Name(), err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations (version) VALUES (?)`, version); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// EnsureSchemaMigrations creates the ledger table；返回 created=本次新建——新建即
// 意味着库由旧版内联 DDL 创建（或全新），需要基线判定。
func (s *Store) EnsureSchemaMigrations() (created bool, err error) {
	exists, err := s.TableExists("schema_migrations")
	if err != nil || exists {
		return false, err // 台账已存在：非本次新建，直接读取已应用版本
	}
	_, err = s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL DEFAULT (datetime('now'))
	)`)
	return true, err
}

// TableExists reports whether a table exists.
func (s *Store) TableExists(name string) (bool, error) {
	var n int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, name,
	).Scan(&n)
	return n > 0, err
}

// ColumnExists reports whether a column exists（存量库基线判定用）。
func (s *Store) ColumnExists(table, column string) (bool, error) {
	rows, err := s.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

// MigrationVersion parses the version from（0001_init.sql → 1）。
func MigrationVersion(name string) (int, error) {
	base := strings.TrimSuffix(name, filepath.Ext(name))
	v, err := strconv.Atoi(strings.SplitN(base, "_", 2)[0])
	if err != nil {
		return 0, fmt.Errorf("migration filename must start with a numeric version prefix: %s", name)
	}
	return v, nil
}

// SaveSnapshot 写入一份快照，返回快照 id。快照按抓取时点入库，保留完整历史。
func (s *Store) SaveSnapshot(snap *bailian.Snapshot) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	res, err := tx.Exec(
		`INSERT INTO snapshots (fetched_at, source, total_models, with_quota) VALUES (?, ?, ?, ?)`,
		snap.FetchedAt, snap.Source, snap.Summary.TotalModels, snap.Summary.WithQuota,
	)
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	for _, m := range snap.Models {
		ft := -1 // 未知
		if m.FreeTierOnly != nil {
			ft = 0
			if *m.FreeTierOnly {
				ft = 1
			}
		}
		if _, err := tx.Exec(
			`INSERT INTO model_quotas
				(snapshot_id, model, type, remaining, total, remaining_percent, expires, free_tier_only)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			id, m.Model, m.Type, m.Remaining, m.Total, m.RemainingPercent, m.Expires, ft,
		); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

// Latest 返回最新一份快照（模型按剩余比例升序）。
func (s *Store) Latest() (int64, *bailian.Snapshot, error) {
	var (
		id        int64
		fetchedAt string
		source    string
		total     int
		withQuota int
	)
	err := s.db.QueryRow(
		`SELECT id, fetched_at, source, total_models, with_quota
		 FROM snapshots ORDER BY id DESC LIMIT 1`,
	).Scan(&id, &fetchedAt, &source, &total, &withQuota)
	if err == sql.ErrNoRows {
		return 0, nil, fmt.Errorf("no snapshots in database %s", s.DBPath)
	}
	if err != nil {
		return 0, nil, err
	}

	rows, err := s.db.Query(
		`SELECT model, type, remaining, total, remaining_percent, expires, free_tier_only
		 FROM model_quotas WHERE snapshot_id = ?
		 ORDER BY remaining_percent ASC, model ASC`, id,
	)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()

	snap := &bailian.Snapshot{
		FetchedAt: fetchedAt,
		Source:    source,
		Summary:   bailian.Summary{TotalModels: total, WithQuota: withQuota},
		Models:    []bailian.ModelQuota{},
	}
	for rows.Next() {
		var m bailian.ModelQuota
		var ft int
		if err := rows.Scan(&m.Model, &m.Type, &m.Remaining, &m.Total,
			&m.RemainingPercent, &m.Expires, &ft); err != nil {
			return 0, nil, err
		}
		if ft == 0 || ft == 1 {
			v := ft == 1
			m.FreeTierOnly = &v
		}
		snap.Models = append(snap.Models, m)
	}
	return id, snap, rows.Err()
}

// RunInfo 是一次抓取的摘要记录。
type RunInfo struct {
	ID          int64  `json:"id"`
	FetchedAt   string `json:"fetchedAt"`
	TotalModels int    `json:"totalModels"`
	WithQuota   int    `json:"withQuota"`
}

// History 返回最近 limit 次抓取记录（新的在前）。
func (s *Store) History(limit int) ([]RunInfo, error) {
	rows, err := s.db.Query(
		`SELECT id, fetched_at, total_models, with_quota
		 FROM snapshots ORDER BY id DESC LIMIT ?`, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var runs []RunInfo
	for rows.Next() {
		var r RunInfo
		if err := rows.Scan(&r.ID, &r.FetchedAt, &r.TotalModels, &r.WithQuota); err != nil {
			return nil, err
		}
		runs = append(runs, r)
	}
	return runs, rows.Err()
}

// ImportLegacyJSON 把旧版 free-quota-*.json 迁移进库：仅当表为空时执行，
// 同 fetched_at 跳过（幂等），旧文件保留不动。
func (s *Store) ImportLegacyJSON() error {
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM snapshots`).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	dir := legacyDir()
	if dir == "" {
		return nil
	}
	matches, _ := filepath.Glob(filepath.Join(dir, "free-quota-*.json"))
	if len(matches) == 0 {
		return nil
	}
	sort.Strings(matches)

	imported := 0
	for _, path := range matches {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var snap bailian.Snapshot
		if json.Unmarshal(data, &snap) != nil || snap.FetchedAt == "" {
			continue
		}
		var exists int
		if err := s.db.QueryRow(
			`SELECT COUNT(*) FROM snapshots WHERE fetched_at = ?`, snap.FetchedAt,
		).Scan(&exists); err != nil {
			return err
		}
		if exists > 0 {
			continue
		}
		if _, err := s.SaveSnapshot(&snap); err != nil {
			return fmt.Errorf("migration %s failed: %w", path, err)
		}
		imported++
	}
	if imported > 0 {
		fmt.Fprintf(os.Stderr, "已从旧版 JSON 归档迁移 %d 份快照（来源 %s，旧文件保留）\n", imported, dir)
	}
	return nil
}
