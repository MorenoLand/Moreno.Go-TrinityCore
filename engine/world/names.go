package world

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/data/wotlk"
)

const (
	nameLanguageBasicLatin    = 0x0000
	nameLanguageExtendedLatin = 0x0001
	nameLanguageCyrillic      = 0x0002
	nameLanguageEastAsian     = 0x0004
	nameLanguageAny           = 0xFFFF
)

// realmNameLanguage mirrors GetRealmLanguageType (ObjectMgr.cpp:8534-8561).
func realmNameLanguage(zone uint32, create bool) uint32 {
	switch zone {
	case 0, 1, 26, 28:
		return nameLanguageAny
	case 2, 3, 4, 8, 9, 10, 11:
		return nameLanguageExtendedLatin
	case 6, 14, 16:
		return nameLanguageEastAsian
	case 12:
		return nameLanguageCyrillic
	}
	if create {
		return nameLanguageBasicLatin
	}
	return nameLanguageAny
}

// validNameString mirrors isValidString (ObjectMgr.cpp:8563-8597).
func validNameString(name []rune, strictMask, zone uint32, numericOrSpace, create bool) bool {
	all := func(letter func(rune) bool) bool {
		for _, r := range name {
			if !letter(r) && (!numericOrSpace || (r != ' ' && (r < '0' || r > '9'))) {
				return false
			}
		}
		return true
	}
	languages := uint32(0)
	if strictMask == 0 {
		languages = nameLanguageAny
	} else if strictMask&0x2 != 0 {
		languages = realmNameLanguage(zone, create)
	}
	if languages&nameLanguageExtendedLatin != 0 && all(isExtendedLatinRune) || languages&nameLanguageCyrillic != 0 && all(isCyrillicRune) || languages&nameLanguageEastAsian != 0 && all(isEastAsianRune) {
		return true
	}
	return strictMask&0x1 != 0 && all(func(r rune) bool { return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') })
}

// checkPlayerNameForLocale mirrors ObjectMgr::CheckPlayerName (ObjectMgr.cpp:8599-8622) and returns 0 for an accepted name.
func (s *Server) checkPlayerNameForLocale(name string, locale uint32, create bool) uint8 {
	if !utf8.ValidString(name) {
		return charNameInvalidCharacter
	}
	runes := []rune(name)
	if len(runes) > 12 {
		return charNameTooLong
	}
	if uint32(len(runes)) < s.Config.MinPlayerName {
		return charNameTooShort
	}
	if !validNameString(runes, s.Config.StrictPlayerNames, s.Config.RealmZone, false, create) {
		return charNameMixedLanguages
	}
	name = strings.ToLower(name)
	runes = []rune(name)
	for i := 2; i < len(runes); i++ {
		if runes[i] == runes[i-1] && runes[i] == runes[i-2] {
			return charNameThreeConsecutive
		}
	}
	switch s.validateName(name, locale) {
	case wotlk.NameProfane:
		return charNameProfane
	case wotlk.NameReserved:
		return charNameReserved
	}
	return 0
}

// validateName runs the client name lists over a name in the data locale of the given client locale.
func (s *Server) validateName(name string, locale uint32) wotlk.NameCheck {
	if s.Data == nil {
		return wotlk.NameAccepted
	}
	result, err := s.Data.ValidateName(name, s.Data.SessionLocale(locale, s.Config.DBCLocale))
	if err != nil {
		if s.Logger != nil {
			s.Logger.Warn("name lists unavailable", "error", err)
		}
		return wotlk.NameAccepted
	}
	return result
}

// validCharterName mirrors ObjectMgr::IsValidCharterName (ObjectMgr.cpp:8624-8640).
func (s *Server) validCharterName(name string) bool {
	runes := []rune(name)
	return utf8.ValidString(name) && len(runes) <= 24 && uint32(len(runes)) >= s.Config.MinCharterName && validNameString(runes, s.Config.StrictCharterNames, s.Config.RealmZone, true, false)
}

// charterNameUsable is the reserved and charter name gate shared by the petition handlers and the guild and arena commands.
func (s *session) charterNameUsable(ctx context.Context, name string) bool {
	return !s.server.isReservedName(ctx, name) && s.server.validCharterName(name)
}
