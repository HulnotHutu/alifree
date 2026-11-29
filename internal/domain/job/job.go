// Package job defines the Job aggregate and its lifecycle rules: the
// queued → running → done/failed state machine is enforced by the Job
// entity itself (Start/Complete/Fail — illegal transitions are errors).
// It also provides the repository contract — queue semantics over job
// storage, not database operations (repository.go) — and the policy for
// assembling conversation messages from the system prompt and a job's
// question (policy.go).
package job

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"
)

// State is the lifecycle state of a job. The transition rules live on the
// Job entity (Start/Complete/Fail); JobService only coordinates — dequeue,
// drive the transitions, persist and deliver.
type State string

const (
	// StateQueued StateQueued：已入队，等待 worker 取用。
	StateQueued State = "queued"
	// StateRunning StateRunning：worker 处理中（模型调用进行中）。
	StateRunning State = "running"
	// StateDone StateDone：答案已生成并存入内存队列（不代表交付——交付由 service 表达）。
	StateDone State = "done"
	// StateFailed StateFailed：任务以失败告终（全部候选失败、取消或内部错误）。
	StateFailed State = "failed"
)

// Job is the aggregate root of a question's lifecycle. It owns its state
// machine: the transitions Start/Complete/Fail are enforced here and
// illegal ones return errors, so callers (application) learn about
// programming mistakes instead of silently corrupting state.
type Job struct {
	ID       string
	Question string
	Stream   bool // 该任务是否以流式调用 API 并推送增量

	Answer    string    // StateDone 时的答案
	Err       string    // StateFailed 时的失败原因（不吞错）
	StartedAt time.Time // Start 转入 running 的时刻（耗时事件的基准）

	state State
}

// New 构造一个排队中的任务；任务标识由领域层生成（进程内唯一）。
func New(question string, stream bool) Job {
	return Job{
		ID:       NewID(),
		Question: question,
		Stream:   stream,
		state:    StateQueued,
	}
}

// State 返回当前生命周期状态。
func (j *Job) State() State { return j.state }

// Start 将任务从排队转入运行并记录开始时刻；仅 queued 合法。
func (j *Job) Start() error {
	if j.state != StateQueued {
		return fmt.Errorf("job %s: queued -> running invalid (current %s)", j.ID, j.state)
	}
	j.state = StateRunning
	j.StartedAt = time.Now()
	return nil
}

// Complete 在运行态写入答案并转入完成；仅 running 合法。
func (j *Job) Complete(answer string) error {
	if j.state != StateRunning {
		return fmt.Errorf("job %s: running -> done invalid (current %s)", j.ID, j.state)
	}
	j.Answer = answer
	j.state = StateDone
	return nil
}

// Fail 写入失败原因并转入失败；queued 与 running 均可失败
// （排队中失败 = 取消或内部错误）。已是终态时非法。
func (j *Job) Fail(reason string) error {
	if j.state != StateQueued && j.state != StateRunning {
		return fmt.Errorf("job %s: %s -> failed invalid (already terminal)", j.ID, j.state)
	}
	j.Err = reason
	j.state = StateFailed
	return nil
}

// NewID generates the job id:：时间戳前缀 + 随机后缀，进程内唯一即可读。
func NewID() string {
	now := time.Now().Format("20060102-150405")
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // crypto/rand being unavailable is a system-level failure
	}
	return now + "-" + hex.EncodeToString(b[:])
}
