package persistence

import (
	"fmt"
	"sort"
	"time"

	"github.com/HulnotHutu/dashscope-call/internal/application"
	"github.com/HulnotHutu/dashscope-call/internal/domain/model"
	"github.com/HulnotHutu/dashscope-call/internal/store"
)

// QuotaSnapshotRepo 实现候选名单的数据源端口（application.QuotaSnapshot，
// 消费方定义）：数据来自 quota 工具的 SQLite 最新快照
// （quota fetch --save / cron 刷新后即生效）。
type QuotaSnapshotRepo struct {
	DBPath string
}

// NewQuotaSnapshotRepo 构造快照数据源；DBPath 为空时 Available 返回错误
// （调用方降级为单模型）。
func NewQuotaSnapshotRepo(dbPath string) *QuotaSnapshotRepo {
	return &QuotaSnapshotRepo{DBPath: dbPath}
}

// Available 返回 Text 类型、剩余额度 > 0 且未过期的模型，按剩余降序。
// 空路径、文件缺失或空快照以错误返回，由调用方呈现。
func (r *QuotaSnapshotRepo) ListModels() ([]model.ModelInfo, error) {
	if r.DBPath == "" {
		return nil, fmt.Errorf("quota_db not configured (config.yaml), cannot read available models")
	}
	st, err := store.Open(r.DBPath)
	if err != nil {
		return nil, err
	}
	defer st.Close()
	_, snap, err := st.Latest()
	if err != nil {
		return nil, fmt.Errorf("read latest snapshot failed (%s): %w", r.DBPath, err)
	}
	var out []model.ModelInfo
	for _, m := range snap.Models {
		// "Text" 是 bailian 类型归一化后的取值（types.go 的映射表）
		if m.Type != "Text" || m.Remaining <= 0 {
			continue
		}
		// 过期过滤：expires 能解析为日期且早于今天则排除（"-" 等无法解析的保留）
		if t, err := time.Parse("2006-01-02", m.Expires); err == nil && t.Before(time.Now()) {
			continue
		}
		out = append(out, model.ModelInfo{
			Model:     m.Model,
			Remaining: m.Remaining,
			Total:     m.Total,
			Expires:   m.Expires,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Remaining > out[j].Remaining })
	return out, nil
}

// compile-time port conformance check.
var _ application.QuotaSnapshot = (*QuotaSnapshotRepo)(nil)
