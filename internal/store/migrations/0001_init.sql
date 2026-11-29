-- 0001_init.sql：额度快照库的初始 schema（从 Go 内联 DDL 分离）。
CREATE TABLE IF NOT EXISTS snapshots (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	fetched_at   TEXT NOT NULL,
	source       TEXT NOT NULL DEFAULT '',
	total_models INTEGER NOT NULL DEFAULT 0,
	with_quota   INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS model_quotas (
	id                INTEGER PRIMARY KEY AUTOINCREMENT,
	snapshot_id       INTEGER NOT NULL REFERENCES snapshots(id) ON DELETE CASCADE,
	model             TEXT NOT NULL,
	type              TEXT NOT NULL DEFAULT '-',
	remaining         REAL NOT NULL DEFAULT 0,
	total             REAL NOT NULL DEFAULT 0,
	remaining_percent REAL NOT NULL DEFAULT 0,
	expires           TEXT NOT NULL DEFAULT '-'
);

CREATE INDEX IF NOT EXISTS idx_model_quotas_snapshot ON model_quotas(snapshot_id);
CREATE INDEX IF NOT EXISTS idx_model_quotas_model    ON model_quotas(model);
CREATE INDEX IF NOT EXISTS idx_snapshots_fetched_at  ON snapshots(fetched_at);
