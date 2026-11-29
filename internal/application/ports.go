package application

// Outbound ports of the application layer, each defined by its sole
// consumer (Go: interfaces belong to the consumer). The infrastructure
// adapters implement them — infrastructure/ai the model-call pair,
// infrastructure/persistence the data sources — and cmd/aihelpmed injects
// the implementations at the composition root.

import (
	"context"

	"github.com/HulnotHutu/dashscope-call/internal/domain/model"
)

// QuotaSnapshot is the data source port for the candidate list. It reads
// the quota tool's SQLite latest snapshot; infrastructure/persistence
// implements it (QuotaSnapshotRepo). An empty path, a missing file or an
// empty snapshot comes back as an error (the caller degrades to the
// current model).
type QuotaSnapshot interface {
	// ListModels returns Text type, remaining > 0, unexpired models, by
	// remaining descending.
	ListModels() ([]model.ModelInfo, error)
}

// ModelExecutor is the inference port: it runs one conversation call
// against Bailian compatible-mode. With stream=true deltas are forwarded
// to onDelta as they arrive (consumed by the /stream SSE endpoint).
// infrastructure/ai implements it over DashScope compatible-mode HTTP
// (AIClient).
type ModelExecutor interface {
	// Execute runs one inference call: returns the full answer; a
	// streaming failure returns the partial answer plus the error.
	Execute(ctx context.Context, modelName string, msgs []model.Message, stream bool, onDelta func(string)) (string, error)
}

// ProtectionProbe is the model protection probe port: it sniffs whether
// the free-tier (FreeTierOnly) protection of a model is already in effect
// and ensures it when not — free quota exhaustion then yields 403 instead
// of paid usage, so the account never produces billable consumption.
// infrastructure/ai implements it over the Bailian console gateway
// (ConsoleProtectionProbe: credentials -> CLI token -> batch task
// submit-and-poll loop).
type ProtectionProbe interface {
	// Probe 嗅探并确保模型的用完即停保护，返回终态判定（判定规则见
	// domain/model 的 InterpretProtectionOutcome）。系统性失效（凭证缺失、
	// token 无效）以 error 返回——调用方据此整体禁用探针；激活/轮询失败
	// 不经 error，而在 ProtectionOutcome.Err 中表达（调用方记 failed
	// 事件，不禁用）。
	Probe(ctx context.Context, modelName string) (model.ProtectionOutcome, error)
}
