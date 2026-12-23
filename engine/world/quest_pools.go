package world

import (
	"context"
	"database/sql"
	"math/rand"
	"sync"
)

const (
	questPoolDaily = iota
	questPoolWeekly
	questPoolMonthly
	questPoolKinds
)

// questPool is QuestPool: one of the member lists drawn makes all its quests active.
type questPool struct {
	id, numActive uint32
	members       [][]uint32
	active        map[uint32]struct{}
}

// questPoolManager is QuestPoolMgr; mu guards the members and active sets, which the resets redraw.
type questPoolManager struct {
	mu     sync.RWMutex
	pools  [questPoolKinds][]*questPool
	lookup map[uint32]*questPool
}

// regenerate is RegeneratePool (QuestPools.cpp:35-49).
func (p *questPool) regenerate() {
	p.active = map[uint32]struct{}{}
	for i := 0; i < int(p.numActive); i++ {
		j := i + rand.Intn(len(p.members)-i)
		p.members[i], p.members[j] = p.members[j], p.members[i]
		for _, quest := range p.members[i] {
			p.active[quest] = struct{}{}
		}
	}
}

// validateSaved is the saved set check of LoadFromDB (QuestPools.cpp:177-232): a list counts as active when its first quest is saved, and the set is kept only if the count fits.
func (p *questPool) validateSaved(warn func(string, ...any)) bool {
	accounted, count := map[uint32]struct{}{}, uint32(0)
	for i := len(p.members) - 1; i >= 0; i-- {
		member := p.members[i]
		if len(member) == 0 {
			warn("no quest at pool index, index removed", "pool", p.id, "index", i)
			last := len(p.members) - 1
			p.members[i] = p.members[last]
			p.members = p.members[:last]
			continue
		}
		_, status := p.active[member[0]]
		for _, quest := range member {
			if _, saved := p.active[quest]; saved != status {
				warn("saved quest disagrees with its pool index", "pool", p.id, "index", i, "quest", quest, "active", status)
			}
			delete(p.active, quest)
			if status {
				accounted[quest] = struct{}{}
			}
		}
		if status {
			count++
		}
	}
	for quest := range p.active {
		warn("saved quest is not part of the pool", "pool", p.id, "quest", quest)
	}
	p.active = accounted
	return count == p.numActive
}

// saveQuestPools is SaveToDB (QuestPools.cpp:51-64) for the pools given.
func (s *Server) saveQuestPools(ctx context.Context, pools []*questPool, drop []uint32) {
	if s.CharactersStore == nil || s.CharactersStore.DB == nil || len(pools)+len(drop) == 0 {
		return
	}
	tx, err := s.CharactersStore.DB.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer tx.Rollback()
	for _, pool := range drop {
		_, _ = tx.ExecContext(ctx, "DELETE FROM pool_quest_save WHERE pool_id = ?", pool)
	}
	for _, pool := range pools {
		_, _ = tx.ExecContext(ctx, "DELETE FROM pool_quest_save WHERE pool_id = ?", pool.id)
		for quest := range pool.active {
			_, _ = tx.ExecContext(ctx, "INSERT INTO pool_quest_save (pool_id, quest_id) VALUES (?, ?)", pool.id, quest)
		}
	}
	_ = tx.Commit()
}

