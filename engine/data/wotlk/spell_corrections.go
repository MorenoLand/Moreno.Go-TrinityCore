package wotlk

import (
	"slices"
	"sync"
)

const (
	attr0Negative1                    = 0x04000000
	attr0NotShapeshift                = 0x00010000
	attr0Passive                      = 0x00000040
	attr0CantCancel                   = 0x80000000
	attr0UnaffectedByInvulnerability  = 0x20000000
	attr1CantTargetSelf               = 0x00080000
	attr1DispelAurasOnImmunity        = 0x00008000
	attr1NoThreat                     = 0x00000400
	attr2CanTargetDead                = 0x00000001
	attr2CanTargetNotInLos            = 0x00000004
	attr2CantCrit                     = 0x20000000
	attr3CanProcWithTriggered         = 0x04000000
	attr3CantTriggerProc              = 0x00010000
	attr3DeathPersistent              = 0x00100000
	attr3NoDoneBonus                  = 0x20000000
	attr3NoInitialAggro               = 0x00020000
	attr3StackForDiffCasters          = 0x00000080
	attr4FixedDamage                  = 0x00000100
	attr4IgnoreResistances            = 0x00000001
	attr5StartPeriodicAtApply         = 0x00000200
	attr6CanTargetInvisible           = 0x00002000
	attr6LimitPctDamageMods           = 0x20000000
	attr7InterruptOnlyNonplayer       = 0x00000800
	auraInterruptFlagCast             = 0x00000004
	auraInterruptFlagHitbyspell       = 0x00000001
	auraInterruptFlagJump             = 0x00000020
	auraInterruptFlagMove             = 0x00000008
	auraInterruptFlagTakeDamage       = 0x00000002
	formCat                           = 0x01
	formMoonkin                       = 0x1F
	formTree                          = 0x02
	mechanicNone                      = 0
	mechanicSnare                     = 11
	mechanicStun                      = 12
	powerMana                         = 0
	radius100Yards                    = 12
	radius10Yards                     = 13
	radius12Yards                     = 32
	radius200Yards                    = 22
	radius20Yards                     = 9
	radius25Yards                     = 20
	radius3Yards                      = 15
	radius40Yards                     = 23
	radius50000Yards                  = 28
	radius5Yards                      = 8
	radius60Yards                     = 48
	radius6Yards                      = 29
	radius7Yards                      = 37
	spellAuraAddFlatModifier          = 107
	spellAuraAddPctModifier           = 108
	spellAuraModDamagePercentTaken    = 87
	spellAuraModIncreaseEnergyPercent = 132
	spellAuraProcTriggerSpell         = 42
	spellDamageClassMagic             = 1
	spellEffectModifyThreatPercent    = 125
	spellmodEffect2                   = 12
	targetDestCaster                  = 18
	targetDestCasterLeft              = 50
	targetDestDb                      = 17
	targetDestDest                    = 87
	targetUnitCaster                  = 1
	targetUnitCasterAreaParty         = 20
	targetUnitMaster                  = 27
	targetUnitNearbyEntry             = 38
	targetUnitPet                     = 5
	targetUnitSrcAreaAlly             = 30
	targetUnitSrcAreaEnemy            = 15
	targetUnitSrcAreaEntry            = 7
	targetUnitTargetAlly              = 21
	targetUnitTargetAny               = 25
	targetUnitTargetEnemy             = 6
	attr4InheritCritFromAura          = 0x08000000
	attr5DontTurnDuringCast           = 0x00080000
	spellFamilyPaladin                = 10
	spellEffectJump                   = 41
	spellEffectJumpDest               = 42
	spellEffectCharge                 = 96
	spellEffectLeapBack               = 138
	spellEffectChargeDest             = 149
	spellAuraSpellMagnet              = 96
	spellAuraControlVehicle           = 236
	targetDestTraj                    = 89
	speedCharge                       = 42
)

type spellCorrection struct {
	spells []uint32
	fix    func(*Spell)
}

