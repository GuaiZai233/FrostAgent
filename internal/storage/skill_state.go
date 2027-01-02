package storage

import (
	"context"
	"sync"

	"golang.org/x/sync/semaphore"
)

// SkillState coordinates skill snapshots and writes across all Store handles for
// one instance. Acquire Mu before starting SQL work or locking a session.
type SkillState struct {
	Mu         skillLock
	Generation uint64
}

// A reader takes one permit, a writer takes all of them. Weighted queues new
// readers behind waiting writers and removes a canceled waiter without leaving
// a goroutine behind a writer that may itself be waiting on SQL.
const skillPermits = 1 << 30

type skillLock struct {
	once    sync.Once
	permits *semaphore.Weighted
}

func (m *skillLock) queue() *semaphore.Weighted {
	m.once.Do(func() { m.permits = semaphore.NewWeighted(skillPermits) })
	return m.permits
}

func (m *skillLock) Lock()                                  { _ = m.queue().Acquire(context.Background(), skillPermits) }
func (m *skillLock) TryLock() bool                          { return m.queue().TryAcquire(skillPermits) }
func (m *skillLock) Unlock()                                { m.permits.Release(skillPermits) }
func (m *skillLock) RLockContext(ctx context.Context) error { return m.queue().Acquire(ctx, 1) }
func (m *skillLock) RUnlock()                               { m.permits.Release(1) }

// SkillState keeps the same coordinator for the lifetime of this DB, including
// runtime replacement and instance deletion while old Store handles still exist.
func (d *DB) SkillState(instanceID string) *SkillState {
	state, _ := d.skillStates.LoadOrStore(instanceID, &SkillState{})
	return state.(*SkillState)
}
