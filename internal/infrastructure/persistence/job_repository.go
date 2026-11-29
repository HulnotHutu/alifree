// Package persistence provides storage adapters for jobs (the in-memory
// job.Repository — "nothing on disk" is deliberate) and for model quota
// snapshots (application.QuotaSnapshot over the quota tool's SQLite
// latest snapshot).
package persistence

import (
	"sync"

	"github.com/HulnotHutu/dashscope-call/internal/domain/job"
)

// MemoryJobRepository is the in-memory implementation of job.Repository:
// the queue and the finished jobs live in process memory and die with the
// daemon — nothing on disk is deliberate, the way container state dies
// with dockerd. Waiter wakeups and the stream delta channels are
// concurrency coordination owned by the application layer.
type MemoryJobRepository struct {
	mu       sync.Mutex
	queue    []job.Job
	finished []job.Job
}

// NewMemoryJobRepository builds an empty repository.
func NewMemoryJobRepository() *MemoryJobRepository { return &MemoryJobRepository{} }

// Enqueue appends the job to the queue tail.
func (r *MemoryJobRepository) Enqueue(j job.Job) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.queue = append(r.queue, j)
}

// Pop hands out the queue head; ok=false when the queue is empty.
func (r *MemoryJobRepository) Pop() (job.Job, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.queue) == 0 {
		return job.Job{}, false
	}
	j := r.queue[0]
	r.queue = r.queue[1:]
	return j, true
}

// SaveFinished stores a job that reached a terminal state.
func (r *MemoryJobRepository) SaveFinished(j job.Job) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.finished = append(r.finished, j)
}

// TakeFinished returns the newest finished job and removes it — a job is
// delivered exactly once.
func (r *MemoryJobRepository) TakeFinished() (job.Job, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.finished) == 0 {
		return job.Job{}, false
	}
	j := r.finished[len(r.finished)-1]
	r.finished = r.finished[:len(r.finished)-1]
	return j, true
}

// FinishedByID looks up a finished job by id without removing it.
func (r *MemoryJobRepository) FinishedByID(id string) (job.Job, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, j := range r.finished {
		if j.ID == id {
			return j, true
		}
	}
	return job.Job{}, false
}

// RemoveFinished removes the job with the given id.
func (r *MemoryJobRepository) RemoveFinished(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, j := range r.finished {
		if j.ID == id {
			r.finished = append(r.finished[:i], r.finished[i+1:]...)
			return
		}
	}
}

// Stats snapshots the queue: queued job ids in submission order and the
// number of finished jobs waiting.
func (r *MemoryJobRepository) Stats() (queueIDs []string, finished int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	queueIDs = make([]string, 0, len(r.queue))
	for _, j := range r.queue {
		queueIDs = append(queueIDs, j.ID)
	}
	return queueIDs, len(r.finished)
}

// compile-time port conformance check.
var _ job.Repository = (*MemoryJobRepository)(nil)