// spellCorrections mirrors the ApplySpellFix list of SpellMgr::LoadSpellInfoCorrections (SpellMgr.cpp:2969-4903), in order.
var spellCorrections = []spellCorrection{
	{[]uint32{6727, 7288, 7291, 7331, 34589, 52562, 57550, 65755}, func(spell *Spell) { spell.Effects[0].AuraPeriod = 1000 }},
	{[]uint32{24707, 26263, 29055, 37504}, func(spell *Spell) { spell.Effects[1].AuraPeriod = spell.Effects[0].AuraPeriod }},
	{[]uint32{43327}, func(spell *Spell) { spell.Effects[1].AuraPeriod = 1000 }},
	{[]uint32{4312}, func(spell *Spell) { spell.Effects[0].AuraPeriod = 1000; spell.Effects[1].AuraPeriod = 1000 }},
	{[]uint32{64345}, func(spell *Spell) { spell.Effects[0].AuraPeriod = 1000; spell.Effects[2].AuraPeriod = 1000 }},
	{[]uint32{23170}, func(spell *Spell) { spell.Effects[0].TriggerSpell = 23171 }},
	{[]uint32{29917}, func(spell *Spell) { spell.Effects[0].TriggerSpell = 29916 }},
	{[]uint32{37027}, func(spell *Spell) { spell.Effects[0].TriggerSpell = 37029 }},
	{[]uint32{38495}, func(spell *Spell) { spell.Effects[0].TriggerSpell = 38530 }},
	{[]uint32{39857}, func(spell *Spell) { spell.Effects[0].TriggerSpell = 39856 }},
	{[]uint32{46736}, func(spell *Spell) { spell.Effects[1].TriggerSpell = 46737 }},
	{[]uint32{70050}, func(spell *Spell) { spell.Effects[0].TriggerSpell = 70049 }},
	{[]uint32{379, 33778, 52042, 64844, 71607, 71646, 71610, 71641}, func(spell *Spell) { spell.DefenseType = spellDamageClassMagic }},
	{[]uint32{57643}, func(spell *Spell) { spell.EquippedItemClass = -1 }},
	{[]uint32{63026, 63137}, func(spell *Spell) { spell.Effects[0].ImplicitTargetA = targetDestDb }},
	{[]uint32{348, 707, 1094, 2941, 11665, 11667, 11668, 25309, 27215, 47810, 47811}, func(spell *Spell) { spell.Effects[0].BonusCoefficient = spell.Effects[1].BonusCoefficient }},
	{[]uint32{11389}, func(spell *Spell) { spell.PowerType = powerMana; spell.ManaCost = 0; spell.ManaPerSecond = 0 }},
	{[]uint32{42436}, func(spell *Spell) { spell.Effects[0].ImplicitTargetA = targetUnitTargetAny }},
	{[]uint32{52611, 52612}, func(spell *Spell) { spell.Effects[0].MiscValueB = 64 }},
	{[]uint32{26135, 37557}, func(spell *Spell) { spell.SpellFamilyFlags = [3]uint32{} }},
	{[]uint32{40244, 40245, 40246, 40247, 42835}, func(spell *Spell) { spell.Effects[0].Effect = 0 }},
	{[]uint32{63665, 31298, 51904, 2895, 68933, 29200, 10872, 3137}, func(spell *Spell) {
		spell.Effects[0].ImplicitTargetA = targetUnitCaster
		spell.Effects[0].ImplicitTargetB = 0
	}},
	{[]uint32{56690, 60586, 60776, 60881, 60864}, func(spell *Spell) { spell.AttributesEx4 |= attr4FixedDamage }},
	{[]uint32{44401}, func(spell *Spell) { spell.Priority = 100 }},
	{[]uint32{31344}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius100Yards }},
	{[]uint32{42818, 42821}, func(spell *Spell) { spell.RangeIndex = 6 }},
	{[]uint32{36350}, func(spell *Spell) { spell.Effects[0].TriggerSpell = 36325 }},
	{[]uint32{61407, 62136, 54069, 56251}, func(spell *Spell) { spell.Effects[0].ImplicitTargetA = targetUnitSrcAreaEntry }},
	{[]uint32{50785, 59372}, func(spell *Spell) { spell.Effects[0].ImplicitTargetA = targetUnitSrcAreaEnemy }},
	{[]uint32{8494}, func(spell *Spell) { spell.ProcChance = 0 }},
	{[]uint32{51528, 51529, 51530, 51531, 51532}, func(spell *Spell) {
		spell.EquippedItemSubClass = 0x0000FC33
		spell.AttributesEx3 |= attr3CanProcWithTriggered
	}},
	{[]uint32{20335, 20336, 20337, 53228, 53232, 63320}, func(spell *Spell) { spell.AttributesEx3 |= attr3CanProcWithTriggered }},
	{[]uint32{51627, 51628, 51629}, func(spell *Spell) { spell.AttributesEx3 |= attr3StackForDiffCasters }},
	{[]uint32{52910, 52914, 52915}, func(spell *Spell) { spell.Effects[0].ImplicitTargetA = targetUnitCaster }},
	{[]uint32{29441, 29444}, func(spell *Spell) { spell.SpellLevel = 0 }},
	{[]uint32{5308, 20658, 20660, 20661, 20662, 25234, 25236, 47470, 47471}, func(spell *Spell) { spell.AttributesEx3 |= attr3CantTriggerProc }},
	{[]uint32{59725}, func(spell *Spell) {
		spell.Effects[0].ImplicitTargetA = targetUnitCasterAreaParty
		spell.Effects[0].RadiusIndex = radius20Yards
	}},
	{[]uint32{44978, 45001, 45002, 45004, 45006, 45010, 31347, 41635, 44869, 45027, 45976, 39365, 41071, 52124, 42442, 45863, 25425, 45761, 42611, 61588, 52479, 48246, 36327, 55479, 28560, 53096, 70743, 70614, 4020, 52438, 52449, 53609, 53457, 45907, 52953, 58121, 43109, 58552, 58533, 21855, 38762, 51122, 71848}, func(spell *Spell) { spell.MaxTargets = 1 }},
	{[]uint32{36384}, func(spell *Spell) { spell.MaxTargets = 2 }},
	{[]uint32{41376, 39992, 29576, 40816, 37790, 46771, 45248, 41303, 54172, 29213, 28542, 66588, 54171}, func(spell *Spell) { spell.MaxTargets = 3 }},
	{[]uint32{38310, 53385}, func(spell *Spell) { spell.MaxTargets = 4 }},
	{[]uint32{42005, 38296, 37676, 46008, 45641, 55665, 28796}, func(spell *Spell) { spell.MaxTargets = 5 }},
	{[]uint32{54835}, func(spell *Spell) { spell.MaxTargets = 8 }},
	{[]uint32{40827, 40859, 40860, 40861, 54098}, func(spell *Spell) { spell.MaxTargets = 10 }},
	{[]uint32{50312}, func(spell *Spell) { spell.MaxTargets = 15 }},
	{[]uint32{47977, 48025, 54729, 58983, 65917, 71342, 72286, 74856, 75614, 75973}, func(spell *Spell) { spell.Effects[0].Effect = 0; spell.Effects[1].Effect = 0 }},
	{[]uint32{56342}, func(spell *Spell) { spell.Effects[2].Effect = 0 }},
	{[]uint32{53480}, func(spell *Spell) {
		spell.Effects[1].Effect = spellEffectApplyAura
		spell.Effects[1].Aura = spellAuraDummy
		spell.Effects[1].MiscValue = 127
		spell.Effects[1].ImplicitTargetA = targetUnitTargetAlly
	}},
	{[]uint32{33711, 38794}, func(spell *Spell) { spell.MaxTargets = 1; spell.Effects[0].TriggerSpell = 33760 }},
	{[]uint32{44544}, func(spell *Spell) { spell.Effects[0].SpellClassMask = [3]uint32{685904631, 1151048, 0} }},
	{[]uint32{49224, 49610, 49611}, func(spell *Spell) { spell.ProcCharges = 0 }},
	{[]uint32{52212}, func(spell *Spell) { spell.AttributesEx6 |= attr6CanTargetInvisible }},
	{[]uint32{37408}, func(spell *Spell) { spell.AttributesEx3 |= attr3StackForDiffCasters }},
	{[]uint32{47201, 47202, 47203, 47204, 47205}, func(spell *Spell) { spell.Effects[1].SpellClassMask[0] |= 2 }},
	{[]uint32{57470, 57472}, func(spell *Spell) { spell.Effects[0].SpellClassMask[0] |= 0x800 }},
	{[]uint32{51912}, func(spell *Spell) { spell.Effects[0].AuraPeriod = 3000 }},
	{[]uint32{29809}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius7Yards }},
	{[]uint32{48420}, func(spell *Spell) { spell.ShapeshiftMask = [2]uint32{1 << (formCat - 1)} }},
	{[]uint32{48421}, func(spell *Spell) { spell.ShapeshiftMask = [2]uint32{1 << (formMoonkin - 1)} }},
	{[]uint32{48422}, func(spell *Spell) { spell.ShapeshiftMask = [2]uint32{1 << (formTree - 1)} }},
	{[]uint32{51466, 51470}, func(spell *Spell) {
		spell.Effects[1].Effect = spellEffectApplyAura
		spell.Effects[1].Aura = spellAuraAddFlatModifier
		spell.Effects[1].MiscValue = spellmodEffect2
		spell.Effects[1].SpellClassMask = [3]uint32{0, 0x00004000, 0}
	}},
	{[]uint32{47569}, func(spell *Spell) { spell.Attributes &^= attr0NotShapeshift }},
	{[]uint32{64904}, func(spell *Spell) { spell.Effects[1].Aura = spellAuraModIncreaseEnergyPercent }},
	{[]uint32{19465}, func(spell *Spell) { spell.Effects[2].ImplicitTargetA = targetUnitCaster }},
	{[]uint32{30421}, func(spell *Spell) { spell.Effects[2].BasePoints += 30000 }},
	{[]uint32{16834, 16835}, func(spell *Spell) { spell.DurationIndex = 21 }},
	{[]uint32{65142}, func(spell *Spell) { spell.AttributesEx3 &^= attr3StackForDiffCasters }},
	{[]uint32{51735, 51734, 51726}, func(spell *Spell) {
		spell.AttributesEx3 |= attr3StackForDiffCasters
		spell.SpellFamilyFlags[2] = 0x10
		spell.Effects[1].Aura = spellAuraModDamagePercentTaken
	}},
	{[]uint32{41913}, func(spell *Spell) { spell.Effects[0].Aura = spellAuraDummy }},
	{[]uint32{27892, 27928, 27935, 27915, 27931, 27937, 16177, 16236, 16237, 47930, 45145, 13812, 14314, 14315, 27026, 49064, 49065, 43446, 50661, 68979, 48714, 7853}, func(spell *Spell) { spell.RangeIndex = 13 }},
	{[]uint32{29214, 54836}, func(spell *Spell) {
		spell.Effects[0].ImplicitTargetB = targetUnitSrcAreaAlly
		spell.Effects[1].ImplicitTargetB = targetUnitSrcAreaAlly
	}},
	{[]uint32{57994}, func(spell *Spell) {
		spell.Effects[1].Effect = spellEffectModifyThreatPercent
		spell.Effects[1].BasePoints = -6
	}},
	{[]uint32{50526, 15290}, func(spell *Spell) { spell.AttributesEx3 |= attr3NoInitialAggro }},
	{[]uint32{64085}, func(spell *Spell) {
		spell.AttributesEx4 |= attr4FixedDamage
		spell.AttributesEx6 |= attr6LimitPctDamageMods
	}},
	{[]uint32{63675}, func(spell *Spell) { spell.AttributesEx3 |= attr3NoDoneBonus }},
	{[]uint32{12721}, func(spell *Spell) { spell.AttributesEx4 &^= attr4FixedDamage }},
	{[]uint32{8145}, func(spell *Spell) {
		spell.AttributesEx1 |= attr2CanTargetNotInLos
		spell.AttributesEx5 |= attr5StartPeriodicAtApply
	}},
	{[]uint32{6474}, func(spell *Spell) { spell.AttributesEx5 |= attr5StartPeriodicAtApply }},
	{[]uint32{52109, 52110, 52111, 52112, 52113, 58651, 58654, 58655}, func(spell *Spell) {
		spell.Effects[0].ImplicitTargetA = targetUnitCaster
		spell.Effects[1].ImplicitTargetA = targetUnitCaster
		spell.Effects[0].ImplicitTargetB = 0
		spell.Effects[1].ImplicitTargetB = 0
	}},
	{[]uint32{53241, 53243, 53244, 53245, 53246}, func(spell *Spell) { spell.Effects[0].SpellClassMask = [3]uint32{0x00067801, 0x10820001, 0x00000801} }},
	{[]uint32{70728, 70840}, func(spell *Spell) {
		spell.Effects[0].ImplicitTargetA = targetUnitCaster
		spell.Effects[0].ImplicitTargetB = targetUnitPet
	}},
	{[]uint32{70893}, func(spell *Spell) {
		spell.Effects[0].ImplicitTargetA = targetUnitCaster
		spell.Effects[0].ImplicitTargetB = targetUnitMaster
	}},
	{[]uint32{54800}, func(spell *Spell) { spell.Effects[0].SpellClassMask = [3]uint32{0x00000040, 0, 0} }},
	{[]uint32{64949}, func(spell *Spell) {
		spell.Effects[0].SpellClassMask = [3]uint32{0, 0x02000000, 0}
		spell.Effects[0].Aura = spellAuraAddFlatModifier
	}},
	{[]uint32{34231, 60792, 64956}, func(spell *Spell) {
		spell.Effects[0].SpellClassMask = [3]uint32{0x80000000, 0, 0}
		spell.Effects[0].Aura = spellAuraAddFlatModifier
	}},
	{[]uint32{28851, 28853, 32403}, func(spell *Spell) {
		spell.Effects[0].SpellClassMask = [3]uint32{0x40000000, 0, 0}
		spell.Effects[0].Aura = spellAuraAddFlatModifier
	}},
	{[]uint32{45602}, func(spell *Spell) { spell.Effects[0].BasePoints = 0 }},
	{[]uint32{64745, 64936}, func(spell *Spell) { spell.Effects[0].BasePoints = 100 }},
	{[]uint32{19970, 19971, 19972, 19973, 19974, 19975, 27010, 53313}, func(spell *Spell) { spell.CastingTimeIndex = 1 }},
	{[]uint32{61719}, func(spell *Spell) {
		spell.AuraInterruptFlags = auraInterruptFlagHitbyspell | auraInterruptFlagTakeDamage
	}},
	{[]uint32{70650}, func(spell *Spell) { spell.Effects[0].Aura = spellAuraAddPctModifier }},
	{[]uint32{71838, 71839}, func(spell *Spell) { spell.AttributesEx1 |= attr2CantCrit }},
	{[]uint32{51597, 56606, 61791}, func(spell *Spell) { spell.Effects[0].BasePoints = 1 }},
	{[]uint32{51597}, func(spell *Spell) { spell.Effects[0].DieSides = 0 }},
	{[]uint32{59630}, func(spell *Spell) { spell.Attributes |= attr0Passive }},
	{[]uint32{17364, 48278, 53651}, func(spell *Spell) { spell.AttributesEx3 |= attr3StackForDiffCasters }},
	{[]uint32{51798, 47134}, func(spell *Spell) { spell.Effects[0].Effect = 0 }},
	{[]uint32{47476, 15487, 5211, 6798, 8983}, func(spell *Spell) { spell.AttributesEx7 |= attr7InterruptOnlyNonplayer }},
	{[]uint32{47788}, func(spell *Spell) { spell.ExcludeTargetAuraSpell = 72232 }},
	{[]uint32{15538, 42490, 42492, 43115}, func(spell *Spell) { spell.AttributesEx |= attr1NoThreat }},
	{[]uint32{46842, 46836}, func(spell *Spell) { spell.Effects[0].ImplicitTargetA = 0 }},
	{[]uint32{29726}, func(spell *Spell) { spell.InterruptFlags &^= auraInterruptFlagCast }},
	{[]uint32{42767, 43092}, func(spell *Spell) { spell.Effects[0].ImplicitTargetA = targetUnitNearbyEntry }},
	{[]uint32{14621}, func(spell *Spell) { spell.RangeIndex = 4 }},
	{[]uint32{35101}, func(spell *Spell) { spell.RangeIndex = 155 }},
	{[]uint32{19503, 34490, 44327, 44408}, func(spell *Spell) { spell.Speed = 0 }},
	{[]uint32{51675, 51677}, func(spell *Spell) { spell.RangeIndex = 2 }},
	{[]uint32{55741, 68766, 57842}, func(spell *Spell) { spell.RangeIndex = 2 }},
	{[]uint32{46946, 46947}, func(spell *Spell) { spell.RangeIndex = 34 }},
	{[]uint32{28864, 29105}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius10Yards }},
	{[]uint32{37851, 37918}, func(spell *Spell) { spell.RecoveryTime = 3000 }},
	{[]uint32{56513}, func(spell *Spell) { spell.RecoveryTime = 2000 }},
	{[]uint32{54997, 56524}, func(spell *Spell) { spell.RecoveryTime = 6000 }},
	{[]uint32{47911, 48620, 51752}, func(spell *Spell) { spell.RecoveryTime = 10000 }},
	{[]uint32{37727, 54996}, func(spell *Spell) { spell.RecoveryTime = 12000 }},
	{[]uint32{51748}, func(spell *Spell) { spell.RecoveryTime = 15000 }},
	{[]uint32{51756, 37919, 37917}, func(spell *Spell) { spell.RecoveryTime = 20000 }},
	{[]uint32{53525}, func(spell *Spell) { spell.DurationIndex = 4 }},
	{[]uint32{38469}, func(spell *Spell) { spell.RangeIndex = 6 }},
	{[]uint32{54258, 54264, 54265, 54266, 54267}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius25Yards }},
	{[]uint32{62374}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius50000Yards }},
	{[]uint32{63342}, func(spell *Spell) { spell.MaxTargets = 1 }},
	{[]uint32{62716, 65584, 64381}, func(spell *Spell) { spell.AttributesEx3 |= attr3StackForDiffCasters }},
	{[]uint32{63018, 65121, 63024, 64234}, func(spell *Spell) { spell.MaxTargets = 1 }},
	{[]uint32{64386, 64389, 64678}, func(spell *Spell) { spell.DurationIndex = 28 }},
	{[]uint32{64397}, func(spell *Spell) { spell.RangeIndex = 137 }},
	{[]uint32{64321}, func(spell *Spell) { spell.AttributesEx |= attr1DispelAurasOnImmunity }},
	{[]uint32{62576, 62602}, func(spell *Spell) { spell.Effects[0].ImplicitTargetA = targetDestCasterLeft }},
	{[]uint32{63414}, func(spell *Spell) { spell.Effects[0].ImplicitTargetB = targetUnitCaster; spell.ChannelInterrupt = 0 }},
	{[]uint32{63036}, func(spell *Spell) { spell.Speed = 0 }},
	{[]uint32{64668}, func(spell *Spell) { spell.Mechanic = mechanicNone }},
	{[]uint32{64468, 64486}, func(spell *Spell) { spell.MaxTargets = 3 }},
	{[]uint32{62301}, func(spell *Spell) { spell.MaxTargets = 1 }},
	{[]uint32{64598}, func(spell *Spell) { spell.MaxTargets = 3 }},
	{[]uint32{62293}, func(spell *Spell) { spell.Effects[0].ImplicitTargetB = targetDestCaster }},
	{[]uint32{62311, 64596}, func(spell *Spell) { spell.RangeIndex = 6 }},
	{[]uint32{64014, 64024, 64025, 64028, 64029, 64030, 64031, 64032, 65042}, func(spell *Spell) { spell.Effects[0].ImplicitTargetA = targetDestDb }},
	{[]uint32{66258, 67901}, func(spell *Spell) { spell.DurationIndex = 85 }},
	{[]uint32{72435, 72452}, func(spell *Spell) {
		spell.Effects[0].RadiusIndex, spell.Effects[1].RadiusIndex = radius60Yards, radius60Yards
	}},
	{[]uint32{72830}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius50000Yards }},
	{[]uint32{72900}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius200Yards }},
	{[]uint32{70781, 70856, 70857, 70858, 70859, 70860, 70861}, func(spell *Spell) { spell.Effects[0].ImplicitTargetA = targetDestDb }},
	{[]uint32{69055, 70814}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius5Yards }},
	{[]uint32{69075, 70834, 70835, 70836, 71160, 71161, 71123}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius100Yards }},
	{[]uint32{69146, 70823, 70824, 70825}, func(spell *Spell) { spell.AttributesEx4 &^= attr4IgnoreResistances }},
	{[]uint32{71169}, func(spell *Spell) { spell.AttributesEx3 |= attr3StackForDiffCasters }},
	{[]uint32{72347}, func(spell *Spell) { spell.AttributesEx3 &^= attr3NoInitialAggro }},
	{[]uint32{73843, 73844, 73845, 73846}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius50000Yards }},
	{[]uint32{72378, 73058, 72769}, func(spell *Spell) {
		spell.Effects[0].RadiusIndex, spell.Effects[1].RadiusIndex = radius200Yards, radius200Yards
	}},
	{[]uint32{72771}, func(spell *Spell) { spell.Effects[1].RadiusIndex = radius200Yards }},
	{[]uint32{72723}, func(spell *Spell) { spell.Effects[2].Effect = 0 }},
	{[]uint32{70460}, func(spell *Spell) { spell.DurationIndex = 1 }},
	{[]uint32{71412, 71415}, func(spell *Spell) { spell.Effects[0].ImplicitTargetA = targetUnitTargetAny }},
	{[]uint32{69783, 69797, 69799, 69802}, func(spell *Spell) { spell.AttributesEx |= attr1CantTargetSelf }},
	{[]uint32{71159}, func(spell *Spell) { spell.DurationIndex = 21 }},
	{[]uint32{70530}, func(spell *Spell) { spell.Effects[0].Effect = spellEffectApplyAura }},
	{[]uint32{71604, 72673, 72674, 72675}, func(spell *Spell) { spell.Effects[1].Effect = 0 }},
	{[]uint32{72454, 72464, 72506, 72507}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius50000Yards }},
	{[]uint32{70911, 72854, 72855, 72856}, func(spell *Spell) { spell.Effects[0].ImplicitTargetB = targetUnitTargetEnemy }},
	{[]uint32{71518, 72934, 72289}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius200Yards }},
	{[]uint32{71708, 72785, 72786, 72787}, func(spell *Spell) { spell.AttributesEx3 |= attr3NoDoneBonus }},
	{[]uint32{71266, 72890}, func(spell *Spell) { spell.AreaGroupID = 0 }},
	{[]uint32{70602}, func(spell *Spell) { spell.AttributesEx3 |= attr3StackForDiffCasters }},
	{[]uint32{70715}, func(spell *Spell) { spell.DurationIndex = 32 }},
	{[]uint32{71085}, func(spell *Spell) { spell.DurationIndex = 9 }},
	{[]uint32{72015, 72016}, func(spell *Spell) { spell.Effects[2].RadiusIndex = radius40Yards }},
	{[]uint32{70936}, func(spell *Spell) {
		spell.Effects[0].ImplicitTargetA = targetUnitTargetAny
		spell.Effects[0].ImplicitTargetB = 0
		spell.RangeIndex = 157
	}},
	{[]uint32{72706, 71357}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius200Yards }},
	{[]uint32{70598}, func(spell *Spell) { spell.Effects[0].ImplicitTargetA = targetDestDest }},
	{[]uint32{69846}, func(spell *Spell) { spell.Speed = 0 }},
	{[]uint32{70106}, func(spell *Spell) {
		spell.AttributesEx3 |= attr3NoDoneBonus
		spell.AttributesEx6 |= attr6LimitPctDamageMods
	}},
	{[]uint32{71614}, func(spell *Spell) { spell.Mechanic = mechanicStun }},
	{[]uint32{72762}, func(spell *Spell) { spell.DurationIndex = 559 }},
	{[]uint32{72743}, func(spell *Spell) { spell.DurationIndex = 22 }},
	{[]uint32{72754, 73708, 73709, 73710}, func(spell *Spell) {
		spell.Effects[0].RadiusIndex, spell.Effects[1].RadiusIndex = radius200Yards, radius200Yards
	}},
	{[]uint32{69030}, func(spell *Spell) {
		spell.Effects[0].RadiusIndex, spell.Effects[1].RadiusIndex = radius200Yards, radius200Yards
		spell.Attributes |= attr0UnaffectedByInvulnerability
	}},
	{[]uint32{69198}, func(spell *Spell) { spell.RangeIndex = 13 }},
	{[]uint32{73654, 74295, 74296, 74297}, func(spell *Spell) {
		spell.Effects[0].RadiusIndex = radius50000Yards
		spell.Effects[1].RadiusIndex = radius50000Yards
		spell.Effects[2].RadiusIndex = radius50000Yards
	}},
	{[]uint32{73655}, func(spell *Spell) { spell.AttributesEx3 |= attr3NoDoneBonus }},
	{[]uint32{73540}, func(spell *Spell) { spell.DurationIndex = 3 }},
	{[]uint32{73530}, func(spell *Spell) { spell.DurationIndex = 27 }},
	{[]uint32{73529}, func(spell *Spell) { spell.Effects[1].RadiusIndex = radius10Yards }},
	{[]uint32{74282}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius5Yards }},
	{[]uint32{72595, 73650}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius200Yards }},
	{[]uint32{74086}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius200Yards }},
	{[]uint32{74302, 74342}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius200Yards; spell.MaxTargets = 1 }},
	{[]uint32{74341, 74343}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius200Yards; spell.MaxTargets = 3 }},
	{[]uint32{73579}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius25Yards }},
	{[]uint32{72350}, func(spell *Spell) {
		spell.Effects[0].RadiusIndex, spell.Effects[1].RadiusIndex = radius50000Yards, radius50000Yards
	}},
	{[]uint32{75127, 72351, 72431, 72429, 73159, 73582}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius50000Yards }},
	{[]uint32{72376}, func(spell *Spell) { spell.MaxTargets = 3; spell.Effects[0].RadiusIndex = radius50000Yards }},
	{[]uint32{71809}, func(spell *Spell) {
		spell.RangeIndex = 5
		spell.Effects[0].RadiusIndex = radius10Yards
		spell.Effects[0].MiscValue = 190
	}},
	{[]uint32{72405}, func(spell *Spell) { spell.Effects[1].RadiusIndex = radius20Yards; spell.AttributesEx |= attr1NoThreat }},
	{[]uint32{74799}, func(spell *Spell) { spell.Effects[1].RadiusIndex = radius12Yards }},
	{[]uint32{74769, 77844, 77845, 77846}, func(spell *Spell) { spell.Effects[0].RadiusIndex = radius100Yards }},
	{[]uint32{75509}, func(spell *Spell) {
		spell.AttributesEx6 |= attr6CanTargetInvisible
		spell.AttributesEx1 |= attr2CanTargetNotInLos
	}},
	{[]uint32{75875}, func(spell *Spell) {
		spell.Effects[0].Mechanic = mechanicNone
		spell.Effects[1].Mechanic = mechanicSnare
		spell.Effects[1].RadiusIndex = radius6Yards
	}},
	{[]uint32{75884}, func(spell *Spell) {
		spell.Effects[0].RadiusIndex = radius6Yards
		spell.Effects[1].RadiusIndex = radius6Yards
	}},
	{[]uint32{75883, 75876}, func(spell *Spell) { spell.Effects[1].RadiusIndex = radius6Yards }},
	{[]uint32{57473, 57431, 56091, 56092, 57090, 57143}, func(spell *Spell) { spell.AttributesEx1 |= attr2CanTargetNotInLos }},
	{[]uint32{63934}, func(spell *Spell) { spell.AttributesEx1 |= attr2CantCrit }},
	{[]uint32{49462, 49461, 49345}, func(spell *Spell) { spell.Effects[1].Effect = 0 }},
	{[]uint32{40055, 40165, 40166, 40167}, func(spell *Spell) { spell.Attributes |= attr0Negative1 }},
	{[]uint32{45524}, func(spell *Spell) { spell.Effects[2].ImplicitTargetA = 0 }},
	{[]uint32{2378}, func(spell *Spell) { spell.ManaCost = 0; spell.ManaPerSecond = 0 }},
	{[]uint32{24314}, func(spell *Spell) {
		spell.AuraInterruptFlags |= auraInterruptFlagCast | auraInterruptFlagMove | auraInterruptFlagJump
	}},
	{[]uint32{66551}, func(spell *Spell) { spell.RangeIndex = 13 }},
	{[]uint32{40453}, func(spell *Spell) {
		spell.Effects[0].Aura = spellAuraProcTriggerSpell
		spell.Effects[0].AuraPeriod = 0
		spell.ProcChance = 10
	}},
	{[]uint32{45853}, func(spell *Spell) { spell.RangeIndex = 5 }},
	{[]uint32{41485, 41487}, func(spell *Spell) { spell.AttributesEx6 |= attr6CanTargetInvisible }},
	{[]uint32{2479, 3232, 3409, 4312, 5707, 5760, 6727, 6940, 6984, 7164, 7288, 7291, 7331, 7366, 7824, 12551, 13218, 13222, 13223, 13224, 14795, 16610, 18099, 18499, 18802, 20000, 21163, 22818, 22820, 23333, 23335, 25160, 27189, 28313, 28726, 28754, 30802, 31481, 32430, 32431, 32447, 33370, 33807, 33891, 34132, 34135, 34666, 34667, 34775, 34889, 34976, 35131, 35244, 35323, 35336, 36148, 36613, 36786, 37174, 37482, 37526, 37588, 37985, 38317, 38843, 39015, 40396, 40603, 40803, 40879, 41341, 41435, 42369, 42371, 42636, 43727, 43729, 43817, 44305, 44586, 45384, 45433, 46093, 46099, 46705, 49145, 49883, 50365, 50371, 50462, 50498, 53578, 53579, 53580, 53581, 53582, 50655, 50995, 51809, 53032, 55482, 55483, 55484, 55485, 57974, 57975, 60062, 60302, 60437, 60492, 62142, 63024, 64205, 64772, 65004, 65019, 65024, 66334, 67905, 67906, 67907, 71003, 72151, 72648, 72649, 72650, 72559, 72560, 72561, 72980}, func(spell *Spell) { spell.ProcTypeMask = 0 }},
	{[]uint32{49376}, func(spell *Spell) { spell.Effects[1].RadiusIndex = radius3Yards }},
	{[]uint32{17466, 17467}, func(spell *Spell) { spell.AttributesEx3 |= attr3NoInitialAggro }},
	{[]uint32{42525}, func(spell *Spell) {
		spell.AttributesEx3 |= attr3DeathPersistent
		spell.AttributesEx1 |= attr2CanTargetDead
	}},
	{[]uint32{47198, 47199, 47200}, func(spell *Spell) { spell.Effects[1].SpellClassMask[0] |= 0x00004000 }},
	{[]uint32{69131}, func(spell *Spell) { spell.Effects[1].Aura = spellAuraModDecreaseSpeed }},
	{[]uint32{42401, 43105, 42428}, func(spell *Spell) { spell.Attributes |= attr0UnaffectedByInvulnerability }},
}

