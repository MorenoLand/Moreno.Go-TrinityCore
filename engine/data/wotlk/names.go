package wotlk

import (
	"fmt"
	"regexp"
	"strings"
)

const totalLocales = 9

// NameCheck is the outcome of ValidateName (DBCStores.cpp:956-971).
type NameCheck uint8

const (
	NameAccepted NameCheck = iota
	NameProfane
	NameReserved
	NameUnchecked
)

type nameValidators struct{ profane, reserved *regexp.Regexp }

// SessionLocale mirrors World::DetectDBCLang (World.cpp:2231-2271) with World::GetAvailableDbcLocale: the client locale when the race names carry it, otherwise the default data locale.
func (s *Store) SessionLocale(client, configured uint32) uint32 {
	if configured != 255 && configured >= totalLocales {
		configured = 0
	}
	file, err := s.File("ChrRaces")
	if err != nil {
		return 0
	}
	race, found := file.Find(1)
	if !found {
		return 0
	}
	available := func(locale uint32) bool {
		if locale >= totalLocales {
			return false
		}
		name, err := race.String(14 + int(locale))
		return err == nil && name != ""
	}
	for _, locale := range []uint32{client, configured} {
		if available(locale) {
			return locale
		}
	}
	for locale := uint32(0); locale < totalLocales; locale++ {
		if available(locale) {
			return locale
		}
	}
	return 0
}

// ValidateName mirrors ValidateName (DBCStores.cpp:956-971) for names made of letters only: the profanity list is searched before the reserved list.
func (s *Store) ValidateName(name string, locale uint32) (NameCheck, error) {
	if locale >= totalLocales {
		return NameUnchecked, nil
	}
	s.nameMu.Lock()
	defer s.nameMu.Unlock()
	validators := s.nameValidators[locale]
	if validators == nil {
		profane, err := s.namePatterns("NamesProfanity", locale)
		if err != nil {
			return NameUnchecked, err
		}
		reserved, err := s.namePatterns("NamesReserved", locale)
		if err != nil {
			return NameUnchecked, err
		}
		validators = &nameValidators{profane: profane, reserved: reserved}
		s.nameValidators[locale] = validators
	}
	if validators.profane != nil && validators.profane.MatchString(name) {
		return NameProfane, nil
	}
	if validators.reserved != nil && validators.reserved.MatchString(name) {
		return NameReserved, nil
	}
	return NameAccepted, nil
}

func (s *Store) namePatterns(table string, locale uint32) (*regexp.Regexp, error) {
	file, err := s.File(table)
	if err != nil {
		return nil, err
	}
	var patterns []string
	for index := 0; index < file.Records(); index++ {
		record, err := file.Record(index)
		if err != nil {
			return nil, err
		}
		language, err := record.Int32(2)
		if err != nil {
			return nil, err
		}
		if language != -1 && language != int32(locale) {
			continue
		}
		pattern, err := record.String(1)
		if err != nil {
			return nil, err
		}
		patterns = append(patterns, "(?:"+nameWordBounds(strings.ToValidUTF8(pattern, "\uFFFD"))+")")
	}
	if len(patterns) == 0 {
		return nil, nil
	}
	compiled, err := regexp.Compile("(?i)" + strings.Join(patterns, "|"))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", table, err)
	}
	return compiled, nil
}

// nameWordBounds rewrites the word start and end escapes as text bounds, which is the same test because a checked name is a single word.
func nameWordBounds(pattern string) string {
	var out strings.Builder
	for i := 0; i < len(pattern); i++ {
		if pattern[i] != '\\' || i+1 == len(pattern) {
			out.WriteByte(pattern[i])
			continue
		}
		i++
		switch pattern[i] {
		case '<':
			out.WriteString(`\A`)
		case '>':
			out.WriteString(`\z`)
		default:
			out.WriteByte('\\')
			out.WriteByte(pattern[i])
		}
	}
	return out.String()
}
