package world

import (
	"context"
	"math/rand"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	mirrorTimerFatigue uint32 = 0
	mirrorTimerBreath  uint32 = 1
	mirrorTimerFire    uint32 = 2

	maxFatigueTimerMs int32 = 60000  // 1 minute in 3.3.5 (Player.cpp:819)
	maxBreathTimerMs  int32 = 180000 // 3 minutes in 3.3.5 (Player.cpp:826)
	maxFireTimerMs    int32 = 1000   // 1 second in 3.3.5 (Player.cpp:834)
)

// buildStartMirrorTimer builds SMSG_START_MIRROR_TIMER (0x1D9).
// Mirrors TrinityCore WorldPackets::Misc::StartMirrorTimer::Write.
func buildStartMirrorTimer(timerType uint32, value, maxValue uint32, scale int32, paused bool, spellID uint32) []byte {
	buf := protocol.NewBuffer(21)
	buf.WriteU32(timerType)
	buf.WriteU32(value)
	buf.WriteU32(maxValue)
	buf.WriteI32(scale)
	if paused {
		buf.WriteU8(1)
	} else {
		buf.WriteU8(0)
	}
	buf.WriteU32(spellID)
	return buf.Bytes()
}

// buildPauseMirrorTimer builds SMSG_PAUSE_MIRROR_TIMER (0x1DA).
func buildPauseMirrorTimer(timerType uint32, paused bool) []byte {
	buf := protocol.NewBuffer(5)
	buf.WriteU32(timerType)
	if paused {
		buf.WriteU8(1)
	} else {
		buf.WriteU8(0)
	}
	return buf.Bytes()
}

// buildStopMirrorTimer builds SMSG_STOP_MIRROR_TIMER (0x1DB).
func buildStopMirrorTimer(timerType uint32) []byte {
	buf := protocol.NewBuffer(4)
	buf.WriteU32(timerType)
	return buf.Bytes()
}

func (s *session) sendMirrorTimer(timerType uint32, value, maxValue uint32, scale int32) {
	pkt := buildStartMirrorTimer(timerType, value, maxValue, scale, false, 0)
	_ = s.write(uint16(protocol.OpcodeSMSG_START_MIRROR_TIMER), pkt, true)
}

func (s *session) stopMirrorTimer(timerType uint32) {
	pkt := buildStopMirrorTimer(timerType)
	_ = s.write(uint16(protocol.OpcodeSMSG_STOP_MIRROR_TIMER), pkt, true)
}

// breathTimerMax mirrors Player::getMaxTimer(BREATH_TIMER) (Player.cpp:824-831):
// 3 minutes scaled by the MOD_WATER_BREATHING (155) aura multiplier. Only the
// WATER_BREATHING (82) aura disables the timer; 155 extends it, it never
// disables it.
func (s *session) breathTimerMax() int32 {
	return int32(float32(maxBreathTimerMs) * s.auraMultiplier(spellAuraModWaterBreathing))
}

// handleEnterSwimming initializes breath countdown if water breathing is not active.
func (s *session) handleEnterSwimming() {
	if s.player == nil || s.player.Health == 0 {
		return
	}
	// Water breathing check (Player.cpp:827): only SPELL_AURA_WATER_BREATHING
	// (82) disables the timer; SPELL_AURA_MOD_WATER_BREATHING (155) scales it.
	if s.hasAuraType(spellAuraWaterBreathing) {
		s.breathTimer = -1
		return
	}
	if (s.player.ExtraFlags&playerExtraGMOn != 0) || (s.player.PlayerFlags&playerFlagGM != 0) || s.security > 0 {
		s.breathTimer = -1
		return
	}
	maxBreath := s.breathTimerMax()
	if s.breathTimer <= 0 {
		s.breathTimer = maxBreath
	}
	s.lastBreathTick = time.Now()
	s.sendMirrorTimer(mirrorTimerBreath, uint32(s.breathTimer), uint32(maxBreath), -1)
}

// handleExitSwimming switches breath mirror timer into regen mode (+10 scale) until full.
func (s *session) handleExitSwimming() {
	maxBreath := s.breathTimerMax()
	if s.breathTimer != -1 && s.breathTimer < maxBreath {
		s.lastBreathTick = time.Now()
		s.sendMirrorTimer(mirrorTimerBreath, uint32(s.breathTimer), uint32(maxBreath), 10)
	} else if s.breathTimer >= maxBreath {
		s.breathTimer = -1
		s.stopMirrorTimer(mirrorTimerBreath)
	}
}