var spellFixes = sync.OnceValue(func() map[uint32][]func(*Spell) {
	fixes := make(map[uint32][]func(*Spell))
	for _, correction := range spellCorrections {
		for _, id := range correction.spells {
			fixes[id] = append(fixes[id], correction.fix)
		}
	}
	return fixes
})

func (spell *Spell) hasAura(aura uint32) bool {
	return slices.ContainsFunc(spell.Effects[:], func(effect SpellEffect) bool { return effect.Aura == aura && isAuraEffect(effect) })
}

func (effect SpellEffect) isAreaAura() bool {
	switch effect.Effect {
	case spellEffectApplyAreaAuraParty, spellEffectApplyAreaAuraRaid, spellEffectApplyAreaAuraFriend, spellEffectApplyAreaAuraEnemy, spellEffectApplyAreaAuraPet, spellEffectApplyAreaAuraOwner:
		return true
	}
	return false
}

// implicitTargetIsArea mirrors SpellImplicitTargetInfo::IsArea (SpellInfo.cpp:72-75).
func implicitTargetIsArea(target uint32) bool {
	switch target {
	case 7, 8, 15, 16, 20, 24, 30, 31, 33, 34, 37, 51, 52, 54, 56, 59, 60, 61, 93, 104, 108:
		return true
	}
	return false
}

