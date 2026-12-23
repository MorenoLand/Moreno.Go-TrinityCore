package world

import (
	"context"
	"slices"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

type petSpellEvent struct {
	Spell   uint32
	Learned bool
}

// petSpellBook is the m_spells map of a pet while it learns or unlearns spells (Pet.cpp:1346-1600).
type petSpellBook struct {
	session *session
	petID   uint32
	active  map[uint32]uint8
	stored  map[uint32]struct{}
	events  []petSpellEvent
}

// learn is Pet::learnSpell over Pet::addSpell (Pet.cpp:1346-1500): a higher rank replaces the known one and keeps its autocast state.
func (b *petSpellBook) learn(spellID uint32) bool {
	server := b.session.server
	if _, known := b.active[spellID]; known {
		return false
	}
	if _, found, err := server.Data.Spell(spellID); err != nil || !found {
		return false
	}
	active, first := b.session.petLearnActiveState(spellID), server.getFirstSpellInChain(spellID)
	for _, known := range b.known() {
		if server.getFirstSpellInChain(known) != first {
			continue
		}
		if !server.spellIsHigherRank(spellID, known) {
			return false
		}
		active = b.active[known]
		b.unlearn(known, false)
		break
	}
	b.active[spellID] = active
	b.events = append(b.events, petSpellEvent{Spell: spellID, Learned: true})
	return true
}

// unlearn is Pet::unlearnSpell (Pet.cpp:1541-1600); learnPrevious falls back to the rank below.
func (b *petSpellBook) unlearn(spellID uint32, learnPrevious bool) {
	if _, known := b.active[spellID]; !known {
		return
	}
	delete(b.active, spellID)
	if previous := b.session.server.getPrevSpellInChain(spellID); learnPrevious && previous != 0 {
		b.learn(previous)
	}
	b.events = append(b.events, petSpellEvent{Spell: spellID})
}

func (b *petSpellBook) known() []uint32 {
	spells := make([]uint32, 0, len(b.active))
	for spellID := range b.active {
		spells = append(spells, spellID)
	}
	slices.Sort(spells)
	return spells
}

// petDefaultSpells is SpellMgr::GetPetDefaultSpellsEntry (SpellMgr.cpp:2247-2379): the pet's own spells its family does not already teach.
func (s *Server) petDefaultSpells(ctx context.Context, entry uint32) (family uint32, defaults []uint32) {
	var spellData uint32
	if err := s.WorldStore.DB.QueryRowContext(ctx, "SELECT COALESCE(family, 0), COALESCE(PetSpellDataId, 0) FROM creature_template WHERE entry = ?", entry).Scan(&family, &spellData); err != nil {
		return 0, nil
	}
	if spellData != 0 {
		if spells, found, err := s.Data.CreatureSpellData(spellData); err == nil && found {
			defaults = append(defaults, spells[:]...)
		}
	} else if summoned, err := s.Data.SpellSummonsCreature(entry); err == nil && summoned {
		spells := s.loadCreatureSpellsIndexed(ctx, entry)
		defaults = append(defaults, spells[:4]...)
	}
	levelup, _ := s.Data.PetLevelupSpells(family)
	for _, spell := range levelup {
		for i := range defaults {
			if defaults[i] == spell.Spell {
				defaults[i] = 0
			}
		}
	}
	return family, defaults
}

// loadPetSpellBook reads the stored pet_spell rows.
func (s *session) loadPetSpellBook(ctx context.Context, petID uint32) *petSpellBook {
	if s == nil || s.server == nil || s.server.Data == nil || petID == 0 || s.server.CharactersStore == nil || s.server.CharactersStore.DB == nil || s.server.WorldStore == nil || s.server.WorldStore.DB == nil {
		return nil
	}
	rows, err := s.server.CharactersStore.DB.QueryContext(ctx, "SELECT spell, active FROM pet_spell WHERE guid = ?", petID)
	if err != nil {
		s.debug("pet spell list failed", "account", s.accountName, "petID", petID, "error", err)
		return nil
	}
	defer rows.Close()
	book := &petSpellBook{session: s, petID: petID, active: make(map[uint32]uint8), stored: make(map[uint32]struct{})}
	for rows.Next() {
		var spellID uint32
		var active uint8
		if rows.Scan(&spellID, &active) == nil && spellID != 0 {
			book.active[spellID], book.stored[spellID] = petSpellActiveByte(active), struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		s.debug("pet spell list failed", "account", s.accountName, "petID", petID, "error", err)
		return nil
	}
	return book
}

// initPetLevelSpells is Pet::InitLevelupSpellsForLevel (Pet.cpp:1502-1539) over the stored pet_spell rows.
func (s *session) initPetLevelSpells(ctx context.Context, petID, entry, level uint32) *petSpellBook {
	book := s.loadPetSpellBook(ctx, petID)
	if book == nil {
		return nil
	}
	family, defaults := s.server.petDefaultSpells(ctx, entry)
	levelup, _ := s.server.Data.PetLevelupSpells(family)
	for i := len(levelup) - 1; i >= 0; i-- {
		if levelup[i].Level > level {
			book.unlearn(levelup[i].Spell, true)
		} else {
			book.learn(levelup[i].Spell)
		}
	}
	for _, spellID := range defaults {
		spell, found, err := s.server.Data.Spell(spellID)
		if err != nil || !found {
			continue
		}
		if spell.SpellLevel > level {
			book.unlearn(spellID, true)
		} else {
			book.learn(spellID)
		}
	}
	book.save(ctx)
	return book
}

// loadPetSpells is the spell leg of a pet's creation or load: family passives, then the level spells (Pet.cpp:383-384).
func (s *session) loadPetSpells(ctx context.Context, petID, entry, level uint32) *petSpellBook {
	s.learnPetFamilyPassives(ctx, petID, entry)
	return s.initPetLevelSpells(ctx, petID, entry, level)
}

// save writes the changed rows and the bar: learned spells take a slot in learn order, unknown ones are cleared (Pet::addSpell, Pet.cpp:1466-1469; Pet::removeSpell, Pet.cpp:1590-1597; Pet::CleanupActionBar, Pet.cpp:1602-1616).
func (b *petSpellBook) save(ctx context.Context) {
	s, cdb := b.session, b.session.server.CharactersStore.DB
	for spellID := range b.stored {
		if _, known := b.active[spellID]; !known {
			_, _ = cdb.ExecContext(ctx, "DELETE FROM pet_spell WHERE guid = ? AND spell = ?", b.petID, spellID)
		}
	}
	for _, spellID := range b.known() {
		if _, known := b.stored[spellID]; !known {
			_, _ = cdb.ExecContext(ctx, "INSERT OR REPLACE INTO pet_spell (guid, spell, active) VALUES (?, ?, ?)", b.petID, spellID, b.active[spellID])
		}
	}
	slots, ok := s.loadPetActionBar(ctx, cdb, b.petID, s.playerGUID)
	if !ok {
		return
	}
	original := slots
	for _, event := range b.events {
		if event.Learned {
			slots, _ = s.addSpellToPetActionBar(slots, event.Spell)
		}
	}
	for i, slot := range slots {
		if _, known := b.active[slot&0x00FFFFFF]; slot&0x00FFFFFF != 0 && petSpellActionType(uint8(slot>>24)) && !known {
			slots[i] = makePetActionSlot(petActionPassive, 0)
		}
	}
	if slots != original {
		savePetActionBar(ctx, cdb, b.petID, s.playerGUID, slots)
	}
}

// sendEvents writes the learned and unlearned packets in the order the changes happened.
func (b *petSpellBook) sendEvents() {
	if b == nil {
		return
	}
	for _, event := range b.events {
		opcode := protocol.OpcodeSMSG_PET_UNLEARNED_SPELL
		if event.Learned {
			opcode = protocol.OpcodeSMSG_PET_LEARNED_SPELL
		}
		buf := protocol.NewBuffer(4)
		buf.WriteU32(event.Spell)
		_ = b.session.write(uint16(opcode), buf.Bytes(), true)
	}
}

// syncLive carries the changes to the summoned pet: its spell and autocast lists, the auras of forgotten spells and newly learned passives.
func (b *petSpellBook) syncLive(ctx context.Context) (motion *creatureMotion) {
	if b == nil || b.session.player == nil || b.session.player.PetGUID == 0 || len(b.events) == 0 {
		return nil
	}
	s := b.session
	s.server.motionMu.Lock()
	motion = s.server.findCreatureMotionLocked(s.player.Map, s.player.InstanceID, s.player.PetGUID)
	if motion == nil || motion.PetID != b.petID {
		s.server.motionMu.Unlock()
		return nil
	}
	forgotten := func(spellID uint32) bool { _, known := b.active[spellID]; return !known }
	motion.Spells = slices.DeleteFunc(slices.Clone(motion.Spells), forgotten)
	motion.AutocastSpells = slices.DeleteFunc(slices.Clone(motion.AutocastSpells), forgotten)
	for _, event := range b.events {
		if !event.Learned || forgotten(event.Spell) {
			continue
		}
		if !slices.Contains(motion.Spells, event.Spell) {
			motion.Spells = append(motion.Spells, event.Spell)
		}
		if b.active[event.Spell] == petActionEnabled && !slices.Contains(motion.AutocastSpells, event.Spell) {
			motion.AutocastSpells = append(motion.AutocastSpells, event.Spell)
		}
	}
	key, petGUID := creatureAuraKeyForMotion(motion), motion.GUID
	s.server.motionMu.Unlock()
	for _, event := range b.events {
		if !event.Learned && forgotten(event.Spell) {
			s.server.removeCreatureAura(key, event.Spell)
		}
	}
	s.castPetPassiveSpells(ctx, b.petID, petGUID)
	return motion
}
