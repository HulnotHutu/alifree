package aihelpme

import (
	"bufio"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/HulnotHutu/dashscope-call/internal/bailian"
)

// freetierHook 在模型成为当前模型时，自动为其开启「用完即停」（FreeTierOnly）：
// 免费额度用尽即 403 拒绝、不转按量付费——模型 failover 切换到新模型后，
// 账户永远不会产生付费用量。
//
// 依赖 quota 工具的 AK/SK（环境变量 ALIBABA_CLOUD_ACCESS_KEY_ID/SECRET，
// 或 ~/.config/bailian-quota.env 同名键）换取 CLI token 后走控制台网关。
// 凭证缺失或 token 获取失败时警告一次并整体禁用，不影响 daemon 本体。
// 写入接口是批量异步任务模式（返回 taskId），本 hook 只提交不轮询；
// 对已开启的模型重复提交无害。同一模型在本进程生命周期内只提交一次。
type freetierHook struct {
	cfg   *Config
	mu    sync.Mutex
	cl    *bailian.Client
	tok   string
	ready bool
	dErr  error
	done  map[string]bool
}

func newFreeTierHook(cfg *Config) *freetierHook {
	return &freetierHook{cfg: cfg, done: map[string]bool{}}
}

// ensureClient 惰性加载凭证并换取 CLI token；失败则永久禁用并告警一次。
func (h *freetierHook) ensureClient() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ready {
		return true
	}
	if h.dErr != nil {
		return false
	}
	ak, sk, sts, err := h.loadCredentials()
	if err != nil {
		h.dErr = err
		slog.Warn("freetier hook disabled", "reason", err.Error())
		return false
	}
	cl := bailian.NewClient(ak, sk, sts)
	tok, err := cl.GenerateCLIToken(context.Background())
	if err != nil {
		h.dErr = err
		slog.Warn("freetier hook disabled: CLI token 获取失败", "err", err.Error())
		return false
	}
	h.cl, h.tok, h.ready = cl, tok, true
	return true
}

// loadCredentials 读 AK/SK：环境变量优先，其次 quota 工具的凭证文件
// ~/.config/bailian-quota.env（与 quota fetch 同源，一份凭证两处使用）。
func (h *freetierHook) loadCredentials() (ak, sk, sts string, err error) {
	ak = os.Getenv("ALIBABA_CLOUD_ACCESS_KEY_ID")
	sk = os.Getenv("ALIBABA_CLOUD_ACCESS_KEY_SECRET")
	sts = os.Getenv("ALIBABA_CLOUD_SECURITY_TOKEN")
	if ak != "" && sk != "" {
		return ak, sk, sts, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", "", "", err
	}
	f, err := os.Open(filepath.Join(home, ".config", "bailian-quota.env"))
	if err != nil {
		return "", "", "", fmt.Errorf("缺少 AK/SK：环境变量未设置且凭证文件不存在（%s）", filepath.Join(home, ".config", "bailian-quota.env"))
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		switch k {
		case "ALIBABA_CLOUD_ACCESS_KEY_ID":
			if ak == "" {
				ak = v
			}
		case "ALIBABA_CLOUD_ACCESS_KEY_SECRET":
			if sk == "" {
				sk = v
			}
		case "ALIBABA_CLOUD_SECURITY_TOKEN":
			if sts == "" {
				sts = v
			}
		}
	}
	if ak == "" || sk == "" {
		return "", "", "", fmt.Errorf("凭证文件里缺少 ALIBABA_CLOUD_ACCESS_KEY_ID / SECRET")
	}
	return ak, sk, sts, nil
}

// activate 为单个模型提交「用完即停」开启请求；同进程内每个模型只提交一次。
func (h *freetierHook) activate(model string) {
	h.mu.Lock()
	if h.done[model] {
		h.mu.Unlock()
		return
	}
	h.done[model] = true
	h.mu.Unlock()

	if !h.ensureClient() {
		return
	}
	res, err := h.cl.BatchActivateFreeTierOnly(context.Background(), h.tok, []string{model})
	if err != nil {
		slog.Warn("freetier hook: 用完即停开启失败", "model", model, "err", err.Error())
		return
	}
	slog.Info("freetier hook: 已为模型提交用完即停开启",
		"model", model, "resp", truncate(string(res), 200))
}