// playerLiquidCollisionHeight is the GetCollisionHeight() argument
// WorldObject::UpdatePositionData (Object.cpp:1088-1093) passes to
// the terrain-status query: Unit::GetCollisionHeight
// (Unit.cpp:14122-14146), model/mount/scale specific, with
// DEFAULT_COLLISION_HEIGHT (Object.h:69) when the model resolves to
// zero or no DBC row exists. It sets the UNDER_WATER threshold
// (liquid depth > collisionHeight), so the flat default misreads
// the in/under-water boundary for large or small models.
func (s *session) playerLiquidCollisionHeight() float32 {
	if h, found, err := playerCollisionHeightFor(s); err == nil && found && h > 0 {
		return h
	}
	return terrainDefaultCollisionHeight
}

// updateLiquidSpell is the liquid-aura leg of
// Unit::ProcessTerrainStatusUpdate (Unit.cpp:3294-3320): when the liquid
// the player swims in changes, the old liquid's spell is removed and
// the new liquid's SpellID is cast (triggered, on self), skipping the
// cast for game masters. _lastLiquid is set before the cast to avoid
// infinite loops. The strip half of that function lives on the swim
// transitions in handleMovement (Player::SetInWater, Player.cpp:2401).
// Only the deployed LiquidType.dbc carries SpellID (disk wins over the
// seed store), so in a seed-only deployment no liquid spell exists to
// cast and the entry still tracks for the remove leg.
func (s *session) updateLiquidSpell(ctx context.Context) {
	if s == nil || s.player == nil || s.server == nil || s.server.Data == nil {
		return
	}
	// Unit::ProcessTerrainStatusUpdate (Unit.cpp:3304-3307): the liquid
	// the player swims in is the server-computed liquid status, not the
	// client swimming flag — a player under water without the flag
	// (jumping under water with the flag absent, movement.go:1062-1066)
	// still swaps liquid spells, and a player who clears the flag while
	// still submerged keeps the current liquid's spell. The callers run
	// on swim transitions and liquid-cell changes; the swap itself is a
	// no-op unless the liquid changed.
	var curEntry uint32
	if terrainStatus := s.server.mapFullTerrainStatus(s.player.Map, s.player.X, s.player.Y, s.player.Z, liquidTypeAll, s.playerLiquidCollisionHeight()); terrainStatus.liquidStatus&(liquidStatusInWater|liquidStatusUnderWater) != 0 {
		curEntry = terrainStatus.liquidInfo.entry
	}
	if curEntry == s.lastLiquidEntry {
		return
	}
	if s.lastLiquidEntry != 0 {
		if oldSpell, ok := s.server.Data.LiquidTypeSpellID(s.lastLiquidEntry); ok && oldSpell != 0 {
			s.removeAura(oldSpell)
		}
	}
	// Unit.cpp:3313: set _lastLiquid before casting to avoid loops.
	s.lastLiquidEntry = curEntry
	if curEntry == 0 {
		return
	}
	if (s.player.ExtraFlags&playerExtraGMOn != 0) || (s.player.PlayerFlags&playerFlagGM != 0) {
		return
	}
	if spellID, ok := s.server.Data.LiquidTypeSpellID(curEntry); ok && spellID != 0 {
		s.castSpellDirect(ctx, spellID, s.playerGUID)
	}
}

// refreshBreathMirrorTimer mirrors the HandleWaterBreathing arm of
// Player::UpdateMirrorTimers (Player.cpp:841-846): a water-breathing aura
// apply/remove desyncs the mirror timers so the next HandleDrowning resends
// the breath timer state. Go pushes the transition immediately instead of
// waiting for the next drowning tick: gaining the aura while swimming stops
// the breath countdown now; losing it while swimming restarts the countdown
// now. Only SPELL_AURA_WATER_BREATHING (82) drives it — aura 155 only
// scales the max (HandleNoImmediateEffect, SpellAuraEffects.cpp:220).
func (s *session) refreshBreathMirrorTimer() {
	if s == nil || s.player == nil || !s.isSwimming {
		return
	}
	if s.hasAuraType(spellAuraWaterBreathing) {
		if s.breathTimer != -1 {
			s.breathTimer = -1
			s.stopMirrorTimer(mirrorTimerBreath)
		}
		return
	}
	if s.breathTimer == -1 {
		maxBreath := s.breathTimerMax()
		s.breathTimer = maxBreath
		s.lastBreathTick = time.Now()
		s.sendMirrorTimer(mirrorTimerBreath, uint32(s.breathTimer), uint32(maxBreath), -1)
	}
}

