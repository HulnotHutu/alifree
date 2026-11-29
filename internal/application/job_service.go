package application

import (
	"context"
	"log/slog"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/HulnotHutu/dashscope-call/internal/config"
	"github.com/HulnotHutu/dashscope-call/internal/domain/job"
)

// JobService coordinates the job lifecycle: it accepts questions, drives
// them through the Job state machine (whose transitions are enforced by
// the entity itself), and delivers each finished job exactly once.
// Persistence goes through job.Repository, model execution through
// ModelService. All state lives in process memory and dies with the
// daemon.
type JobService struct {
	repo  job.Repository
	model *ModelService
	cfg   *config.Config

	ctx    context.Context    // worker 任务的父 context，Shutdown 时取消
	cancel context.CancelFunc // 配对 ctx：停止阶段快速终止在途与排队任务

	mu      sync.Mutex
	working bool
	waiters map[string]chan job.Job // Wait 阻塞的等待者，by job id
	streams map[string]chan string  // 流式模式的增量管道，by job id
}

// NewJobService builds the service: repo is the job storage port and
// model the execution service the worker orchestrates.
func NewJobService(repo job.Repository, model *ModelService, cfg *config.Config) *JobService {
	ctx, cancel := context.WithCancel(context.Background())
	return &JobService{
		repo:    repo,
		model:   model,
		cfg:     cfg,
		ctx:     ctx,
		cancel:  cancel,
		waiters: map[string]chan job.Job{},
		streams: map[string]chan string{},
	}
}

// Submit accepts one question: it saves the job to the queue, registers
// its waiter and stream channel, and schedules background execution by
// starting the worker when the daemon is idle. stream==nil follows the
// daemon default (config.yaml stream); true/false overrides per job. The
// accepted event is emitted before the worker spawn, so accepted always
// precedes started.
func (s *JobService) Submit(question string, stream *bool) (string, bool) {
	j := job.New(question, s.cfg.Stream)
	if stream != nil {
		j.Stream = *stream
	}
	ch := make(chan job.Job, 1) // buffered: the worker never blocks on send
	s.mu.Lock()
	s.repo.Enqueue(j)
	s.waiters[j.ID] = ch
	s.streams[j.ID] = make(chan string, 256) // 所有任务都注册：完成时关闭以触发 done
	idle := !s.working
	s.working = true
	s.mu.Unlock()
	// accepted is emitted before the worker spawn, so accepted always precedes started
	slog.Info("job accepted", "job_id", j.ID, "question_chars", utf8.RuneCountInString(question), "stream", j.Stream)
	if idle {
		go s.Work()
	}
	return j.ID, j.Stream
}

// Wait blocks until the job reaches a terminal state or the timeout
// elapses. A job delivered through Wait is removed from the finished
// queue, so it is handed out exactly once no matter which path picks it
// up. ok=false means the timeout hit first or the id is unknown (the
// daemon lost its in-memory state on restart).
func (s *JobService) Wait(id string, timeout time.Duration) (job.Job, bool) {
	s.mu.Lock()
	ch := s.waiters[id]
	s.mu.Unlock()
	if ch == nil {
		return job.Job{}, false
	}
	select {
	case j := <-ch:
		s.repo.RemoveFinished(id)
		return j, true
	case <-time.After(timeout):
		return job.Job{}, false
	}
}

// Get returns the newest finished job. ok=false means nothing is ready
// yet: the queue is still being worked or the daemon is empty. The cli
// turns that into a wait hint.
func (s *JobService) TakeNewestJob() (job.Job, bool) {
	return s.repo.TakeFinished()
}

// FinishedByID looks up a finished job by id without removing it.
func (s *JobService) FinishedByID(id string) (job.Job, bool) {
	return s.repo.FinishedByID(id)
}

// QueueStatus snapshots the queue: queued job ids in submission order,
// whether a job is being processed, and the number of finished jobs
// waiting.
func (s *JobService) QueueStatus() (queue []string, working bool, ready int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	queue, ready = s.repo.Stats()
	return queue, s.working, ready
}

// SubscribeStream returns the delta channel of a streaming job; done=true
// means the job reached a terminal state before subscribing (j is the
// final result — send the full answer directly). ok=false means the job
// id is unknown.
func (s *JobService) SubscribeStream(id string) (ch chan string, j job.Job, done, ok bool) {
	s.mu.Lock()
	ch = s.streams[id]
	s.mu.Unlock()
	if ch == nil {
		return nil, job.Job{}, false, false
	}
	// FinishedByID 自带加锁，不能在持有 s.mu 时调用（Mutex 不可重入）
	j, done = s.repo.FinishedByID(id)
	return ch, j, done, true
}

// Shutdown cancels the worker context: the in-flight call fails fast and
// queued jobs fail with the cancel reason instead of running into
// systemd's TimeoutStopSec SIGKILL — the unit then exits cleanly with
// code 0 instead of killed.
func (s *JobService) Shutdown() {
	s.cancel()
}

