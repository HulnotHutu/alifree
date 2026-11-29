// Package application coordinates the daemon's application use cases.
// JobService manages job submission and execution. ModelService
// coordinates model selection, inference attempts, failover, and account
// protection. The services use the domain models (job, model) and the
// outbound ports defined in this package (ports.go); the HTTP controllers
// in interfaces/http call the services, and infrastructure adapters
// implement the ports.
package application

import (
	"github.com/HulnotHutu/dashscope-call/internal/config"
	"github.com/HulnotHutu/dashscope-call/internal/domain/job"
)

// Daemon is the composition root of the application layer. It holds the
// assembled services and exposes them to the HTTP controllers; the
// concrete infrastructure adapters are injected by cmd/aihelpmed.
type Daemon struct {
	cfg   *config.Config
	Job   *JobService
	Model *ModelService
}

// NewDaemon assembles the service graph in dependency order: ModelService
// is built first (it needs the executor, snapshot and probe ports), then
// JobService (it needs the job repository and ModelService).
func NewDaemon(cfg *config.Config, exec ModelExecutor, snap QuotaSnapshot, repo job.Repository, probe ProtectionProbe) *Daemon {
	modelSvc := NewModelService(cfg, exec, snap, probe)
	return &Daemon{
		cfg:   cfg,
		Model: modelSvc,
		Job:   NewJobService(repo, modelSvc, cfg),
	}
}
