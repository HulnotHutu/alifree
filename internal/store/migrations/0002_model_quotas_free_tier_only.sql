-- 0002_model_quotas_free_tier_only.sql：为旧库补 free_tier_only 列
-- （-1 未知 / 0 未开启 / 1 开启）。由迁移台账保证只执行一次。
ALTER TABLE model_quotas ADD COLUMN free_tier_only INTEGER NOT NULL DEFAULT -1;
