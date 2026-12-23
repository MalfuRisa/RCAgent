package engine

import "context"

// A task owns its wait, not the shared MCP call.
func (r *investigation) beginWorker(id string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(r.evidence)
	r.mu.Lock()
	if r.workerCancels == nil {
		r.workerCancels = make(map[string]context.CancelFunc)
	}
	r.workerCancels[id] = cancel
	r.mu.Unlock()
	return ctx, func() {
		cancel()
		r.mu.Lock()
		delete(r.workerCancels, id)
		r.mu.Unlock()
	}
}

func (r *investigation) cancelWorker(id string) {
	r.mu.Lock()
	cancel := r.workerCancels[id]
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}