// correctSpell applies the listed fixes and the general rules of SpellMgr::LoadSpellInfoCorrections (SpellMgr.cpp:4905-5008).
func (s *Store) correctSpell(spell *Spell, activeIconID uint32) {
	for _, fix := range spellFixes()[spell.ID] {
		fix(spell)
	}
	passiveTalent := spell.Attributes&attr0Passive != 0 && s.isTalentSpell(spell.ID)
	for i := range spell.Effects {
		effect := &spell.Effects[i]
		switch effect.Effect {
		case spellEffectCharge, spellEffectChargeDest, spellEffectJump, spellEffectJumpDest, spellEffectLeapBack:
			if spell.Speed == 0 && spell.SpellFamilyName == 0 {
				spell.Speed = speedCharge
			}
		}
		if passiveTalent && effect.ImplicitTargetA == targetUnitPet {
			effect.ImplicitTargetA = targetUnitCaster
		}
		if effect.isAreaAura() && (implicitTargetIsArea(effect.ImplicitTargetA) || implicitTargetIsArea(effect.ImplicitTargetB)) {
			effect.ImplicitTargetA, effect.ImplicitTargetB = targetUnitCaster, 0
		}
	}
	if spell.hasAura(spellAuraSpellMagnet) {
		spell.ProcTypeMask = 0
	}
	if spell.hasAura(spellAuraControlVehicle) {
		spell.AttributesEx5 |= attr5DontTurnDuringCast
	}
	if activeIconID == 2158 {
		spell.Attributes |= attr0Passive
	}
	switch {
	case spell.SpellFamilyName == spellFamilyPaladin && spell.SpellIconID == 25 && spell.Attributes&attr0Passive != 0:
		spell.Effects[0].SpellClassMask[1] |= 0x20000000
	case spell.SpellFamilyName == spellFamilyDeathKnight && spell.SpellIconID == 2721 && spell.SpellFamilyFlags[0]&0x2 != 0:
		spell.SpellFamilyFlags[0] |= 0x40
	}
	if spell.AttributesEx4&attr4InheritCritFromAura != 0 && spell.DefenseType == 0 {
		spell.DefenseType = spellDamageClassMagic
	}
}

