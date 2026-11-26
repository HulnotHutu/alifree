package aihelpme

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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
	return &Daemon{
		cfg:     cfg,
		model:   cfg.Model,
		prompt:  cfg.SystemPrompt,
		fthook:  fth,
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
		answer, used, ferr := d.callWithFailover(context.Background(), streamCh, j.Stream, msgs)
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

// waitMax caps how long a single /wait request may block the handler.
const waitMax = time.Minute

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

// Serve handles cli connections on ln until it is closed: POST /put enqueues
// a question, GET /wait blocks for one job's result, GET /get fetches the
// newest finished answer, and GET /list reports the queue state with GET/PUT
// /model viewing or switching the effective model (/list and /model are
// curl-only, not wrapped by the cli). Every request passes through the
// logging middleware.
func (d *Daemon) Serve(ln net.Listener) error {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /put", d.handlePut)
	mux.HandleFunc("GET /wait", d.handleWait)
	mux.HandleFunc("GET /stream", d.handleStream)
	mux.HandleFunc("GET /get", d.handleGet)
	mux.HandleFunc("GET /list", d.handleList)
	mux.HandleFunc("GET /model", d.handleGetModel)
	mux.HandleFunc("PUT /model", d.handlePutModel)
	mux.HandleFunc("GET /prompt", d.handleGetPrompt)
	mux.HandleFunc("PUT /prompt", d.handlePutPrompt)
	mux.HandleFunc("GET /info", d.handleInfo)
	return (&http.Server{Handler: d.logRequests(mux)}).Serve(ln)
}

// logRequests logs each request at its entry (debug) and its exit (info,
// with status and duration) — the entry/exit pair that answers when, what,
// and with what result. It relies on handlers writing a status via
// WriteHeader; unwritten ones count as 200.
func (d *Daemon) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		slog.Debug("request start", "method", r.Method, "path", r.URL.Path)
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		slog.Info("request done",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

// statusRecorder remembers the status code handed to the client so the
// request-exit log can report the outcome.
type statusRecorder struct {
	http.ResponseWriter
	status   int
	wroteHdr bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.wroteHdr {
		s.status = code
		s.wroteHdr = true
	}
	s.ResponseWriter.WriteHeader(code)
}

// Flush forwards to the underlying writer so SSE handlers behind the
// logging middleware keep their streaming behavior.
func (s *statusRecorder) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (d *Daemon) handlePut(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Question string `json:"question"`
		Stream   *bool  `json:"stream"` // 可选：逐任务覆盖 daemon 的 stream 默认值
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		slog.Warn("invalid put request", "reason", "bad json body", "err", err)
		http.Error(w, `question empty, body should be {"question":"..."}`, http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Question) == "" {
		slog.Warn("invalid put request", "reason", "empty question")
		http.Error(w, `question empty, body should be {"question":"..."}`, http.StatusBadRequest)
		return
	}
	id, stream := d.Put(req.Question, req.Stream)
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "stream": stream})
}

func (d *Daemon) handleGet(w http.ResponseWriter, r *http.Request) {
	res, ok := d.Get()
	if !ok {
		slog.Debug("get has nothing ready")
		writeJSON(w, http.StatusOK, map[string]string{"state": "pending"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"state":  "ready",
		"id":     res.ID,
		"answer": res.Answer,
		"error":  res.Err,
	})
}

// handleWait backs GET /wait?id=...&timeout=...: it blocks up to the
// requested timeout (capped at waitMax) so the asking cli invocation can
// deliver short-question answers inline.
func (d *Daemon) handleWait(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}
	timeout := waitMax
	if t, err := time.ParseDuration(r.URL.Query().Get("timeout")); err == nil && t > 0 && t < waitMax {
		timeout = t
	}
	res, ok := d.Wait(id, timeout)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]string{"state": "pending"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"state":  "ready",
		"id":     res.ID,
		"answer": res.Answer,
		"error":  res.Err,
	})
}

// handleGetModel backs GET /model: the effective model plus the Text models
// with quota left, read live from the quota database. curl-only, like /list.
func (d *Daemon) handleGetModel(w http.ResponseWriter, r *http.Request) {
	available, err := AvailableTextModels(d.cfg.QuotaDB)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"current":   d.currentModel(),
			"available": []ModelInfo{},
			"error":     err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"current":   d.currentModel(),
		"available": available,
	})
}

// handlePutModel backs PUT /model: switch the model used for subsequent
// jobs. The target must be one of the available Text models from the quota
// database; the response mirrors GET /model.
func (d *Daemon) handlePutModel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Model) == "" {
		slog.Warn("invalid put model request", "reason", "bad json body")
		http.Error(w, `body should be {"model":"..."}`, http.StatusBadRequest)
		return
	}
	available, err := AvailableTextModels(d.cfg.QuotaDB)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"error": err.Error()})
		return
	}
	usable := false
	for _, m := range available {
		if m.Model == req.Model {
			usable = true
			break
		}
	}
	if !usable {
		slog.Warn("model switch rejected", "model", req.Model)
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"error":     "模型不在可用 Text 列表中：" + req.Model,
			"available": available,
		})
		return
	}
	d.setModel(req.Model)
	slog.Info("model switched", "model", req.Model)
	writeJSON(w, http.StatusOK, map[string]any{
		"current":   d.currentModel(),
		"available": available,
	})
}