// handleDrowningTick updates breath countdown or deals drowning environmental damage.
// Mirrors TrinityCore Player::HandleDrowning (Player.cpp:860-900).
func (s *session) handleDrowningTick(ctx context.Context, now time.Time) {
	if s.player == nil || s.player.Health == 0 {
		if s.breathTimer != -1 {
			s.breathTimer = -1
			s.stopMirrorTimer(mirrorTimerBreath)
		}
		return
	}

	if s.isSwimming {
		// Water breathing check (Player.cpp:827)
		if s.hasAuraType(spellAuraWaterBreathing) || (s.player.ExtraFlags&playerExtraGMOn != 0) || (s.player.PlayerFlags&playerFlagGM != 0) || s.security > 0 {
			if s.breathTimer != -1 {
				s.breathTimer = -1
				s.stopMirrorTimer(mirrorTimerBreath)
			}
			return
		}

		if s.breathTimer == -1 {
			s.breathTimer = s.breathTimerMax()
			s.lastBreathTick = now
			s.sendMirrorTimer(mirrorTimerBreath, uint32(s.breathTimer), uint32(s.breathTimerMax()), -1)
			return
		}

		if s.lastBreathTick.IsZero() {
			s.lastBreathTick = now
			return
		}

		diffMs := int32(now.Sub(s.lastBreathTick).Milliseconds())
		if diffMs <= 0 {
			return
		}
		s.lastBreathTick = now
		s.breathTimer -= diffMs

		if s.breathTimer < 0 {
			// Drowning tick (Player.cpp:879-885): re-arm to 1 second so damage
			// fires per second like C++, not once per world tick, and add the
			// urand(0, level-1) term. Level is floored at 1: rand.Intn(0)
			// panics, and C++ urand(0, level-1) is degenerate at level 0.
			s.breathTimer += 1000
			level := int(s.player.Level)
			if level < 1 {
				level = 1
			}
			damage := s.player.MaxHealth/5 + uint32(rand.Intn(level))
			s.environmentalDamage(ctx, damageDrowning, damage)
		}
	} else if s.breathTimer != -1 {
		// Regenerate breath at 10x speed when surfaced (Player.cpp:894)
		if s.lastBreathTick.IsZero() {
			s.lastBreathTick = now
			return
		}
		diffMs := int32(now.Sub(s.lastBreathTick).Milliseconds())
		if diffMs <= 0 {
			return
		}
		s.lastBreathTick = now
		s.breathTimer += 10 * diffMs
		if s.breathTimer >= s.breathTimerMax() {
			s.breathTimer = -1
			s.stopMirrorTimer(mirrorTimerBreath)
		}
	}
}

// handleEnterDarkWater initializes fatigue countdown if fatigue is not disabled.
func (s *session) handleEnterDarkWater() {
	if s.player == nil {
		return
	}
	// Denveous's Marker AX3: GM / security check (Player.cpp:817)
	if (s.player.ExtraFlags&playerExtraGMOn != 0) || (s.player.PlayerFlags&playerFlagGM != 0) || s.security > 0 {
		s.fatigueTimer = -1
		return
	}
	// In flight (Player.cpp:24539)
	if s.isInFlight() {
		s.fatigueTimer = -1
		return
	}
	// Dead and not a ghost
	isGhost := s.player.PlayerFlags&playerFlagGhost != 0
	if s.player.Health == 0 && !isGhost {
		s.fatigueTimer = -1
		return
	}
	if s.fatigueTimer <= 0 {
		s.fatigueTimer = maxFatigueTimerMs
	}
	s.lastFatigueTick = time.Now()
	s.sendMirrorTimer(mirrorTimerFatigue, uint32(s.fatigueTimer), uint32(maxFatigueTimerMs), -1)
}

