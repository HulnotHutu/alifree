package httphandler

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/HulnotHutu/dashscope-call/internal/application"
	"github.com/HulnotHutu/dashscope-call/internal/config"
	"github.com/HulnotHutu/dashscope-call/internal/domain/model"
)

// ModelHandler is the controller for the model and config endpoints: it
// orchestrates ModelService for /model and /prompt and composes /info
// from the services plus the process environment.
type ModelHandler struct {
	Model *application.ModelService
	Cfg   *config.Config
}

// GetModel backs GET /model: the effective model plus the available Text
// list from the quota snapshot. A snapshot read failure is presented as
// 200 with an error field (empty list).
func (h *ModelHandler) GetModel(w http.ResponseWriter, r *http.Request) {
	available, err := h.Model.ListModels()
	if err != nil {
		WriteJSON(w, http.StatusOK, map[string]any{
			"current":   h.Model.Current(),
			"available": []model.ModelInfo{},
			"error":     err.Error(),
		})
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"current":   h.Model.Current(),
		"available": available,
	})
}

// PutModel backs PUT /model: the availability rule lives in
// ModelService.Switch; the controller maps it to status codes — snapshot
// errors keep the 200+error contract, validation failures answer 400.
func (h *ModelHandler) PutModel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Model) == "" {
		slog.Warn("request invalid", "op", "put model", "reason", "bad json body")
		http.Error(w, `body should be {"model":"..."}`, http.StatusBadRequest)
		return
	}
	avail, err := h.Model.Switch(req.Model)
	if err != nil {
		if avail == nil {
			// snapshot read failure: keeps the GET /model 200+error contract
			WriteJSON(w, http.StatusOK, map[string]any{"error": err.Error()})
			return
		}
		WriteJSON(w, http.StatusBadRequest, map[string]any{
			"error":     err.Error(),
			"available": avail,
		})
		return
	}
	WriteJSON(w, http.StatusOK, map[string]any{
		"current":   h.Model.Current(),
		"available": avail,
	})
}

// GetPrompt backs GET /prompt: the effective system prompt.
func (h *ModelHandler) GetPrompt(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusOK, map[string]string{"prompt": h.Model.Prompt()})
}

// PutPrompt backs PUT /prompt: replace the system prompt (empty string
// clears it). In-memory like PUT /model — a daemon restart falls back to
// config.yaml. The response mirrors GET.
func (h *ModelHandler) PutPrompt(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Prompt *string `json:"prompt"` // pointer: distinguishes "field absent" from "explicit clear"
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Prompt == nil {
		slog.Warn("request invalid", "op", "put prompt", "reason", "bad json body or missing prompt field")
		http.Error(w, `body should be {"prompt":"..."}`, http.StatusBadRequest)
		return
	}
	h.Model.SetPrompt(*req.Prompt)
	WriteJSON(w, http.StatusOK, map[string]string{"prompt": h.Model.Prompt()})
}

// Info backs GET /info: the effective configuration in two levels —
// "model" is everything about calling (reflecting runtime switches),
// "system" is the daemon process and its environment.
func (h *ModelHandler) Info(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusOK, map[string]any{
		"model": map[string]any{
			"current":       h.Model.Current(),
			"auto_model":    h.Cfg.AutoModel,
			"auto_freetier": h.Cfg.AutoFreeTier,
			"system_prompt": h.Model.Prompt(),
			"call_timeout":  h.Cfg.CallTimeout.String(),
			"quota_db":      h.Cfg.QuotaDB,
		},
		"system": map[string]any{
			"workspace_id": h.Cfg.WorkspaceID,
			"stream":       h.Cfg.Stream,
			"socket":       config.SocketPath(),
			"config_file":  config.ConfigPath(),
			"pid":          os.Getpid(),
		},
	})
}
