package pluginpoc

import (
	"context"
	"sync"
	"time"

	"github.com/MoeForge/moejs"
)

// Resources describes one VM generation, not host commits or tool deliveries.
// While busy, all numeric fields still refer to the last completed dispatch.
type Resources struct {
	Busy               bool   `json:"busy"`
	Calls              uint64 `json:"calls"`
	Failures           uint64 `json:"failures"`
	Timeouts           uint64 `json:"timeouts"`
	Cancellations      uint64 `json:"cancellations"`
	QuotaExceeded      uint64 `json:"quotaExceeded"`
	LastDurationMicros int64  `json:"lastDurationMicros"`
	LiveBytes          int64  `json:"liveBytes"`
	AllocatedBytes     int64  `json:"allocatedBytes"`
	MemoryLimitBytes   int64  `json:"memoryLimitBytes"`
	MemoryLimitHits    int64  `json:"memoryLimitHits"`
}

// Shared by a VM and its owner. Readers never touch the VM (even during
// Close), and the writer never holds mu while executing JS or a bridge.
type resourceMonitor struct {
	mu      sync.Mutex
	current Resources
}

func (m *resourceMonitor) Resources() *Resources {
	m.mu.Lock()
	defer m.mu.Unlock()
	copy := m.current
	return &copy
}

func (m *resourceMonitor) begin() time.Time {
	m.mu.Lock()
	m.current.Busy = true
	m.mu.Unlock()
	return time.Now()
}

func (m *resourceMonitor) finish(start time.Time, err error, stats moejs.Stats) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := &m.current
	r.LiveBytes = stats.LiveBytes
	r.AllocatedBytes = stats.AllocatedBytes
	r.MemoryLimitBytes = jsBudget
	r.MemoryLimitHits = stats.MemoryLimitHits
	if start.IsZero() { // Startup seeds the memory counters only.
		return
	}
	r.Busy = false
	r.Calls++
	r.LastDurationMicros = time.Since(start).Microseconds()
	if err != nil {
		r.Failures++
		switch err {
		case context.DeadlineExceeded:
			r.Timeouts++
		case context.Canceled:
			r.Cancellations++
		case ErrQuota:
			r.QuotaExceeded++
		}
	}
}
