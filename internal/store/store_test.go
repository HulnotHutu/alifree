package store

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/HulnotHutu/dashscope-call/internal/bailian"
)

func TestMain(m *testing.M) {
	// 默认把 legacyDir 指向空目录，避免测试读到用户真实的旧归档。
	empty, err := os.MkdirTemp("", "store-legacy-empty")
	if err != nil {
		panic(err)
	}
	old := legacyDir
	legacyDir = func() string { return empty }
	code := m.Run()
	legacyDir = old
	os.RemoveAll(empty)
	os.Exit(code)
}

func sampleSnapshot(fetchedAt string, withQuota int) *bailian.Snapshot {
	models := []bailian.ModelQuota{}
	if withQuota > 0 {
		models = append(models, bailian.ModelQuota{
			Model: "qwen3.8-max", Type: "Text",
			Remaining: 999668, Total: 1_000_000, RemainingPercent: 100, Expires: "2026-11-01",
		})
	}
	return &bailian.Snapshot{
		FetchedAt: fetchedAt,
		Source:    "src",
		Summary:   bailian.Summary{TotalModels: 365, WithQuota: withQuota},
		Models:    models,
	}
}

func TestOpenCreatesDBFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "quota.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("库文件未创建：%v", err)
	}
}

func TestSaveAndLatestRoundtrip(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "quota.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if _, _, err := s.Latest(); err == nil {
		t.Fatal("空库时 Latest 应报错")
	}

	id1, err := s.SaveSnapshot(sampleSnapshot("2026-10-17T00:26:11+08:00", 1))
	if err != nil {
		t.Fatal(err)
	}
	id2, err := s.SaveSnapshot(sampleSnapshot("2026-10-27T09:00:00+08:00", 0))
	if err != nil {
		t.Fatal(err)
	}
	if id2 <= id1 {
		t.Fatalf("快照 id 应递增：%d then %d", id1, id2)
	}

	gotID, snap, err := s.Latest()
	if err != nil {
		t.Fatal(err)
	}
	if gotID != id2 {
		t.Errorf("Latest = 快照 #%d, want #%d", gotID, id2)
	}
	if snap.FetchedAt != "2026-10-27T09:00:00+08:00" || snap.Summary.WithQuota != 0 {
		t.Errorf("最新快照内容不对：%+v", snap.Summary)
	}

	runs, err := s.History(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || runs[0].ID != id2 || runs[1].FetchedAt != "2026-10-17T00:26:11+08:00" {
		t.Errorf("History = %+v", runs)
	}
}

func TestLatestModelsSortedByRatio(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "quota.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	snap := sampleSnapshot("2026-10-27T09:00:00+08:00", 2)
	snap.Models = []bailian.ModelQuota{
		{Model: "b-full", Type: "Text", Remaining: 1_000_000, Total: 1_000_000, RemainingPercent: 100},
		{Model: "a-tight", Type: "Text", Remaining: 250_000, Total: 1_000_000, RemainingPercent: 25},
	}
	if _, err := s.SaveSnapshot(snap); err != nil {
		t.Fatal(err)
	}
	_, got, err := s.Latest()
	if err != nil {
		t.Fatal(err)
	}
	// 读取顺序应按剩余比例升序，与写入顺序无关。
	if got.Models[0].Model != "a-tight" || got.Models[1].Model != "b-full" {
		t.Errorf("排序不对：[0]=%s [1]=%s", got.Models[0].Model, got.Models[1].Model)
	}
}

