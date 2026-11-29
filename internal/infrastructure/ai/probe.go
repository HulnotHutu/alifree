package ai

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/HulnotHutu/dashscope-call/internal/application"
	"github.com/HulnotHutu/dashscope-call/internal/bailian"
	"github.com/HulnotHutu/dashscope-call/internal/config"
	"github.com/HulnotHutu/dashscope-call/internal/domain/model"
)

// ConsoleProtectionProbe implements application.ProtectionProbe over the
// Bailian console gateway (credentials -> GenerateCLIToken ->
// SetFreeTierOnly submit-and-poll loop). Credentials come from
// environment variables -> ~/.config/bailian-quota.env (BAILIAN_ENV_FILE
// overrides the path), lazily loaded once and cached.
type ConsoleProtectionProbe struct {
	mu        sync.Mutex
	cl        *bailian.Client
	loaded    bool
	loadedErr error
}

// NewConsoleProtectionProbe builds the probe adapter; credentials load
// lazily (on the first Probe) — the constructor itself never fails.
func NewConsoleProtectionProbe() *ConsoleProtectionProbe {
	return &ConsoleProtectionProbe{}
}

// compile-time port conformance check.
var _ application.ProtectionProbe = (*ConsoleProtectionProbe)(nil)

// LoadCredentials lazily loads and validates the AK/SK pair (cached).
func (p *ConsoleProtectionProbe) LoadCredentials() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.loaded {
		return p.loadedErr
	}
	path := os.Getenv("BAILIAN_ENV_FILE")
	if path == "" {
		home, herr := os.UserHomeDir()
		if herr != nil {
			p.loadedErr = herr
			return herr
		}
		path = filepath.Join(home, ".config", "bailian-quota.env")
	}
	ak := config.LookupCredential("ALIBABA_CLOUD_ACCESS_KEY_ID", path)
	sk := config.LookupCredential("ALIBABA_CLOUD_ACCESS_KEY_SECRET", path)
	sts := config.LookupCredential("ALIBABA_CLOUD_SECURITY_TOKEN", path)
	if ak == "" || sk == "" {
		p.loadedErr = fmt.Errorf("credentials missing: no ALIBABA_CLOUD_ACCESS_KEY_ID/SECRET in env vars or credential file %s", path)
		return p.loadedErr
	}
	p.cl = bailian.NewClient(ak, sk, sts)
	p.loaded = true
	return nil
}

// Probe implements ProtectionProbe: load credentials, submit
// SetFreeTierOnly and poll to the terminal state (a CLI token is issued
// internally). The adapter parses the terminal payload's JSON wire format
// into the neutral ProtectionTerminal (failureModels flattened to model
// ids) and hands it to the domain policy InterpretProtectionOutcome for
// the verdict; the payload rides along verbatim as ProtectionOutcome.Raw
// for audit logging. Systematic failures (credentials/token) come back
// via error; activate and poll failures via ProtectionOutcome.Err —
// letting the caller distinguish "disable the probe" from "one-shot
// failed".
func (p *ConsoleProtectionProbe) Probe(ctx context.Context, modelName string) (model.ProtectionOutcome, error) {
	if err := p.LoadCredentials(); err != nil {
		return model.ProtectionOutcome{}, err
	}
	p.mu.Lock()
	cl := p.cl
	p.mu.Unlock()

	raw, err := cl.SetFreeTierOnly(ctx, []string{modelName}, true)
	if err != nil {
		return model.ProtectionOutcome{Err: err}, nil
	}
	// 适配器只负责线格式：解析上游 JSON 载荷为中性结构（failureModels
	// 是对象数组，展平为模型 id），判定规则在领域层。无法解析的载荷按
	// 名单缺席处理（Known=false，与既有行为一致）；载荷原样带回供审计。
	var wire struct {
		SuccessModels *[]string `json:"successModels"`
		FailureModels *[]struct {
			FailureModelID string `json:"failureModelId"`
		} `json:"failureModels"`
	}
	var term model.ProtectionTerminal
	if json.Unmarshal(raw, &wire) == nil {
		if wire.SuccessModels != nil {
			term.SuccessModels = *wire.SuccessModels
		}
		if wire.FailureModels != nil {
			term.FailureModels = make([]string, 0, len(*wire.FailureModels))
			for _, f := range *wire.FailureModels {
				term.FailureModels = append(term.FailureModels, f.FailureModelID)
			}
		}
	}
	out := model.InterpretProtectionOutcome(term, modelName)
	out.Raw = raw
	return out, nil
}
