package job

import (
	"github.com/HulnotHutu/dashscope-call/internal/domain/model"
)

// BuildMessages 组装一次调用的消息序列：system prompt 在前（留空则
// 不携带 system 消息），用户问题在后。
func BuildMessages(prompt, question string) []model.Message {
	msgs := []model.Message{{Role: "user", Content: question}}
	if prompt != "" {
		msgs = append([]model.Message{{Role: "system", Content: prompt}}, msgs...)
	}
	return msgs
}
