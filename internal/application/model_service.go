package application

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/HulnotHutu/dashscope-call/internal/config"
	"github.com/HulnotHutu/dashscope-call/internal/domain/job"
	"github.com/HulnotHutu/dashscope-call/internal/domain/model"
)

// candidateSelector is the model selection collaborator: it reads the
// quota snapshot (degradation events on failure) and applies the
// Candidates policy to build the ordered list. Eligibility filtering is
// deliberately not done here — the attempt loop asks the policy.
type candidateSelector struct {
	snap      QuotaSnapshot
	autoModel bool
}

// Select builds the ordered candidate list for a call starting at current.
// A missing, unreadable or empty snapshot degrades to the current model
// alone (with the degradation event). It also returns the snapshot list it
// read, so the eligibility policy can judge candidates against it.
func (s candidateSelector) Select(ctx context.Context, current string) (candidates []string, avail []model.ModelInfo) {
	l := jobLog(ctx)
	if !s.autoModel {
		return []string{current}, nil
	}
	avail, err := s.snap.ListModels()
	switch {
	case err != nil:
		l.Warn("quota snapshot unavailable, failover degraded to current model", "err", err)
		return []string{current}, nil
	case len(avail) == 0:
		l.Warn("quota snapshot has no available model, failover degraded to current model")
		return []string{current}, nil
	}
	return model.Candidates(current, avail), avail
}

// selectionPolicy is the eligibility collaborator: it decides whether a
// candidate may be attempted, based on this call's snapshot list.
type selectionPolicy struct{}

// Eligible reports whether the candidate is in this call's snapshot list.
// A missing or empty list trusts the current model (degraded mode must
// not block the call).
func (selectionPolicy) Eligible(cand string, avail []model.ModelInfo) bool {
	return model.Eligible(cand, avail)
}

// failoverPolicy is the failure disposition collaborator: it decides
// whether a failed attempt moves to the next candidate.
type failoverPolicy struct{}

// ShouldFailover applies the DispositionOf decision table: auth errors
// and cancellation stop the chain, delivered stream output stops it,
// anything else moves to the next candidate.
func (failoverPolicy) ShouldFailover(err error, ctxErr error, delivered bool) bool {
	return model.DispositionOf(err, ctxErr, delivered) == model.TryNext
}

// ModelService coordinates model calls. It owns the current model and
// system prompt state, switches models with availability validation, and
// runs the call flow through three collaborators — selector (candidate
// list), policy (eligibility), failoverPolicy (disposition) — on top of
// the ModelExecutor port. Account protection (Probe) rides on model
// activation.
type ModelService struct {
	cfg *config.Config

	exec           ModelExecutor
	snap           QuotaSnapshot
	probe          ProtectionProbe
	selector       candidateSelector
	policy         selectionPolicy
	failoverPolicy failoverPolicy

	mu      sync.Mutex
	current string
	prompt  string

	probeMu    sync.Mutex
	probeReady bool
	probeErr   error
	probeDone  map[string]bool
}

// NewModelService builds the service; exec/snap/probe are the
// infrastructure ports (probe is nil when AutoFreeTier is off — every
// trigger short-circuits safely).
func NewModelService(cfg *config.Config, exec ModelExecutor, snap QuotaSnapshot, probe ProtectionProbe) *ModelService {
	return &ModelService{
		cfg:       cfg,
		exec:      exec,
		snap:      snap,
		probe:     probe,
		selector:  candidateSelector{snap: snap, autoModel: cfg.AutoModel},
		current:   cfg.Model,
		prompt:    cfg.SystemPrompt,
		probeDone: map[string]bool{},
	}
}

// Current returns the effective model (switchable via PUT /model, migrated
// automatically after a successful failover).
func (s *ModelService) Current() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.current
}

// Prompt returns the effective system prompt (switchable via /prompt;
// empty means no system message is sent).
func (s *ModelService) Prompt() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.prompt
}

