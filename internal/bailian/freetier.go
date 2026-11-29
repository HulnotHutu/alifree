package bailian

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// 用完即停（FreeTierOnly）：按模型开启后，免费额度用尽时推理网关直接
// 返回 403（AllocationQuota.FreeTierOnly.），不转按量计费。
// 写入接口为批量异步任务：提交 models → taskId → 轮询取结果。

const (
	FTStatusAPI   = "zeldaEasy.bailian-commerce.freeTrial.queryFreeTierInterceptStatus"
	FTActivateAPI = "zeldaEasy.bailian-commerce.freeTrial.batchActivateFreeTierOnly"
	FTDeactivate  = "zeldaEasy.bailian-commerce.freeTrial.batchDeactivateFreeTierOnly"

	// FTQuotaAsyncAPI 是网页版异步额度接口；needFreeTierOnlyStatus=true 时
	// 响应条目内联携带每个模型的用完即停开关（页面按 cookie 调用，
	// CLI token 是否可用以实测为准）。
	FTQuotaAsyncAPI = "zeldaEasy.bailian-commerce.freeTrial.queryFreeTierQuotaAsyn"
)

// DefaultModelTypes 是官方页面的五大模型类型（按类型查询用）。
var DefaultModelTypes = []string{"Text", "Vision", "Multimodal", "Audio", "Embedding"}

// FreeTierModel 是一个模型的用完即停状态。
type FreeTierModel struct {
	Model string `json:"model"`
	// Enabled 为 true 表示已开启用完即停（额度用尽即 403）。
	Enabled bool   `json:"enabled"`
	Raw     string `json:"raw,omitempty"`
}

// submitKeys 是两个批量接口各自的 Data 键名（现场捕获确认）。
func SubmitKey(api string) string {
	if api == FTActivateAPI {
		return "BatchActivateFreeTierOnlyRequest"
	}
	return "BatchDeactivateFreeTierOnlyRequest"
}

// SetFreeTierOnly 批量开启/关闭用完即停，返回任务执行后的原始响应。
// enable=true 开启（额度用尽即停），false 关闭（用尽后转按量计费）。
func (c *Client) SetFreeTierOnly(ctx context.Context, models []string, enable bool) (json.RawMessage, error) {
	if len(models) == 0 {
		return nil, fmt.Errorf("no models specified")
	}
	token, err := c.GenerateCLIToken(ctx)
	if err != nil {
		return nil, err
	}
	api := FTActivateAPI
	if !enable {
		api = FTDeactivate
	}
	key := SubmitKey(api)

	raw, err := c.GatewayCall(ctx, token, api, map[string]any{
		key: map[string]any{"models": models},
	})
	if err != nil {
		return nil, err
	}

	// 提交响应里拿 taskId（异步任务）；若无 taskId 说明同步完成，直接返回。
	taskID := ExtractString(raw, "taskId")
	if taskID == "" {
		return raw, nil
	}

	// 轮询任务直到完成（页面前端同样是这个模式）。
	var last json.RawMessage
	for i := 0; i < 30; i++ {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
		poll, err := c.GatewayCall(ctx, token, api, map[string]any{
			key: map[string]any{"taskId": taskID},
		})
		if err != nil {
			return nil, err
		}
		last = poll
		if done, payload := FreeTierTaskDone(poll); done {
			return payload, nil
		}
	}
	return last, fmt.Errorf("batch task timeout (taskId=%s), last response: %s", taskID, last)
}

// QueryFreeTierStatus 查询模型的用完即停状态。
// 请求体形状官方未文档化，先按实验结果适配；未传 models 时查全部。
func (c *Client) QueryFreeTierStatus(ctx context.Context, models []string) (json.RawMessage, error) {
	token, err := c.GenerateCLIToken(ctx)
	if err != nil {
		return nil, err
	}
	payload := map[string]any{}
	if len(models) > 0 {
		payload = map[string]any{"models": models}
	}
	return c.GatewayCall(ctx, token, FTStatusAPI, payload)
}

