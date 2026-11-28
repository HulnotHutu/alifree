package aihelpme

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"sync"
	"time"
	"unicode/utf8"
)

// job is one question waiting to be processed.
type job struct {
	ID       string
	Question string
	Stream   bool // 该任务是否以流式调用 API 并推送增量
}

// Result is the outcome of one question. It lives in daemon memory only and
// dies with the process.
type Result struct {
	ID     string
	Answer string
	Err    string
}

// Daemon keeps the queue and the finished answers in memory and processes
// them one at a time. Nothing is persisted: state lives and dies with the
// daemon process, the way container state dies with dockerd.
type Daemon struct {
	cfg     *Config
	model   string // 当前生效的模型，PUT /model 可切换
	prompt  string // 当前生效的 system prompt，PUT /prompt 可切换
	fthook  *freetierHook
	ctx     context.Context    // worker 任务的父 context，Shutdown 时取消
	cancel  context.CancelFunc // 配对 ctx：停止阶段快速终止在途与排队任务
	mu      sync.Mutex
	queue   []*job
	results []*Result
	working bool
	notify  map[string]chan *Result // waiters blocked in Wait, by job id
	streams map[string]chan string  // 流式模式的增量管道，by job id
}

// NewDaemon returns an empty daemon that calls the API with cfg; the
// effective model starts at cfg.Model and the effective system prompt at
// cfg.SystemPrompt, both switchable at runtime via PUT /model and
// PUT /prompt.
func NewDaemon(cfg *Config) *Daemon {
	var fth *freetierHook
	if cfg.AutoFreeTier {
		fth = newFreeTierHook(cfg)
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Daemon{
		cfg:     cfg,
		model:   cfg.Model,
		prompt:  cfg.SystemPrompt,
		fthook:  fth,
		ctx:     ctx,
		cancel:  cancel,
		notify:  map[string]chan *Result{},
		streams: map[string]chan string{},
	}
}

// currentModel returns the model used for the next job.
func (d *Daemon) currentModel() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.model
}

// setModel switches the model used for subsequent jobs; the newly activated
// model automatically gets 用完即停 turned on (freetier hook).
func (d *Daemon) setModel(m string) {
	d.mu.Lock()
	d.model = m
	d.mu.Unlock()
	d.HookModelActivated(m)
}

// HookModelActivated fires the 用完即停 hook asynchronously whenever a model
// becomes the current one — startup, PUT /model and auto failover all land
// here. It never blocks the caller.
func (d *Daemon) HookModelActivated(model string) {
	if d.fthook == nil {
		return
	}
	go d.fthook.activate(model)
}

// currentPrompt returns the system prompt used for the next job.
func (d *Daemon) currentPrompt() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.prompt
}

// setPrompt replaces the system prompt used for subsequent jobs; an empty
// string clears it, and no system message is sent.
func (d *Daemon) setPrompt(p string) {
	d.mu.Lock()
	d.prompt = p
	d.mu.Unlock()
}

// Put appends a question to the queue and returns its job id and whether
// the job will stream. stream==nil defers to the daemon default
// (config.yaml stream); true/false overrides per job. A worker goroutine
// starts on the spot if the daemon is idle. Waiters can await the outcome
// through Wait; stream-mode deltas flow through the per-job channel
// exposed by the /stream endpoint.
func (d *Daemon) Put(question string, stream *bool) (string, bool) {
	j := &job{ID: newID(), Question: question, Stream: d.cfg.Stream}
	if stream != nil {
		j.Stream = *stream
	}
	ch := make(chan *Result, 1) // buffered: the worker never blocks on send
	d.mu.Lock()
	d.notify[j.ID] = ch
	d.streams[j.ID] = make(chan string, 256) // 所有任务都注册：完成时关闭以触发 done
	d.queue = append(d.queue, j)
	idle := !d.working
	d.working = true
	d.mu.Unlock()
	if idle {
		go d.work()
	}
	return j.ID, j.Stream
}

// Wait blocks until the job's result is available or the timeout elapses. A
// result delivered through Wait is removed from the fetch queue, so it is
// returned exactly once no matter which path picks it up. ok=false means
// the timeout hit first, or the id is unknown (e.g. the daemon restarted
// and lost its in-memory state).
func (d *Daemon) Wait(id string, timeout time.Duration) (*Result, bool) {
	d.mu.Lock()
	ch := d.notify[id]
	d.mu.Unlock()
	if ch == nil {
		return nil, false
	}
	select {
	case res := <-ch:
		d.removeResult(id)
		return res, true
	case <-time.After(timeout):
		return nil, false
	}
}