func (s *Store) isTalentSpell(id uint32) bool {
	s.talentSpellOnce.Do(func() {
		s.talentSpells = make(map[uint32]struct{})
		file, err := s.File("Talent")
		if err != nil {
			return
		}
		for index := 0; index < file.Records(); index++ {
			record, err := file.Record(index)
			if err != nil {
				continue
			}
			for field := 4; field < 9; field++ {
				if rank, err := record.Uint32(field); err == nil && rank != 0 {
					s.talentSpells[rank] = struct{}{}
				}
			}
		}
	})
	_, found := s.talentSpells[id]
	return found
}

// trajectoryRanges lists the range entries that spells triggered by a trajectory inherit (SpellMgr.cpp:4911-4931).
func (s *Store) trajectoryRanges() map[uint32]uint32 {
	if ranges := s.trajRanges.Load(); ranges != nil {
		return *ranges
	}
	ranges := make(map[uint32]uint32)
	file, err := s.File("Spell")
	if err != nil {
		return ranges
	}
	var casts []uint32
	for index := 0; index < file.Records(); index++ {
		record, err := file.Record(index)
		if err != nil {
			continue
		}
		for field := 86; field < 92; field++ {
			if target, err := record.Uint32(field); err == nil && target == targetDestTraj {
				if id, err := record.Uint32(0); err == nil {
					casts = append(casts, id)
				}
				break
			}
		}
	}
	slices.Sort(casts)
	rangeOf := func(spell Spell) (uint32, float32) {
		index, changed := ranges[spell.ID]
		if !changed {
			index = spell.RangeIndex
		}
		entry, _, _ := s.SpellRange(index)
		return index, entry.MaxHostile
	}
	for _, id := range casts {
		spell, found, err := s.decodeSpell(id)
		if err != nil || !found {
			continue
		}
		for _, effect := range spell.Effects {
			if effect.Effect == 0 || effect.ImplicitTargetA != targetDestTraj && effect.ImplicitTargetB != targetDestTraj {
				continue
			}
			if trigger, found, err := s.decodeSpell(effect.TriggerSpell); err == nil && found {
				index, reach := rangeOf(spell)
				if _, triggerReach := rangeOf(trigger); triggerReach < reach {
					ranges[trigger.ID] = index
				}
			}
		}
	}
	s.trajRanges.Store(&ranges)
	return ranges
}

