package httphandler

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/HulnotHutu/dashscope-call/internal/application"
	"github.com/HulnotHutu/dashscope-call/internal/domain/job"
)

// waitMax caps how long a single /wait request may block the handler.
const waitMax = time.Minute

// JobHandler is the controller for the job endpoints: it decodes and
// validates requests, orchestrates JobService, and writes responses.
// Business rules live in the application layer; this layer keeps only
// request-shape validation and status mapping.
type JobHandler struct {
	Job *application.JobService
}

// jobTrace carries the job id a handler acted on, so the request-exit log
// can correlate an HTTP call with the job plane. Middleware inserts the
// holder into the request context before dispatching; handlers record into
// it (put/wait/stream know the id up front, get only after the pop).
type jobTrace struct{ id string }

type jobTraceKeyT struct{}

var jobTraceKey jobTraceKeyT

// jobTraceOf returns the request's job id holder; middleware always
// installs one, so the nil fallback only guards direct handler tests.
func jobTraceOf(r *http.Request) *jobTrace {
	tr, _ := r.Context().Value(jobTraceKey).(*jobTrace)
	if tr == nil {
		tr = &jobTrace{}
	}
	return tr
}

// withJobTrace puts the request's job id collector into the context
// (called by the middleware).
func withJobTrace(ctx context.Context, tr *jobTrace) context.Context {
	return context.WithValue(ctx, jobTraceKey, tr)
}

// WriteResult emits a finished result in the shared /wait and /get reply
// shape: state ready plus the answer, or the failure reason.
func WriteResult(w http.ResponseWriter, res job.Job) {
	WriteJSON(w, http.StatusOK, map[string]string{
		"state":  "ready",
		"id":     res.ID,
		"answer": res.Answer,
		"error":  res.Err,
	})
}

// Submit backs POST /put: decode, validate non-empty, submit through
// JobService and answer with the job id plus the delivery mode. A 200
// means "request accepted" — the job's own events express its progress.
func (h *JobHandler) Submit(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Question string `json:"question"`
		Stream   *bool  `json:"stream"` // optional: overrides the daemon default per job
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		slog.Warn("request invalid", "op", "put", "reason", "bad json body", "err", err)
		http.Error(w, `question empty, body should be {"question":"..."}`, http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Question) == "" {
		slog.Warn("request invalid", "op", "put", "reason", "empty question")
		http.Error(w, `question empty, body should be {"question":"..."}`, http.StatusBadRequest)
		return
	}
	id, stream := h.Job.Submit(req.Question, req.Stream)
	jobTraceOf(r).id = id
	WriteJSON(w, http.StatusOK, map[string]any{"id": id, "stream": stream})
}

// Wait backs GET /wait?id=...&timeout=...: it blocks until the job
// reaches a terminal state (capped at waitMax) so short questions get
// their answer inline.
func (h *JobHandler) Wait(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}
	timeout := waitMax
	if t, err := time.ParseDuration(r.URL.Query().Get("timeout")); err == nil && t > 0 && t < waitMax {
		timeout = t
	}
	res, ok := h.Job.Wait(id, timeout)
	if !ok {
		WriteJSON(w, http.StatusOK, map[string]string{"state": "pending"})
		return
	}
	jobTraceOf(r).id = id
	WriteResult(w, res)
	slog.Info("result sent", "job_id", id, "via", "wait")
}

// Stream backs GET /stream?id=...: it forwards generation deltas as
// server-sent events and ends with the final done event. Disconnecting
// only stops the watching — the worker keeps going and the answer lands
// in the finished queue.
func (h *JobHandler) Stream(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		http.Error(w, "missing id", http.StatusBadRequest)
		return
	}
	jobTraceOf(r).id = id
	ch, res, done, ok := h.Job.SubscribeStream(id)
	if !ok {
		WriteJSON(w, http.StatusNotFound, map[string]string{"error": "未知任务 " + id})
		return
	}
	fl, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	fl.Flush()
	emit := func(v map[string]any) {
		b, _ := json.Marshal(v) // JSON encoding escapes quotes/newlines in deltas
		_, _ = w.Write(append([]byte("data: "), append(b, '\n', '\n')...))
		fl.Flush()
	}
	sentDone := func(final job.Job) {
		emit(map[string]any{"done": true, "answer": final.Answer, "error": final.Err})
		slog.Info("result sent", "job_id", id, "via", "stream")
	}
	if done { // finished before subscribing: send the full answer
		sentDone(res)
		return
	}
	for {
		select {
		case <-r.Context().Done():
			// the client walked away: the worker keeps going and the
			// answer lands in the finished queue — record the abort
			// explicitly so "not delivered" is observable
			slog.Debug("stream aborted by client", "job_id", id)
			return
		case delta, open := <-ch:
			if !open {
				if final, found := h.Job.FinishedByID(id); found {
					sentDone(final)
				} else {
					emit(map[string]any{"done": true, "error": "结果已被取走"})
				}
				return
			}
			emit(map[string]any{"t": delta})
		}
	}
}

// GetNewestJob backs GET /get: fetch and consume the newest finished
// job (delivered exactly once).
func (h *JobHandler) GetNewestJob(w http.ResponseWriter, r *http.Request) {
	res, ok := h.Job.TakeNewestJob()
	if !ok {
		slog.Debug("get has nothing ready")
		WriteJSON(w, http.StatusOK, map[string]string{"state": "pending"})
		return
	}
	jobTraceOf(r).id = res.ID
	WriteResult(w, res)
	// server-side delivery confirmation: the result was written to the
	// response channel; whether the client fully received it is the
	// client's concern (see the boundary notes in logging.md)
	slog.Info("result sent", "job_id", res.ID, "via", "get")
}

// List backs GET /list: a JSON view of the queue state (curl debugging;
// the cli has no wrapper for it).
func (h *JobHandler) List(w http.ResponseWriter, r *http.Request) {
	queue, working, ready := h.Job.QueueStatus()
	WriteJSON(w, http.StatusOK, map[string]any{
		"queue":   queue,
		"working": working,
		"ready":   ready,
	})
}