// removeResult drops the result with the given id from the fetch queue, so
// a result delivered through Wait is not handed out a second time by Get.
func (d *Daemon) removeResult(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i, res := range d.results {
		if res.ID == id {
			d.results = append(d.results[:i], d.results[i+1:]...)
			return
		}
	}
}

// Shutdown starts the daemon's stop phase: canceling the worker context
// makes the AI call in flight fail fast, and every still-queued job fails
// right after with the cancel reason instead of making a real API call.
// Without this a mid-generation job would survive the socket close and be
// reaped by systemd's TimeoutStopSec SIGKILL, so the unit would end killed
// instead of exiting cleanly with code 0.
func (d *Daemon) Shutdown() {
	d.cancel()
}

// work drains the queue serially, waiting on each AI call inside the daemon
// so no terminal ever blocks, and stores every outcome in memory. Exactly
// one worker goroutine exists at a time; it exits when the queue runs dry.
func (d *Daemon) work() {
	for {
		d.mu.Lock()
		if len(d.queue) == 0 {
			d.working = false
			d.mu.Unlock()
			slog.Debug("worker idle, exit")
			return
		}
		j := d.queue[0]
		d.queue = d.queue[1:]
		d.mu.Unlock()

		model := d.currentModel()
		prompt := d.currentPrompt()
		slog.Info("job started", "job_id", j.ID, "model", model, "prompt_chars", utf8.RuneCountInString(prompt), "question_chars", utf8.RuneCountInString(j.Question))
		start := time.Now()
		res := &Result{ID: j.ID}
		var streamCh chan string
		if j.Stream {
			d.mu.Lock()
			streamCh = d.streams[j.ID] // 一次性取出，闭包内不再碰 map（避免数据竞态）
			d.mu.Unlock()
		}
		msgs := []message{{Role: "user", Content: j.Question}}
		if prompt != "" {
			msgs = append([]message{{Role: "system", Content: prompt}}, msgs...)
		}
		answer, used, ferr := d.callWithFailover(d.ctx, streamCh, j.Stream, msgs)
		if ferr != nil {
			res.Err = ferr.Error()
			slog.Error("job failed",
				"job_id", j.ID,
				"model", used,
				"duration_ms", time.Since(start).Milliseconds(),
				"err", ferr)
		} else {
			res.Answer = answer
			slog.Info("job finished",
				"job_id", j.ID,
				"model", used,
				"duration_ms", time.Since(start).Milliseconds(),
				"answer_chars", utf8.RuneCountInString(answer))
		}

		d.mu.Lock()
		d.results = append(d.results, res)
		ch := d.notify[res.ID]
		delete(d.notify, res.ID)
		stream, ok := d.streams[res.ID]
		delete(d.streams, res.ID)
		d.mu.Unlock()
		if ch != nil {
			ch <- res // buffered(1): never blocks the worker
		}
		if ok {
			close(stream) // 通知 /stream：生成结束
		}
	}
}

// Get pops the newest finished result. ok=false means nothing is ready yet:
// the queue is still being worked or the daemon is simply empty. The cli
// turns that into a wait hint.
func (d *Daemon) Get() (*Result, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.results) == 0 {
		return nil, false
	}
	res := d.results[len(d.results)-1]
	d.results = d.results[:len(d.results)-1]
	return res, true
}

// resultByID looks up a stored result without removing it.
func (d *Daemon) resultByID(id string) (*Result, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, res := range d.results {
		if res.ID == id {
			return res, true
		}
	}
	return nil, false
}

// Status snapshots the queue: the ids waiting in submission order, whether
// a job is being processed right now, and how many finished results are
// waiting to be fetched.
func (d *Daemon) Status() (queue []string, working bool, ready int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	queue = make([]string, 0, len(d.queue))
	for _, j := range d.queue {
		queue = append(queue, j.ID)
	}
	return queue, d.working, len(d.results)
}

func newID() string {
	now := time.Now().Format("20060102-150405")
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // crypto/rand being unavailable is a system-level failure
	}
	return now + "-" + hex.EncodeToString(b[:])
}