func TestLegacyJSONMigration(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "free-quota-2026-10-17.json")
	os.WriteFile(legacy, []byte(`{
		"fetched_at": "2026-10-17T00:26:11+08:00",
		"source": "legacy",
		"summary": {"totalModels": 365, "withQuota": 1},
		"models": [{"model":"qwen3.8-max","type":"Text","remaining":999668.0,
			"total":1000000.0,"remainingPercent":100.0,"expires":"2026-11-01"}]
	}`), 0o644)

	orig := legacyDir
	legacyDir = func() string { return dir }
	defer func() { legacyDir = orig }()

	s, err := Open(filepath.Join(t.TempDir(), "quota.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, snap, err := s.Latest()
	if err != nil {
		t.Fatal(err)
	}
	if snap.Summary.TotalModels != 365 || snap.Models[0].Model != "qwen3.8-max" {
		t.Errorf("迁移数据不对：%+v", snap)
	}
	// 旧文件保留不动。
	if _, err := os.Stat(legacy); err != nil {
		t.Errorf("旧 JSON 应保留：%v", err)
	}

	// 重开不重复导入：id 不变、仍只有一份。
	s.Close()
	s2, err := Open(s.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	runs, err := s2.History(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].FetchedAt != "2026-10-17T00:26:11+08:00" {
		t.Errorf("重复迁移了：%+v", runs)
	}
}

func TestMigrationSkippedWhenDBHasData(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "free-quota-2026-01-01.json"),
		[]byte(`{"fetched_at":"2026-01-01T00:00:00+08:00","summary":{"totalModels":1,"withQuota":1},"models":[]}`), 0o644)

	orig := legacyDir
	legacyDir = func() string { return dir }
	defer func() { legacyDir = orig }()

	s, err := Open(filepath.Join(t.TempDir(), "quota.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.SaveSnapshot(sampleSnapshot("2026-10-27T09:00:00+08:00", 0)); err != nil {
		t.Fatal(err)
	}

	// 重开：库已有数据（首次打开迁入 1 条 + 手工保存 1 条），旧 JSON 不应再迁入。
	s.Close()
	s2, err := Open(s.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	runs, _ := s2.History(10)
	if len(runs) != 2 {
		t.Errorf("重开不应重复迁移，got %d 条", len(runs))
	}
}

// 保证 Save 保留快照自身的抓取时间（迁移场景依赖这一点）。
func TestSavePreservesFetchedAt(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "quota.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	want := time.Date(2026, 10, 17, 0, 26, 11, 0, time.FixedZone("", 8*3600)).Format(time.RFC3339)
	if _, err := s.SaveSnapshot(sampleSnapshot(want, 1)); err != nil {
		t.Fatal(err)
	}
	_, snap, _ := s.Latest()
	if snap.FetchedAt != want {
		t.Errorf("FetchedAt = %q, want %q", snap.FetchedAt, want)
	}
}

// legacyFixture 以旧版 Go 内联 DDL 的形态创建存量库：withFT 决定是否已含
// free_tier_only 列。两种形态都没有迁移台账。
func legacyFixture(t *testing.T, withFT bool) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "quota.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ftCol := ""
	if withFT {
		ftCol = ", free_tier_only INTEGER NOT NULL DEFAULT -1"
	}
	stmts := []string{
		`CREATE TABLE snapshots (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			fetched_at   TEXT NOT NULL,
			source       TEXT NOT NULL DEFAULT '',
			total_models INTEGER NOT NULL DEFAULT 0,
			with_quota   INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE model_quotas (
			id                INTEGER PRIMARY KEY AUTOINCREMENT,
			snapshot_id       INTEGER NOT NULL REFERENCES snapshots(id) ON DELETE CASCADE,
			model             TEXT NOT NULL,
			type              TEXT NOT NULL DEFAULT '-',
			remaining         REAL NOT NULL DEFAULT 0,
			total             REAL NOT NULL DEFAULT 0,
			remaining_percent REAL NOT NULL DEFAULT 0,
			expires           TEXT NOT NULL DEFAULT '-'` + ftCol + `
		)`,
		`INSERT INTO snapshots (fetched_at, source, total_models, with_quota)
		 VALUES ('2026-11-01T09:15:00+08:00', 'legacy', 365, 1)`,
		`INSERT INTO model_quotas (snapshot_id, model, type, remaining, total, remaining_percent, expires` +
			map[bool]string{true: ", free_tier_only"}[withFT] + `)
		 VALUES (1, 'qwen3.8-max', 'Text', 999668, 1000000, 100, '2026-11-01'` +
			map[bool]string{true: ", 1"}[withFT] + `)`,
	}
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// appliedVersions 读取指定库的迁移台账版本集合。
func appliedVersions(t *testing.T, path string) map[int]bool {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[int]bool{}
	for rows.Next() {
		var v int
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out[v] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestMigrationsLegacyBaseline：旧版内联 DDL 创建的库（已含 free_tier_only
// 列、无台账）打开时应基线入账（1、2 视为已应用），不重复 ALTER、旧数据完好。
func TestMigrationsLegacyBaseline(t *testing.T) {
	path := legacyFixture(t, true)
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := appliedVersions(t, path)
	if !got[1] || !got[2] {
		t.Fatalf("存量库基线应记 1、2 已应用，实际 %v", got)
	}
	_, snap, err := s.Latest()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Models) != 1 || snap.Models[0].Model != "qwen3.8-max" {
		t.Fatalf("存量数据应完好：%+v", snap.Models)
	}
}

// TestMigrationsLegacyWithoutFreeTierColumn：更老的库（无台账、无该列）
// 打开时补跑 0002 加列，旧数据与新写入均正常。
func TestMigrationsLegacyWithoutFreeTierColumn(t *testing.T) {
	path := legacyFixture(t, false)
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := appliedVersions(t, path)
	if !got[1] || !got[2] {
		t.Fatalf("应补跑 0002 并记 1、2 已应用，实际 %v", got)
	}
	if _, err := s.SaveSnapshot(sampleSnapshot("2026-11-02T09:15:00+08:00", 1)); err != nil {
		t.Fatalf("新快照写入失败（free_tier_only 列缺失即暴露）：%v", err)
	}
}