// handleExitDarkWater switches fatigue mirror timer into regen mode (+10 scale) until full.
func (s *session) handleExitDarkWater() {
	if s.fatigueTimer != -1 && s.fatigueTimer < maxFatigueTimerMs {
		s.lastFatigueTick = time.Now()
		s.sendMirrorTimer(mirrorTimerFatigue, uint32(s.fatigueTimer), uint32(maxFatigueTimerMs), 10)
	} else if s.fatigueTimer >= maxFatigueTimerMs {
		s.fatigueTimer = -1
		s.stopMirrorTimer(mirrorTimerFatigue)
	}
}

// setInDarkWater sets whether the session is currently in dark water (fatigue zone).
func (s *session) setInDarkWater(darkWater bool) {
	if s.inDarkWater == darkWater {
		return
	}
	s.inDarkWater = darkWater
	if darkWater {
		s.handleEnterDarkWater()
	} else {
		s.handleExitDarkWater()
	}
}

// handleFatigueTick updates fatigue countdown or deals exhaustion environmental damage / teleports ghost.
// Mirrors TrinityCore Player::HandleDrowning (Player.cpp:901-937).
func (s *session) handleFatigueTick(ctx context.Context, now time.Time) {
	if s.player == nil {
		if s.fatigueTimer != -1 {
			s.fatigueTimer = -1
			s.stopMirrorTimer(mirrorTimerFatigue)
		}
		return
	}

	isGhost := s.player.PlayerFlags&playerFlagGhost != 0
	if s.player.Health == 0 && !isGhost {
		if s.fatigueTimer != -1 {
			s.fatigueTimer = -1
			s.stopMirrorTimer(mirrorTimerFatigue)
		}
		return
	}

	if s.inDarkWater {
		// Fatigue immunity / bypass check (GM or flight)
		if (s.player.ExtraFlags&playerExtraGMOn != 0) || (s.player.PlayerFlags&playerFlagGM != 0) || s.security > 0 || s.isInFlight() {
			if s.fatigueTimer != -1 {
				s.fatigueTimer = -1
				s.stopMirrorTimer(mirrorTimerFatigue)
			}
			return
		}

		if s.fatigueTimer == -1 {
			s.fatigueTimer = maxFatigueTimerMs
			s.lastFatigueTick = now
			s.sendMirrorTimer(mirrorTimerFatigue, uint32(s.fatigueTimer), uint32(maxFatigueTimerMs), -1)
			return
		}

		if s.lastFatigueTick.IsZero() {
			s.lastFatigueTick = now
			return
		}

		diffMs := int32(now.Sub(s.lastFatigueTick).Milliseconds())
		if diffMs <= 0 {
			return
		}
		s.lastFatigueTick = now
		s.fatigueTimer -= diffMs

		if s.fatigueTimer < 0 {
			// Fatigue timer depleted (Player.cpp:914-924):
			// Reset timer to 1 second so damage ticks every 1000ms
			s.fatigueTimer += 1000
			if s.player.Health > 0 && !isGhost {
				// Player.cpp:916-917: GetMaxHealth()/5 + urand(0, level-1).
				// Level is floored at 1: rand.Intn(0) panics, and C++
				// urand(0, level-1) is degenerate at level 0.
				level := int(s.player.Level)
				if level < 1 {
					level = 1
				}
				damage := s.player.MaxHealth/5 + uint32(rand.Intn(level))
				s.environmentalDamage(ctx, damageExhausted, damage)
			} else if isGhost {
				s.repopAtGraveyard(ctx)
			}
		}
	} else if s.fatigueTimer != -1 {
		// Regenerate fatigue at 10x speed when out of dark water (Player.cpp:932)
		if s.lastFatigueTick.IsZero() {
			s.lastFatigueTick = now
			return
		}
		diffMs := int32(now.Sub(s.lastFatigueTick).Milliseconds())
		if diffMs <= 0 {
			return
		}
		s.lastFatigueTick = now
		s.fatigueTimer += 10 * diffMs
		if s.fatigueTimer >= maxFatigueTimerMs || s.player.Health == 0 {
			s.fatigueTimer = -1
			s.stopMirrorTimer(mirrorTimerFatigue)
		}
	}
}

