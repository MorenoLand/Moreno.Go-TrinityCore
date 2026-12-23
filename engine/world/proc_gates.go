package world

import (
	"context"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

const (
	spellAttr3IgnoreProcSubclassMask uint32 = 0x00000002 // SharedDefines.h:524
	spellAttr0CUDontBreakStealth     uint32 = 0x00000040 // SpellInfo.h:184
	conditionSourceSpellProc                = 24         // CONDITION_SOURCE_TYPE_SPELL_PROC
)

// auraProcAllowed runs the stealth, conditions and equipment checks of Aura::GetProcEffectMask (SpellAuras.cpp:2067-2146).
func (s *session) auraProcAllowed(ctx context.Context, auraSpell wotlk.Spell, ev procEventInfo, actionTargetGUID uint64) bool {
	return !s.server.stealthProcPrevented(auraSpell, ev) && s.server.spellProcConditionsMet(ctx, auraSpell.ID, ev.actorGUID, actionTargetGUID) && s.auraProcEquipmentFits(ctx, auraSpell, ev)
}

// stealthProcPrevented reports a stealth aura facing a spell marked as not breaking stealth.
func (s *Server) stealthProcPrevented(auraSpell wotlk.Spell, ev procEventInfo) bool {
	return ev.eventSpell != nil && spellHasAura(auraSpell, spellAuraModStealth) && s.getSpellCustomAttr(ev.eventSpell.ID)&spellAttr0CUDontBreakStealth != 0
}

// auraProcEquipmentFits requires a passive aura's weapon or shield in the slot the event came from.
func (s *session) auraProcEquipmentFits(ctx context.Context, auraSpell wotlk.Spell, ev procEventInfo) bool {
	if auraSpell.Attributes&spellAttributePassive == 0 || auraSpell.EquippedItemClass == -1 || auraSpell.AttributesEx3&spellAttr3IgnoreProcSubclassMask != 0 {
		return true
	}
	switch auraSpell.EquippedItemClass {
	case itemClassWeapon:
		return procEventHasDamageInfo(ev) && s.attackFitsAuraRequirement(ctx, auraSpell, ev.attackType)
	case itemClassArmor:
		if s.player.UnitFlags2&unitFlag2DisarmOffhand != 0 {
			return false
		}
		for _, item := range s.loadUseableEquippedItems(ctx) {
			if item.slot == equipSlotOffhand {
				info, ok := s.getItemTemplateClassInfo(ctx, item.entry)
				return ok && isItemFitToSpell(auraSpell, info.Class, info.SubClass, info.InvType)
			}
		}
	}
	return false
}

// loadSpellProcConditions reads the conditions rows keyed by a proc aura's spell.
func (s *Server) loadSpellProcConditions(ctx context.Context) map[uint32][]conditionRow {
	s.spellProcConditionsOnce.Do(func() {
		s.spellProcConditions = map[uint32][]conditionRow{}
		if s.WorldStore == nil || s.WorldStore.DB == nil {
			return
		}
		rows, err := s.WorldStore.DB.QueryContext(ctx, "SELECT SourceEntry, ElseGroup, ConditionTypeOrReference, ConditionTarget, ConditionValue1, ConditionValue2, ConditionValue3, NegativeCondition FROM conditions WHERE SourceTypeOrReferenceId = ? ORDER BY SourceEntry, ElseGroup", conditionSourceSpellProc)
		if err != nil {
			s.Logger.Error("spell proc conditions", "error", err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var spellID uint32
			var row conditionRow
			if err := rows.Scan(&spellID, &row.ElseGroup, &row.ConditionType, &row.ConditionTarget, &row.Value1, &row.Value2, &row.Value3, &row.Negative); err != nil {
				s.Logger.Error("spell proc conditions", "error", err)
				return
			}
			s.spellProcConditions[spellID] = append(s.spellProcConditions[spellID], row)
		}
		if err := rows.Err(); err != nil {
			s.Logger.Error("spell proc conditions", "error", err)
		}
	})
	return s.spellProcConditions
}

// spellProcConditionsMet evaluates those rows with the actor as target 0 and the action target as target 1.
func (s *Server) spellProcConditionsMet(ctx context.Context, spellID uint32, actorGUID, actionTargetGUID uint64) bool {
	conditions := s.loadSpellProcConditions(context.WithoutCancel(ctx))[spellID]
	if len(conditions) == 0 {
		return true
	}
	actor := s.findSessionByGUID(actorGUID)
	if actor == nil || actor.player == nil {
		return false
	}
	entry := uint32(0)
	if m := s.findCreatureMotion(actor.player.Map, actor.player.InstanceID, actionTargetGUID); m != nil {
		entry = m.Entry
	}
	met, err := actor.evalConditionGroups(ctx, conditions, func(ctx context.Context, row conditionRow) (bool, error) {
		return actor.evalCondition(ctx, row, entry, actionTargetGUID)
	})
	return err == nil && met
}
