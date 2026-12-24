package world

import "sync"

// bgMutex guards one battleground's state. Work queued with later runs right after the unlock,
// so player rewards, criteria and scripts can read the battleground again.
type bgMutex struct {
	sync.Mutex
	queued []func()
}

func (m *bgMutex) later(f func()) { m.queued = append(m.queued, f) }

func (m *bgMutex) Unlock() {
	queued := m.queued
	m.queued = nil
	m.Mutex.Unlock()
	for _, f := range queued {
		f()
	}
}