// setInLava tracks lava contact (TC Player::ProcessTerrainStatusUpdate,
// Player.cpp:24547-24551: UNDERWATER_INLAVA). Entering lava arms the fire
// timer at its 1s max; leaving it disables the timer silently — C++
// never sends a FIRE_TIMER start or stop packet (Player.cpp:940-960).
func (s *session) setInLava(inLava bool) {
	if s.inLava == inLava {
		return
	}
	s.inLava = inLava
	if inLava {
		if s.fireTimer == -1 {
			s.fireTimer = maxFireTimerMs
		}
		s.lastFireTick = time.Now()
	} else {
		s.fireTimer = -1
	}
}

// handleFireTick is the FIRE_TIMER leg of Player::HandleDrowning
// (Player.cpp:939-960): while in lava contact the 1s timer counts down
// and each expiry deals urand(600, 700) DAMAGE_LAVA, re-arming to 1s.
// The liquid-spell gate (Player.cpp:939: `_lastLiquid->SpellID`) skips
// the leg when the current liquid carries a spell; out of lava the timer
// is disabled silently, with no stop packet. The slime leg is commented
// out in C++ — nothing to port.
func (s *session) handleFireTick(ctx context.Context, now time.Time) {
	if s.player == nil {
		return
	}
	if !s.inLava {
		s.fireTimer = -1
		return
	}
	if s.lastLiquidEntry != 0 && s.server != nil && s.server.Data != nil {
		if spellID, ok := s.server.Data.LiquidTypeSpellID(s.lastLiquidEntry); ok && spellID != 0 {
			s.fireTimer = -1
			return
		}
	}
	if s.fireTimer == -1 {
		s.fireTimer = s.fireTimerMax()
		s.lastFireTick = now
		return
	}
	if s.lastFireTick.IsZero() {
		s.lastFireTick = now
		return
	}
	diffMs := int32(now.Sub(s.lastFireTick).Milliseconds())
	if diffMs <= 0 {
		return
	}
	s.lastFireTick = now
	s.fireTimer -= diffMs
	if s.fireTimer < 0 {
		s.fireTimer += 1000
		s.environmentalDamage(ctx, damageLava, uint32(600+rand.Intn(101)))
	}
}

// handleSoberingTick is the drunk-decay arm of Player::Update
// (Player.cpp:1284-1287) + Player::HandleSobering (Player.cpp:979-986):
// while drunk the timer accumulates and each crossing of 9s decrements
// the drunken value by 1 through SetDrunkValue, resetting the timer to 0
// (overshoot discarded, not subtracted). The timer field persists across
// sober periods, as m_drunkTimer does in C++ (reset only in
// HandleSobering); lastDrunkTick refreshes every tick so a returning
// drunk period never inherits a stale wall-clock delta.
func (s *session) handleSoberingTick(ctx context.Context, now time.Time) {
	if s.lastDrunkTick.IsZero() {
		s.lastDrunkTick = now
		return
	}
	diffMs := int32(now.Sub(s.lastDrunkTick).Milliseconds())
	s.lastDrunkTick = now
	if diffMs <= 0 || s.player == nil || s.player.DrunkenState == 0 {
		return
	}
	s.drunkTimerMs += diffMs
	if s.drunkTimerMs > 9*1000 {
		s.drunkTimerMs = 0
		s.setPlayerDrunkValue(ctx, 0, uint8(s.player.DrunkenState)-1)
	}
}

// updatePlayerSobering ticks the drunk-decay arm for every live session.
// Unlike updatePlayerUnderwater it is not filtered to drunk players:
// the tick must refresh lastDrunkTick every pass, mirroring the
// per-update p_time accumulation in Player::Update.
func (s *Server) updatePlayerSobering(ctx context.Context, now time.Time) {
	s.sessionsMu.RLock()
	var sessions []*session
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil {
			sessions = append(sessions, sess)
		}
	}
	s.sessionsMu.RUnlock()

	for _, sess := range sessions {
		sess.handleSoberingTick(ctx, now)
	}
}

// stopMirrorTimers stops all active mirror timers.
// Mirrors Player::StopMirrorTimers (Player.cpp:848-853).
func (s *session) stopMirrorTimers() {
	s.fatigueTimer, s.breathTimer, s.fireTimer = -1, -1, -1
	s.stopMirrorTimer(mirrorTimerFatigue)
	s.stopMirrorTimer(mirrorTimerBreath)
	s.stopMirrorTimer(mirrorTimerFire)
}