// SetSightExemptSpells names the spells whose line-of-sight checks are disabled (SPELL_DISABLE_LOS, DisableMgr.h:46).
func (s *Store) SetSightExemptSpells(ids map[uint32]struct{}) {
	s.sightExempt.Store(&ids)
}

// SetCustomAttributes adds the spell_custom_attr bits to the spells they name (SpellMgr.cpp:2646).
func (s *Store) SetCustomAttributes(attributes map[uint32]uint32) {
	s.customAttributes.Store(&attributes)
}

// SetZoneAuras names the spells zones cast on their own; players cannot cancel them (SpellMgr.cpp LoadSpellAreas).
func (s *Store) SetZoneAuras(ids map[uint32]struct{}) {
	s.zoneAuras.Store(&ids)
}

func (s *Store) spell(id uint32) (Spell, bool, error) {
	spell, found, err := s.decodeSpell(id)
	if err != nil || !found {
		return spell, found, err
	}
	if index, changed := s.trajectoryRanges()[id]; changed {
		spell.RangeIndex = index
	}
	if exempt := s.sightExempt.Load(); exempt != nil {
		if _, listed := (*exempt)[id]; listed {
			spell.AttributesEx1 |= attr2CanTargetNotInLos
		}
	}
	if custom := s.customAttributes.Load(); custom != nil {
		spell.AttributesCu |= (*custom)[id]
	}
	if zone := s.zoneAuras.Load(); zone != nil {
		if _, listed := (*zone)[id]; listed {
			spell.Attributes |= attr0CantCancel
		}
	}
	return spell, true, nil
}