// SetPrompt replaces the system prompt; an empty string clears it.
// In-memory semantics: a daemon restart falls back to config.yaml.
func (s *ModelService) SetPrompt(p string) {
	s.mu.Lock()
	s.prompt = p
	s.mu.Unlock()
	slog.Info("prompt updated", "prompt_chars", len([]rune(p)))
}

// ListModels forwards the snapshot data source: the Text models with
// quota left, unexpired, by remaining descending.
func (s *ModelService) ListModels() ([]model.ModelInfo, error) {
	return s.snap.ListModels()
}

// Switch implements the PUT /model rule: the target must be in the quota
// available list; on success the current model migrates and protection
// probing is triggered. Returns the snapshot list so the controller can
// build success and failure responses from the same data.
func (s *ModelService) Switch(target string) ([]model.ModelInfo, error) {
	avail, err := s.snap.ListModels()
	if err != nil {
		return nil, err
	}
	usable := false
	for _, m := range avail {
		if m.Model == target {
			usable = true
			break
		}
	}
	if !usable {
		slog.Warn("model switch rejected", "model", target)
		return avail, fmt.Errorf("model not in available Text list: %s", target)
	}
	s.SetCurrent(target)
	slog.Info("model switched", "model", target)
	return avail, nil
}

// SetCurrent migrates the current model and triggers the protection
// probe.
func (s *ModelService) SetCurrent(m string) {
	s.mu.Lock()
	s.current = m
	s.mu.Unlock()
	s.OnModelActivated(m)
}

// ---- Execute: 模型调用 ----

// ExecutionResult is the outcome of one model call: the model actually
// used and the answer, or the last upstream error verbatim (never
// swallowed). Attempts and total duration live in the attempt events, not
// here — fields are added only when a consumer really needs them.
type ExecutionResult struct {
	Model  string // 实际使用的模型（最后一次尝试）
	Answer string // 答案（失败时为已收到的部分，可为空）
	Err    error  // 失败原因（nil = 成功）
}

// Execute runs one model call for a job: Select picks the candidate list,
// every candidate is checked for eligibility, then executed; the failover
// policy decides whether a failure moves to the next candidate. Returns
// the model actually used and the answer; when every candidate fails, the
// last upstream error is returned verbatim (never swallowed). With
// stream=true deltas are pushed to streamCh as they arrive; once a delta
// has been delivered the chain cannot switch models anymore (terminal
// output cannot be recalled), returning the partial answer plus the error.
func (s *ModelService) Execute(ctx context.Context, j *job.Job, onDelta func(string)) ExecutionResult {
	l := jobLog(ctx)
	modelUsed := s.Current()
	candidates, avail := s.selector.Select(ctx, modelUsed)

	msgs := job.BuildMessages(s.Prompt(), j.Question)
	sent := false
	var lastErr error
	for _, cand := range candidates {
		if !s.policy.Eligible(cand, avail) {
			if cand == modelUsed {
				// resource awareness: the current model is not in the
				// snapshot list — this switch has no failed call, the
				// reason is only expressible here
				l.Warn("model unavailable, starting from best candidate",
					"model", modelUsed, "reason", "not in available quota snapshot")
			}
			continue
		}

		start := time.Now()
		attrs := []any{"model", cand, "workspace", s.cfg.WorkspaceID}
		if j.Stream {
			attrs = append(attrs, "stream", true)
		}
		attrs = append(attrs, "turns", len(msgs))
		l.Debug("api attempt started", attrs...)
		ans, aerr := s.exec.Execute(ctx, cand, msgs, j.Stream, func(delta string) {
			sent = true // 增量已产出（是否成功入队由 select 决定）
			if onDelta != nil {
				onDelta(delta)
			}
		})
		if aerr == nil {
			l.Info("api attempt done", "model", cand, "duration_ms", time.Since(start).Milliseconds(), "answer_chars", len([]rune(ans)))
			if cand != modelUsed {
				s.SetCurrent(cand)
				l.Info("model failover", "from", modelUsed, "to", cand)
			}
			// conversation：完整对话的唯一持久痕迹（system、各轮、回答）
			turns := make([]map[string]string, 0, len(msgs)+1)
			for _, m := range msgs {
				turns = append(turns, map[string]string{"role": m.Role, "content": m.Content})
			}
			turns = append(turns, map[string]string{"role": "assistant", "content": ans})
			l.Info("conversation", "model", cand, "turns", turns)
			return ExecutionResult{Model: cand, Answer: ans}
		}
		l.Error("api attempt failed", "model", cand, "duration_ms", time.Since(start).Milliseconds(), "err", aerr)
		// 认证类错误换候选必复现；用户取消不应继续；流式增量已推送不可重试
		if !s.failoverPolicy.ShouldFailover(aerr, ctx.Err(), sent) {
			return ExecutionResult{Model: cand, Answer: ans, Err: aerr}
		}
		lastErr = aerr
		l.Warn("model failed, failover to next candidate", "model", cand, "err", aerr)
	}
	return ExecutionResult{Model: modelUsed, Err: lastErr}
}