// Work drains the queue serially; each popped job goes through the
// five-step lifecycle in Execute. Exactly one worker goroutine exists at
// a time; it exits when the queue runs dry.
func (s *JobService) Work() {
	for {
		s.mu.Lock()
		j, ok := s.repo.Pop()
		if !ok {
			s.working = false
			s.mu.Unlock()
			slog.Debug("worker idle, exit")
			return
		}
		s.mu.Unlock()
		s.Execute(j)
	}
}

// Execute coordinates one job's five-step lifecycle — start, model
// execution, result handling, save and publish. State transitions are
// enforced by the Job entity; every step has a closing path so a job
// never hangs.
func (s *JobService) Execute(j job.Job) {
	ctx := withJobLogger(s.ctx, j.ID)

	// 1. 开始任务
	if err := s.StartJob(ctx, &j); err != nil {
		return // StartJob 内部已按失败收尾（保存 + 发布）
	}

	// 2. 执行模型调用
	result := s.model.Execute(ctx, &j, func(delta string) {
		s.PushDelta(j.ID, delta)
	})

	// 3. 处理执行结果
	if result.Err != nil {
		s.FailJob(ctx, &j, result)
		return
	}

	// 4. 保存任务结果
	s.SaveResult(ctx, &j, result)

	// 5. 发布任务完成结果
	s.PublishResult(ctx, j)
}

// StartJob 将任务转入运行并记录 job started 事件。转换错误只可能来自
// 存储实现被破坏：此时按失败收尾（保存 + 发布，任务绝不悬挂）并返回
// 错误供流程中止。
func (s *JobService) StartJob(ctx context.Context, j *job.Job) error {
	if err := j.Start(); err != nil {
		slog.Error("job state transition bug", "job_id", j.ID, "err", err.Error())
		_ = j.Fail("internal error: " + err.Error())
		jobLog(ctx).Error("job failed", "model", "", "duration_ms", int64(0), "err", err)
		s.repo.SaveFinished(*j)
		s.PublishResult(ctx, *j)
		return err
	}
	modelNow := s.model.Current()
	prompt := s.model.Prompt()
	jobLog(ctx).Info("job started",
		"model", modelNow,
		"prompt_chars", utf8.RuneCountInString(prompt),
		"question_chars", utf8.RuneCountInString(j.Question))
	return nil
}

// FailJob handles a failed execution result:：任务转入 failed、记录 job failed 事件、
// 保存并发布——等待者被唤醒拿到失败原因，绝不悬挂。
func (s *JobService) FailJob(ctx context.Context, j *job.Job, result ExecutionResult) {
	_ = j.Fail(result.Err.Error()) // running → failed
	jobLog(ctx).Error("job failed",
		"model", result.Model,
		"duration_ms", time.Since(j.StartedAt).Milliseconds(),
		"err", result.Err)
	s.repo.SaveFinished(*j)
	s.PublishResult(ctx, *j)
}

// SaveResult persists the finished job并记录 job result ready 事件（语义锚点：
// 答案已生成并入库，不代表交付）。
func (s *JobService) SaveResult(ctx context.Context, j *job.Job, result ExecutionResult) {
	s.repo.SaveFinished(*j)
	jobLog(ctx).Info("job result ready",
		"model", result.Model,
		"duration_ms", time.Since(j.StartedAt).Milliseconds(),
		"answer_chars", len([]rune(result.Answer)))
}

// PublishResult publishes the finished job:：唤醒等待者并关闭流式增量管道。
// 交付确认（result sent 事件）由 HTTP 控制层在写响应通道时记录。
func (s *JobService) PublishResult(ctx context.Context, j job.Job) {
	s.mu.Lock()
	ch := s.waiters[j.ID]
	delete(s.waiters, j.ID)
	stream, sok := s.streams[j.ID]
	delete(s.streams, j.ID)
	s.mu.Unlock()
	if ch != nil {
		ch <- j // buffered(1): never blocks the worker
	}
	if sok {
		close(stream) // 通知 /stream：生成结束
	}
}

// PushDelta pushes a stream delta into任务的增量管道；无人观看（管道满）时丢弃，
// worker 不被阻塞。
func (s *JobService) PushDelta(id, delta string) {
	s.mu.Lock()
	ch := s.streams[id]
	s.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- delta:
	default:
	}
}

type jobLogKeyT struct{}

var jobLogKey jobLogKeyT

// withJobLogger binds a logger carrying job_id into ctx: every event on
// the call chain is correlated with the job without parameter threading.
func withJobLogger(ctx context.Context, jobID string) context.Context {
	return context.WithValue(ctx, jobLogKey, slog.Default().With("job_id", jobID))
}

// jobLog derives the job-bound logger from ctx; falls back to the global
// logger when nothing is bound.
func jobLog(ctx context.Context) *slog.Logger {
	l, _ := ctx.Value(jobLogKey).(*slog.Logger)
	if l == nil {
		return slog.Default()
	}
	return l
}
