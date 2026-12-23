package world

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const spellIconStoneStatue = 2056

type castCheckKey struct{}

// rejectedTrigger names an aura and the spell it triggered that failed CheckCast.
type rejectedTrigger struct{ auraSpell, spell uint32 }

func markCastChecked(ctx context.Context) {
	if passed, ok := ctx.Value(castCheckKey{}).(*atomic.Bool); ok {
		passed.Store(true)
	}
}

// castPeriodicTriggerByCreature casts a periodic aura's spell and ends the aura when the cast fails CheckCast (Spell.cpp:3100-3109).
func (s *Server) castPeriodicTriggerByCreature(ctx context.Context, m *creatureMotion, holder *session, key creatureAuraKey, aura *activeAura, targetGUID uint64, basePoints map[int]int32) {
	passed := new(atomic.Bool)
	s.castCreatureSpellInternalWithBasePoints(context.WithValue(ctx, castCheckKey{}, passed), m, aura.TriggerSpell, targetGUID, true, basePoints, nil, false, 0, 0)
	if passed.Load() || !s.triggerFailureEndsAura(aura) {
		return
	}
	packet := protocol.NewBuffer(12)
	packet.WritePackedGUID(m.GUID)
	packet.WriteU32(0)
	s.broadcastToVisibleSetFromPhase(uint16(protocol.OpcodeMSG_CHANNEL_UPDATE), packet.Bytes(), m.Map, m.InstanceID, m.X, m.Y, m.Z, m.PhaseMask)
	s.endTriggeringAura(holder, key, aura)
}

// castPeriodicTrigger is the player-cast twin of castPeriodicTriggerByCreature.
func (s *session) castPeriodicTrigger(ctx context.Context, holder *session, key creatureAuraKey, aura *activeAura, targetGUID uint64, basePoints []int32) {
	s.rejectedTrigger = rejectedTrigger{}
	s.triggeredByAuraCast, s.triggeredByAuraSpell = true, aura.SpellID
	if basePoints != nil {
		s.castSpellDirectWithBasePoints(ctx, aura.TriggerSpell, targetGUID, basePoints)
	} else {
		s.castSpellDirect(ctx, aura.TriggerSpell, targetGUID)
	}
	s.triggeredByAuraCast, s.triggeredByAuraSpell = false, 0
	if s.server == nil || s.rejectedTrigger != (rejectedTrigger{aura.SpellID, aura.TriggerSpell}) || !s.server.triggerFailureEndsAura(aura) {
		return
	}
	s.sendChannelUpdate(0)
	s.server.endTriggeringAura(holder, key, aura)
}

func (s *Server) triggerFailureEndsAura(aura *activeAura) bool {
	if s.Data == nil {
		return false
	}
	triggering, found, err := s.Data.Spell(aura.SpellID)
	if err != nil || !found || triggering.Attributes&spellAttr0Passive != 0 {
		return false
	}
	triggered, found, err := s.Data.Spell(aura.TriggerSpell)
	return err == nil && found && triggered.AttributesEx1&spellAttr2AutoRepeatFlag == 0
}

func (s *Server) endTriggeringAura(holder *session, key creatureAuraKey, aura *activeAura) {
	if holder != nil {
		holder.castMu.Lock()
		live := holder.activeAuras[aura.SpellID] == aura && !aura.Stopped && aura.TickInFlight
		holder.castMu.Unlock()
		if live {
			holder.expirePlayerAura(aura.SpellID)
		}
		return
	}
	s.auraMu.Lock()
	live := s.activeCreatureAuras[key][aura.SpellID] == aura && !aura.Stopped && aura.TickInFlight
	s.auraMu.Unlock()
	if live {
		(&session{server: s}).expireCreatureAura(key, aura.SpellID, aura.Slot)
	}
}

// unsummonStatue kills a stone statue that finished a cast (Spell.cpp:3920-3935).
func (s *Server) unsummonStatue(ctx context.Context, m *creatureMotion) {
	if s == nil || s.Data == nil || m.CreatedBySpell == 0 || m.Health == 0 {
		return
	}
	if spell, found, err := s.Data.Spell(m.CreatedBySpell); err == nil && found && spell.SpellIconID == spellIconStoneStatue {
		s.creatureInstaKillVictim(ctx, m, m.GUID)
	}
}

func creatureChannelExpired(m *creatureMotion, now time.Time) bool {
	return m.Health > 0 && m.ChannelSpellID != 0 && !m.ChannelUntil.IsZero() && !now.Before(m.ChannelUntil)
}

// loadSightExemptSpells reads the spells that skip line-of-sight checks (SPELL_DISABLE_LOS and the deprecated flag, DisableMgr.cpp:320-383).
func (s *Server) loadSightExemptSpells(ctx context.Context) {
	if s.Data == nil || s.WorldStore == nil || s.WorldStore.DB == nil {
		return
	}
	rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT entry FROM disables WHERE sourceType = 0 AND (flags & 72) <> 0")
	if err != nil {
		if !missingTable(err) && s.Logger != nil {
			s.Logger.Error("disabled spells not loaded", "error", err)
		}
		return
	}
	defer rows.Close()
	spells := make(map[uint32]struct{})
	for rows.Next() {
		var id uint32
		if rows.Scan(&id) == nil {
			spells[id] = struct{}{}
		}
	}
	s.Data.SetSightExemptSpells(spells)
}