// handleStream backs GET /stream?id=...: forward the job's answer deltas as
// server-sent events while the worker generates them, then a final event
// carrying the complete answer. Disconnecting only stops watching: the
// worker keeps going and the answer lands in the fetch queue. Jobs
// submitted without streaming deliver the full answer as one done event.
func (d *Daemon) handleStream(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}
	d.mu.Lock()
	ch := d.streams[id]
	d.mu.Unlock()
	if ch == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "未知任务 " + id})
		return
	}
	// resultByID 自带加锁，不能在持有 d.mu 时调用（Mutex 不可重入）
	res, done := d.resultByID(id)
	fl, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	fl.Flush()
	emit := func(v map[string]any) {
		b, _ := json.Marshal(v) // JSON 编码转义增量里的引号/换行
		fmt.Fprintf(w, "data: %s\n\n", b)
		fl.Flush()
	}
	if done { // 连接前已生成完：直接给全文
		emit(map[string]any{"done": true, "answer": res.Answer, "error": res.Err})
		return
	}
	for {
		select {
		case <-r.Context().Done():
			return // 客户端走人：worker 继续算，结果照常入队
		case delta, open := <-ch:
			if !open {
				if res2, ok := d.resultByID(id); ok {
					emit(map[string]any{"done": true, "answer": res2.Answer, "error": res2.Err})
				} else {
					emit(map[string]any{"done": true, "error": "结果已被取走"})
				}
				return
			}
			emit(map[string]any{"t": delta})
		}
	}
}

// handleGetPrompt backs GET /prompt: the system prompt used for subsequent
// jobs. curl-only, like /list.
func (d *Daemon) handleGetPrompt(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"prompt": d.currentPrompt()})
}

// handlePutPrompt backs PUT /prompt: replace the system prompt used for
// subsequent jobs. An empty string clears it — no system message is sent.
// In-memory like PUT /model: a daemon restart falls back to config.yaml.
// The response mirrors GET.
func (d *Daemon) handlePutPrompt(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Prompt *string `json:"prompt"` // 指针区分「没给字段」和「显式清空」
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Prompt == nil {
		slog.Warn("invalid put prompt request", "reason", "bad json body or missing prompt field")
		http.Error(w, `body should be {"prompt":"..."}`, http.StatusBadRequest)
		return
	}
	d.setPrompt(*req.Prompt)
	slog.Info("prompt updated", "prompt_chars", utf8.RuneCountInString(*req.Prompt))
	writeJSON(w, http.StatusOK, map[string]string{"prompt": d.currentPrompt()})
}

// handleInfo backs GET /info: the daemon's current effective configuration,
// grouped in two levels — "model" is everything about calling the model
// (reflecting runtime switches from PUT /model and PUT /prompt), "system"
// is the daemon process and its runtime environment. curl-only, like /list.
func (d *Daemon) handleInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"model": map[string]any{
			"current":       d.currentModel(),
			"auto_model":    d.cfg.AutoModel,
			"auto_freetier": d.cfg.AutoFreeTier,
			"system_prompt": d.currentPrompt(),
			"call_timeout":  d.cfg.CallTimeout.String(),
			"quota_db":      d.cfg.QuotaDB,
		},
		"system": map[string]any{
			"workspace_id": d.cfg.WorkspaceID,
			"stream":       d.cfg.Stream,
			"socket":       SocketPath(),
			"config_file":  ConfigPath(),
			"pid":          os.Getpid(),
		},
	})
}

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

// handleList backs GET /list: a JSON view of the queue for debugging via
// curl --unix-socket; the cli has no wrapper for it.
func (d *Daemon) handleList(w http.ResponseWriter, r *http.Request) {
	queue, working, ready := d.Status()
	writeJSON(w, http.StatusOK, map[string]any{
		"queue":   queue,
		"working": working,
		"ready":   ready,
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// SocketPath returns the unix socket the daemon listens on:
// $XDG_RUNTIME_DIR/aihelpme.sock, falling back to a per-user file in the
// system temp dir. The runtime location is per-boot and per-user, matching
// the in-memory lifetime of the daemon.
func SocketPath() string {
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return filepath.Join(dir, "aihelpme.sock")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("aihelpme-%d.sock", os.Getuid()))
}

func newID() string {
	now := time.Now().Format("20060102-150405")
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // crypto/rand being unavailable is a system-level failure
	}
	return now + "-" + hex.EncodeToString(b[:])
}