// loadQuestPools is QuestPoolMgr::LoadFromDB (QuestPools.cpp:66-257).
func (s *Server) loadQuestPools(ctx context.Context) {
	if s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	reject := func(message string, args ...any) {
		if s.Logger != nil {
			s.Logger.Error("quest pools: "+message, args...)
		}
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, `SELECT qpm.questId, qpm.poolId, qpm.poolIndex, COALESCE(qpt.numActive, 0), qt.ID, COALESCE(qt.Flags, 0), COALESCE(qta.SpecialFlags, 0)
		FROM quest_pool_members AS qpm
		LEFT JOIN quest_pool_template AS qpt ON qpm.poolId = qpt.poolId
		LEFT JOIN quest_template AS qt ON qt.ID = qpm.questId
		LEFT JOIN quest_template_addon AS qta ON qta.ID = qpm.questId
		ORDER BY qpm.questId`)
	if err != nil {
		return
	}
	m := &questPoolManager{lookup: map[uint32]*questPool{}}
	byID, order := map[uint32]*questPool{}, []*questPool(nil)
	found := false
	for rows.Next() {
		found = true
		var quest, id, numActive uint32
		var index uint8
		var template sql.NullInt64
		var flags, specialFlags int64
		if err := rows.Scan(&quest, &id, &index, &numActive, &template, &flags, &specialFlags); err != nil {
			reject("member row skipped", "error", err)
			continue
		}
		kind := questPoolMonthly
		switch {
		case !template.Valid:
			reject("quest does not exist", "quest", quest, "pool", id)
			continue
		case flags&questFlagsDaily != 0:
			kind = questPoolDaily
		case flags&questFlagsWeekly != 0:
			kind = questPoolWeekly
		case specialFlags&questSpecialMonthly == 0:
			reject("quest is neither daily, weekly nor monthly", "quest", quest, "pool", id)
			continue
		}
		pool := byID[id]
		if pool == nil {
			pool = &questPool{id: id, numActive: numActive, active: map[uint32]struct{}{}}
			byID[id], order = pool, append(order, pool)
			m.pools[kind] = append(m.pools[kind], pool)
		}
		for int(index) >= len(pool.members) {
			pool.members = append(pool.members, nil)
		}
		pool.members[index] = append(pool.members[index], quest)
	}
	rows.Close()
	unknown := map[uint32]struct{}{}
	if s.CharactersStore != nil && s.CharactersStore.DB != nil && found {
		if rows, err := s.CharactersStore.DB.QueryContext(ctx, "SELECT pool_id, quest_id FROM pool_quest_save"); err == nil {
			for rows.Next() {
				var id, quest uint32
				if rows.Scan(&id, &quest) != nil {
					continue
				}
				if pool := byID[id]; pool != nil {
					pool.active[quest] = struct{}{}
				} else {
					unknown[id] = struct{}{}
				}
			}
			rows.Close()
		}
	}
	drop := make([]uint32, 0, len(unknown))
	for id := range unknown {
		reject("saved pool does not exist, deleted", "pool", id)
		drop = append(drop, id)
	}
	var changed []*questPool
	for _, pool := range order {
		if uint32(len(pool.members)) < pool.numActive {
			reject("pool requests more quests than it has, reduced", "pool", pool.id, "requested", pool.numActive, "members", len(pool.members))
			pool.numActive = uint32(len(pool.members))
		}
		if len(pool.active) == 0 || !pool.validateSaved(reject) {
			pool.numActive = min(pool.numActive, uint32(len(pool.members)))
			pool.regenerate()
			changed = append(changed, pool)
		}
		for _, member := range pool.members {
			for _, quest := range member {
				m.lookup[quest] = pool
			}
		}
	}
	s.saveQuestPools(ctx, changed, drop)
	s.questPools = m
}

// changeQuestPools is QuestPoolMgr::Regenerate (QuestPools.cpp:259-268) for the pools of one reset.
func (s *Server) changeQuestPools(ctx context.Context, kind int) {
	if s == nil || s.questPools == nil {
		return
	}
	m := s.questPools
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, pool := range m.pools[kind] {
		pool.regenerate()
	}
	s.saveQuestPools(ctx, m.pools[kind], nil)
}

// questPoolActive is QuestPoolMgr::IsQuestActive (QuestPools.cpp:287-294); a quest in no pool is always active.
func (s *Server) questPoolActive(questID uint32) bool {
	if s == nil || s.questPools == nil {
		return true
	}
	s.questPools.mu.RLock()
	defer s.questPools.mu.RUnlock()
	pool := s.questPools.lookup[questID]
	if pool == nil {
		return true
	}
	_, active := pool.active[questID]
	return active
}
