package aihelpme

import (
	"context"
	"log/slog"
	"strings"
)

// authErr 判断错误是否属于「换模型无济于事」的认证类：Key 无效/无权限。
// 这类错误换任何候选都会复现，直接终止 failover。
func authErr(err error) bool {
	s := err.Error()
	for _, code := range []string{"InvalidApiKey", "InvalidAccessKeyId", "NoPermission"} {
		if strings.Contains(s, code) {
			return true
		}
	}
	return false
}

// callWithFailover 带资源感知与失败转移地调用模型（daemon 的统一外部调用入口）。
//
// 资源感知：可用候选来自 quota 库（剩余 > 0 且未过期，按剩余降序）——当前模型
// 不在候选里（已耗尽/过期/下线）时直接从最优候选开始，避免一次注定失败的调用。
// 失败转移：任何模型级错误（额度耗尽、模型不存在、不支持 chat 等）都自动切换
// 下一个候选重试——快照类型归并不精确，"Text" 里混有不支持 chat 的模型，只有
// 认证类错误（换模型必复现）与用户取消才终止切换。成功后把 daemon 当前模型
// 切到实际使用的那个（后续任务延续）。
// streamCh 非 nil 时（流式任务）增量实时推送；一旦有增量发出就不再重试
// （终端输出无法回收），返回已收到的部分加错误。
func (d *Daemon) callWithFailover(ctx context.Context, streamCh chan string, stream bool, msgs []message) (answer, model string, err error) {
	model = d.currentModel()
	cands := []string{model}
	if d.cfg.AutoModel {
		if avail, aerr := AvailableTextModels(d.cfg.QuotaDB); aerr == nil && len(avail) > 0 {
			inList := false
			for _, m := range avail {
				if m.Model == model {
					inList = true
					break
				}
			}
			if !inList {
				cands = cands[:0] // 资源感知：当前模型已不可用，直接用最优候选
			}
			for _, m := range avail {
				if m.Model != model {
					cands = append(cands, m.Model)
				}
			}
		}
	}
	sent := false
	var lastErr error
	for _, cand := range cands {
		onDelta := func(delta string) {
			sent = true
			if streamCh != nil {
				select {
				case streamCh <- delta:
				default:
				}
			}
		}
		if stream {
			answer, err = chatCompletionStream(ctx, d.cfg, cand, msgs, onDelta)
		} else {
			answer, err = chatCompletion(ctx, d.cfg, cand, msgs)
		}
		if err == nil {
			if cand != model {
				d.setModel(cand)
				slog.Info("model failover", "from", model, "to", cand)
			}
			return answer, cand, nil
		}
		// 认证类错误换候选必复现；用户取消不应继续。二者终止切换。
		if authErr(err) || ctx.Err() != nil {
			return answer, cand, err
		}
		if stream && sent {
			return answer, cand, err // 增量已推给终端，无法干净重试
		}
		lastErr = err
		answer = ""
		slog.Warn("model failed, failover to next candidate", "model", cand, "err", err)
	}
	return "", model, lastErr
}
