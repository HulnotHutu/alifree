package model

import (
	"encoding/json"
	"strings"
)

// Candidates builds the ordered candidate list for one call (model
// selection policy): the current model leads, the rest follow by
// remaining quota descending. Eligibility is NOT decided here — the
// Eligible policy checks each candidate in the attempt loop, and the
// degraded "trust the current model" semantics live there too.
func Candidates(current string, avail []ModelInfo) []string {
	cands := []string{current}
	for _, m := range avail {
		if m.Model != current {
			cands = append(cands, m.Model)
		}
	}
	return cands
}

// Eligible is the model eligibility policy: the model must be in this
// call's quota snapshot list. A missing or empty list returns true —
// degraded mode trusts the current model (an unreadable snapshot must not
// block the call).
func Eligible(model string, avail []ModelInfo) bool {
	if len(avail) == 0 {
		return true // 快照缺失/为空：降级信任当前模型
	}
	for _, m := range avail {
		if m.Model == model {
			return true
		}
	}
	return false
}

// Disposition is the disposition of one failed attempt (the decision
// table as data; see DispositionOf).
type Disposition int

const (
	// TryNext TryNext：其余模型级错误（额度耗尽、模型不存在、不支持 chat 等）——
	// 切换下一个候选重试。
	TryNext Disposition = iota
	// StopFailover StopFailover：认证类错误（换任何候选必复现）或用户取消（已无意义）——
	// 终止切换。
	StopFailover
	// StopDelivered StopDelivered：流式增量已推送——输出无法回收，终止切换。
	StopDelivered
)

// AuthErr reports whether是否属于「换模型无济于事」的认证类：Key 无效/无权限。
func AuthErr(err error) bool {
	s := err.Error()
	for _, code := range []string{"InvalidApiKey", "InvalidAccessKeyId", "NoPermission"} {
		if strings.Contains(s, code) {
			return true
		}
	}
	return false
}

// DispositionOf is the failure disposition decision table: auth errors
// and cancellation are pointless to retry with another model
// (StopFailover); delivered stream output cannot be recovered
// (StopDelivered); any other model-level error moves to the next
// candidate (TryNext). ctxErr is ctx.Err() (normally nil).
func DispositionOf(err error, ctxErr error, delivered bool) Disposition {
	if AuthErr(err) || ctxErr != nil {
		return StopFailover
	}
	if delivered {
		return StopDelivered
	}
	return TryNext
}

// ProtectionOutcome is the terminal-state verdict of one protection
// probe run.
type ProtectionOutcome struct {
	// Confirmed：successModels 名单明确包含该模型——保护已生效。
	Confirmed bool
	// Known：终态载荷携带成员名单。false = 名单缺席，只能确认"任务被
	// 接受"，不得宣称生效。
	Known bool
	// Err：激活/轮询失败原因（非系统性失效——调用方记 failed 事件，
	// 不禁用探针）。与 Confirmed/Known 互斥。
	Err error
	// Raw：上游终态载荷原样（由适配器填入，仅供审计日志；域逻辑不
	// 解读线格式）。
	Raw json.RawMessage
}

// ProtectionTerminal is the parsed model membership of the upstream
// protection terminal state. A nil slice means the list is absent from
// the payload; a non-nil empty list means the list is present and empty.
// infrastructure/ai parses the JSON wire format into this neutral shape —
// the domain interprets it without knowing the wire format.
type ProtectionTerminal struct {
	// SuccessModels：终态名单确认已生效的模型。
	SuccessModels []string
	// FailureModels：终态名单明确拒绝的模型（上游 failureModelId，
	// 由适配器展平为模型 id）。
	FailureModels []string
}

// InterpretProtectionOutcome is the protection verdict policy: it
// interprets the parsed terminal-state membership. FailureModels
// containing the model means not confirmed; SuccessModels containing it
// means confirmed; lists present without the model mean explicitly not
// confirmed; both lists absent means undecidable (Known=false).
func InterpretProtectionOutcome(t ProtectionTerminal, modelName string) ProtectionOutcome {
	out := ProtectionOutcome{}
	if t.FailureModels != nil {
		out.Known = true
		for _, f := range t.FailureModels {
			if f == modelName {
				return out // Confirmed=false：名单明确拒绝
			}
		}
	}
	if t.SuccessModels != nil {
		out.Known = true
		for _, m := range t.SuccessModels {
			if m == modelName {
				out.Confirmed = true
				return out
			}
		}
	}
	return out
}
