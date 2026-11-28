package aihelpme

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

// waitMax caps how long a single /wait request may block the handler.
const waitMax = time.Minute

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

// writeResult emits a finished result in the shared /wait and /get reply
// shape: state ready plus the answer, or the failure reason.
func writeResult(w http.ResponseWriter, res *Result) {
	writeJSON(w, http.StatusOK, map[string]string{
		"state":  "ready",
		"id":     res.ID,
		"answer": res.Answer,
		"error":  res.Err,
	})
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
	writeResult(w, res)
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
	writeResult(w, res)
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
