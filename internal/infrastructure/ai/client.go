// Package ai provides adapters for upstream model inference
// (application.ModelExecutor over the DashScope compatible-mode API) and
// account protection probing (application.ProtectionProbe over the
// Bailian console gateway). The package performs technical operations
// only — HTTP calls, SSE parsing, protocol DTOs; model selection and
// failure disposition belong to the application and domain layers.
package ai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/HulnotHutu/dashscope-call/internal/application"
	"github.com/HulnotHutu/dashscope-call/internal/config"
	"github.com/HulnotHutu/dashscope-call/internal/domain/model"
)

// chatRequest mirrors the compatible-mode chat completion request body.
type chatRequest struct {
	Model    string          `json:"model"`
	Messages []model.Message `json:"messages"`
	Stream   bool            `json:"stream,omitempty"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// AIClient implements application.ModelExecutor: the single access point
// to the inference data source.
type AIClient struct{ cfg *config.Config }

// New builds the inference data source client; cfg carries the workspace
// and the call timeout.
func New(cfg *config.Config) *AIClient { return &AIClient{cfg: cfg} }

// compile-time port conformance check.
var _ application.ModelExecutor = (*AIClient)(nil)

// Execute dispatches to the streaming or blocking call shape per stream.
func (c *AIClient) Execute(ctx context.Context, name string, msgs []model.Message, stream bool, onDelta func(string)) (string, error) {
	if stream {
		return c.ChatCompletionStream(ctx, name, msgs, onDelta)
	}
	return c.ChatCompletion(ctx, name, msgs)
}

// ChatCompletionStream is the streaming variant of ChatCompletion: the API
// is called with stream=true and every delta is forwarded to onDelta as it
// arrives. It returns the accumulated answer; a mid-stream error yields the
// partial answer plus the error.
func (c *AIClient) ChatCompletionStream(ctx context.Context, name string, msgs []model.Message, onDelta func(string)) (answer string, err error) {
	APIKey := c.APIKey()
	if APIKey == "" {
		return "", fmt.Errorf("DASHSCOPE_API_KEY env var missing")
	}
	body, err := json.Marshal(chatRequest{Model: name, Messages: msgs, Stream: true})
	if err != nil {
		return "", err
	}
	url := fmt.Sprintf("https://%s.cn-beijing.maas.aliyuncs.com/compatible-mode/v1/chat/completions", c.cfg.WorkspaceID)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Authorization", "Bearer "+APIKey)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := (&http.Client{Timeout: c.cfg.CallTimeout}).Do(httpReq)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		var parsed chatResponse
		if json.Unmarshal(raw, &parsed) == nil && parsed.Error != nil {
			return "", fmt.Errorf("%s: %s", parsed.Error.Code, parsed.Error.Message)
		}
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(raw), 200))
	}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimPrefix(line, "data: ")
		if payload == "[DONE]" {
			break
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
			Error *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(payload), &chunk) != nil {
			continue // unparsable line (heartbeat etc.): skip
		}
		if chunk.Error != nil {
			return answer, fmt.Errorf("%s: %s", chunk.Error.Code, chunk.Error.Message)
		}
		for _, ch := range chunk.Choices {
			if ch.Delta.Content != "" {
				answer += ch.Delta.Content
				if onDelta != nil {
					onDelta(ch.Delta.Content)
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return answer, fmt.Errorf("read stream body failed: %w", err)
	}
	if answer == "" {
		return "", fmt.Errorf("empty response (stream)")
	}
	return answer, nil
}

// dashscopeKey returns DASHSCOPE_API_KEY: the process environment first;
// missing, the env file next to the config — the same file systemd's
// EnvironmentFile injects, covering the case where a keyless shell spawned
// the daemon.
func (c *AIClient) APIKey() string {
	return config.LookupCredential("DASHSCOPE_API_KEY", filepath.Join(filepath.Dir(config.ConfigPath()), "env"))
}

// ChatCompletion is the blocking variant: one compatible-mode request whose
// full response is consumed. cfg.CallTimeout bounds a hung request; a
// non-200 response, an error payload, or an empty reply comes back as an
// error.
func (c *AIClient) ChatCompletion(ctx context.Context, name string, msgs []model.Message) (string, error) {
	APIKey := c.APIKey()
	if APIKey == "" {
		return "", fmt.Errorf("DASHSCOPE_API_KEY env var missing")
	}
	body, err := json.Marshal(chatRequest{Model: name, Messages: msgs})
	if err != nil {
		return "", err
	}
	url := fmt.Sprintf("https://%s.cn-beijing.maas.aliyuncs.com/compatible-mode/v1/chat/completions", c.cfg.WorkspaceID)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	httpReq.Header.Set("Authorization", "Bearer "+APIKey)
	httpReq.Header.Set("Content-Type", "application/json")

	resp, err := (&http.Client{Timeout: c.cfg.CallTimeout}).Do(httpReq)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}

	var parsed chatResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("parse response failed (HTTP %d): %s", resp.StatusCode, truncate(string(raw), 200))
	}
	if parsed.Error != nil {
		return "", fmt.Errorf("%s: %s", parsed.Error.Code, parsed.Error.Message)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(raw), 200))
	}
	if len(parsed.Choices) == 0 || parsed.Choices[0].Message.Content == "" {
		return "", fmt.Errorf("empty response (HTTP %d)", resp.StatusCode)
	}
	return parsed.Choices[0].Message.Content, nil
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "..."
}