// ---- Probe：模型探测 ----

// OnModelActivated triggers the probe for "model became current": startup
// calls it once for the configured model; Switch and failover's SetCurrent
// reach it internally as well.
func (s *ModelService) OnModelActivated(modelName string) {
	if s.probe == nil {
		return // AutoFreeTier 关闭
	}
	s.probeMu.Lock()
	if s.probeDone[modelName] {
		s.probeMu.Unlock()
		return
	}
	s.probeDone[modelName] = true
	s.probeMu.Unlock()
	go s.Probe(modelName)
}

// Probe sniffs the current model's free-tier protection and records the
// outcome three ways — confirmed (the terminal list confirms it), failed
// (the list rejects it, or the call fails), submitted (the list is absent
// — only "task accepted" can be claimed). A systematic failure
// (credentials, token) sticks in probeErr and disables the probe once for
// the process lifetime.
func (s *ModelService) Probe(modelName string) {
	s.probeMu.Lock()
	if s.probeReady {
		s.probeMu.Unlock()
		return
	}
	if s.probeErr != nil {
		s.probeMu.Unlock()
		return
	}
	s.probeMu.Unlock()

	out, err := s.probe.Probe(context.Background(), modelName)
	s.probeMu.Lock()
	if err != nil {
		s.probeErr = err
		s.probeMu.Unlock()
		slog.Warn("freetier hook disabled", "reason", err.Error())
		return
	}
	s.probeReady = true
	s.probeMu.Unlock()

	if out.Err != nil {
		slog.Warn("freetier activation failed", "model", modelName, "err", out.Err)
		return
	}
	if out.Confirmed {
		slog.Info("freetier activation confirmed", "model", modelName)
		return
	}
	if out.Known {
		slog.Warn("freetier activation failed", "model", modelName,
			"reason", "model not confirmed by upstream terminal state", "resp", rawJSON(out.Raw))
		return
	}
	// 终态载荷没带成员名单：只能如实记录"任务被接受"，不宣称生效
	slog.Info("freetier activation submitted", "model", modelName, "resp", rawJSON(out.Raw))
}

// rawJSON 让 slog 的 JSONHandler 把上游 JSON 载荷作为嵌套对象原样嵌入，
// 而不是字符串转义（字段传 string 时引号按规范必须转义）。json.Marshal
// 同时压平上游的缩进空白，保证一行事件；非 JSON 内容降级为截断字符串。
type rawJSON json.RawMessage

func (r rawJSON) MarshalJSON() ([]byte, error) {
	if !json.Valid(r) {
		return json.Marshal(truncate(string(r), 200))
	}
	return json.Marshal(json.RawMessage(r))
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}