// fatigueTimerMax mirrors Player::getMaxTimer(FATIGUE_TIMER)
// (Player.cpp:811-823): 60s, or DISABLED_MIRROR_TIMER (-1) when the
// player is dead or security >= DisableFatigue (C++ default SEC_CONSOLE
// = 4, World.cpp:1095-1097). The dead `MirrorTimerType(FATIGUE_TIMER)`
// condition (Player.cpp:817) is 0, always false — nothing to port.
func (s *session) fatigueTimerMax() int32 {
	if s.player == nil || s.isDeadOrGhost() || int(s.security) >= s.disableFatigueSecurity() {
		return -1
	}
	return maxFatigueTimerMs
}

func (s *session) disableFatigueSecurity() int {
	if s != nil && s.server != nil {
		return s.server.Config.DisableFatigue
	}
	return 4
}

// breathTimerMaxOrDisabled mirrors Player::getMaxTimer(BREATH_TIMER)
// (Player.cpp:824-831) with its DISABLED leg: -1 when dead, when the
// WATER_BREATHING (82) aura is up, or security >= CONFIG_DISABLE_BREATHING
// (C++ default SEC_CONSOLE = 4; Go carries no DisableBreathing knob, so
// the C++ default is used). Otherwise the 155-scaled max.
func (s *session) breathTimerMaxOrDisabled() int32 {
	if s.player == nil || s.isDeadOrGhost() || s.hasAuraType(spellAuraWaterBreathing) || s.security >= 4 {
		return -1
	}
	return s.breathTimerMax()
}

// fireTimerMax mirrors Player::getMaxTimer(FIRE_TIMER) (Player.cpp:832-835):
// 1s, or DISABLED_MIRROR_TIMER (-1) when dead.
func (s *session) fireTimerMax() int32 {
	if s.player == nil || s.isDeadOrGhost() {
		return -1
	}
	return maxFireTimerMs
}

// isMirrorTimerActive mirrors Player::IsMirrorTimerActive (Player.cpp:855-858)
// literally: true only when the timer is exactly at its max (the tick it
// was set). That includes the DISABLED == DISABLED quirk (e.g. a dead or
// GM player whose timer and max are both -1). This is NOT "timer running":
// mid-countdown the predicate is false. The LFG fatigue gate
// (LFGMgr.cpp:1535, lfg.go:5027) therefore fires only on the entry tick
// in C++ too — a probable C++ bug (a not-equal-to-DISABLED test was
// intended), ported as written; C++ is the authority.
func (s *session) isMirrorTimerActive(timerType uint32) bool {
	switch timerType {
	case mirrorTimerFatigue:
		return s.fatigueTimer == s.fatigueTimerMax()
	case mirrorTimerBreath:
		return s.breathTimer == s.breathTimerMaxOrDisabled()
	case mirrorTimerFire:
		return s.fireTimer == s.fireTimerMax()
	}
	return false
}

// isFatigueActive returns true if the player is in dark water or currently regenerating fatigue.
// Mirrors Player::IsMirrorTimerActive(FATIGUE_TIMER).
func (s *session) isFatigueActive() bool {
	if s == nil {
		return false
	}
	return s.isMirrorTimerActive(mirrorTimerFatigue)
}

// isBreathActive returns true if the player is underwater or currently regenerating breath.
// Mirrors Player::IsMirrorTimerActive(BREATH_TIMER).
func (s *session) isBreathActive() bool {
	if s == nil {
		return false
	}
	return s.isMirrorTimerActive(mirrorTimerBreath)
}

// updatePlayerUnderwater iterates over active sessions and processes drowning/breath and fatigue ticks.
func (s *Server) updatePlayerUnderwater(ctx context.Context, now time.Time) {
	s.sessionsMu.RLock()
	var sessions []*session
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil &&
			(sess.isSwimming || sess.breathTimer != -1 ||
				sess.inDarkWater || (sess.fatigueTimer != -1 && sess.fatigueTimer < maxFatigueTimerMs) ||
				sess.inLava || sess.fireTimer != -1) {
			sessions = append(sessions, sess)
		}
	}
	s.sessionsMu.RUnlock()

	for _, sess := range sessions {
		sess.handleDrowningTick(ctx, now)
		sess.handleFatigueTick(ctx, now)
		sess.handleFireTick(ctx, now)
	}
}
