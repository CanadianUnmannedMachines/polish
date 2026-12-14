package runner

import "sync"

// Notice is sent from the callback server to the runner waiting on a run.
type Notice struct {
	// Final is set when the page sent its final result.
	Final bool
	// Status is "pass" or "fail" for a final result.
	Status string
}

// Registry routes callback notices to in-progress runs.
type Registry struct {
	mu sync.Mutex
	m  map[int64]chan Notice
}

func NewRegistry() *Registry { return &Registry{m: map[int64]chan Notice{}} }

// Register returns the channel on which notices for runID are delivered.
func (r *Registry) Register(runID int64) <-chan Notice {
	r.mu.Lock()
	defer r.mu.Unlock()
	ch := make(chan Notice, 64)
	r.m[runID] = ch
	return ch
}

func (r *Registry) Unregister(runID int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.m, runID)
}

// Notify delivers n if anyone waits on runID. Heartbeat-style notices are
// dropped when the buffer is full; final notices never are.
func (r *Registry) Notify(runID int64, n Notice) bool {
	r.mu.Lock()
	ch, ok := r.m[runID]
	r.mu.Unlock()
	if !ok {
		return false
	}
	if n.Final {
		// Make room: a final result supersedes queued heartbeats.
		for {
			select {
			case ch <- n:
				return true
			default:
				select {
				case <-ch:
				default:
				}
			}
		}
	}
	select {
	case ch <- n:
	default:
	}
	return true
}