// QueryFreeTierOnly 按模型类型走异步额度接口，收集每个模型的用完即停开关。
// 返回 map[模型名]开关状态。
func (c *Client) QueryFreeTierOnly(ctx context.Context, modelTypes []string) (map[string]bool, error) {
	token, err := c.GenerateCLIToken(ctx)
	if err != nil {
		return nil, err
	}
	status := map[string]bool{}
	for _, mt := range modelTypes {
		raw, err := c.GatewayCall(ctx, token, FTQuotaAsyncAPI, map[string]any{
			"queryFreeTierQuotaRequest": map[string]any{
				"modelType":              mt,
				"needOverviewInfo":       false,
				"needFreeTierOnlyStatus": true,
				"returnUnissuedModels":   false,
			},
		})
		if err != nil {
			return nil, fmt.Errorf("%s: %w", mt, err)
		}
		taskID := ExtractString(raw, "taskId")
		if taskID == "" {
			return nil, fmt.Errorf("%s: no taskId in response: %s", mt, raw)
		}
		var entries []rawQuota
		for i := 0; i < 30; i++ {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
			}
			poll, err := c.GatewayCall(ctx, token, FTQuotaAsyncAPI, map[string]any{
				"queryFreeTierQuotaRequest": map[string]any{
					"taskId": taskID, "returnUnissuedModels": false,
				},
			})
			if err != nil {
				return nil, fmt.Errorf("%s poll: %w", mt, err)
			}
			if done, data := FreeTierQuotaEntries(poll); done {
				entries = data
				break
			}
		}
		for _, e := range entries {
			status[e.Model] = e.FreeTierOnly
		}
	}
	return status, nil
}

// FreeTierQuotaEntries reports whether是否已含 freeTierQuotas 结果并解析。
func FreeTierQuotaEntries(raw json.RawMessage) (bool, []rawQuota) {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return false, nil
	}
	if v, ok := FindKey(m, "freeTierQuotas"); ok {
		if arr, ok := v.([]any); ok {
			data, _ := json.Marshal(arr)
			var entries []rawQuota
			if json.Unmarshal(data, &entries) == nil {
				return true, entries
			}
		}
	}
	return false, nil
}

// ExtractString finds the first string首个指定键的字符串值。
func ExtractString(raw json.RawMessage, key string) string {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return ""
	}
	return FindString(m, key)
}

func FindString(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok && v != "" {
		return v
	}
	for _, v := range m {
		if sub, ok := v.(map[string]any); ok {
			if s := FindString(sub, key); s != "" {
				return s
			}
		}
	}
	return ""
}

// taskDoneStatus 是任务终态的取值（大小写不敏感）。
var taskDoneStatus = map[string]bool{
	"SUCCESS": true, "SUCCEEDED": true, "SUCCESSFUL": true,
	"FINISH": true, "FINISHED": true, "DONE": true, "COMPLETED": true,
}

// FreeTierTaskDone reports whether是否已到终态。
func FreeTierTaskDone(raw json.RawMessage) (bool, json.RawMessage) {
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return false, raw
	}
	// success 布尔字段优先（部分响应直接给 true/false）
	if v, ok := FindKey(m, "success"); ok {
		if b, ok := v.(bool); ok && b {
			return true, raw
		}
	}
	if v, ok := FindKey(m, "status"); ok {
		if s, ok := v.(string); ok && taskDoneStatus[strings.ToUpper(s)] {
			return true, raw
		}
	}
	// 实测终态形状：{successModels: [...], failureModels: [...], taskId: ...}
	if _, ok := FindKey(m, "successModels"); ok {
		return true, raw
	}
	if v, ok := FindKey(m, "results"); ok {
		if arr, ok := v.([]any); ok && len(arr) > 0 {
			return true, raw
		}
	}
	return false, raw
}

func FindKey(m map[string]any, key string) (any, bool) {
	if v, ok := m[key]; ok {
		return v, true
	}
	for _, v := range m {
		if sub, ok := v.(map[string]any); ok {
			if found, ok := FindKey(sub, key); ok {
				return found, true
			}
		}
	}
	return nil, false
}
