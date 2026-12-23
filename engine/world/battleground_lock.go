package world

import (
	"sync"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
)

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

// endBattlegroundLater queues the shared Battleground::EndBattleground tail
// (Battleground.cpp:667-802): statistics and criteria, the per-player arms and the end event.
func (s *Server) endBattlegroundLater(mu *bgMutex, mapID, bgTypeID, winner uint32) {
	mu.later(func() {
		s.endBattlegroundRoster(mapID, bgTypeID, s.creditBattlegroundWin(mapID, winner), winner)
		s.triggerBGEvent(mapID, scripting.BGEventOnEnd, winner)
	})
}
