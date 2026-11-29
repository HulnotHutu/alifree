// Package httphandler adapts HTTP requests to application use cases: it
// handles request decoding, validation, and response encoding, and maps
// service outcomes to status codes. Business workflows are coordinated
// by the application services — the controllers never own them.
// JobHandler serves the job endpoints, ModelHandler the model/config
// endpoints, LogRequests wraps the mux with entry/exit events.
package httphandler

import (
	"net/http"

	"github.com/HulnotHutu/dashscope-call/internal/application"
	"github.com/HulnotHutu/dashscope-call/internal/config"
)

// NewMux registers every endpoint and wraps the mux with the logging
// middleware. The cli uses /put /wait /stream /get only; /list /model
// /prompt /info are curl debugging endpoints.
func NewMux(job *application.JobService, model *application.ModelService, cfg *config.Config) http.Handler {
	jh := &JobHandler{Job: job}
	mh := &ModelHandler{Model: model, Cfg: cfg}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /put", jh.Submit)
	mux.HandleFunc("GET /wait", jh.Wait)
	mux.HandleFunc("GET /stream", jh.Stream)
	mux.HandleFunc("GET /get", jh.GetNewestJob)
	mux.HandleFunc("GET /list", jh.List)
	mux.HandleFunc("GET /model", mh.GetModel)
	mux.HandleFunc("PUT /model", mh.PutModel)
	mux.HandleFunc("GET /prompt", mh.GetPrompt)
	mux.HandleFunc("PUT /prompt", mh.PutPrompt)
	mux.HandleFunc("GET /info", mh.Info)
	// wrap with the logging middleware (request start/done + job_id)
	return http.Handler(LogRequests(mux))
}
