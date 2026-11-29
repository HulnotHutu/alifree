package httphandler

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"time"
)

// LogRequests logs each request at its entry (debug) and its exit (info,
// with status and duration) — the entry/exit pair that answers when, what,
// and with what result. It relies on handlers writing a status via
// WriteHeader; unwritten ones count as 200. Handlers that acted on a job
// record its id in the jobTrace (see job_handler.go), and the exit log
// carries it: status 200 on /put means the request was accepted, nothing
// more — the job's own events tell the rest.
func LogRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		slog.Debug("request start", "method", r.Method, "path", r.URL.Path)
		tr := &jobTrace{}
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r.WithContext(withJobTrace(r.Context(), tr)))
		attrs := []any{"method", r.Method, "path", r.URL.Path, "status", rec.status, "duration_ms", time.Since(start).Milliseconds()}
		if tr.id != "" {
			attrs = append(attrs, "job_id", tr.id)
		}
		slog.Info("request done", attrs...)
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

func WriteJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
