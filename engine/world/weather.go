package world

import (
	"context"
	"math/rand"
	"time"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/scripting"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

type weatherType uint32

const (
	weatherFine      weatherType = 0
	weatherRain      weatherType = 1
	weatherSnow      weatherType = 2
	weatherStorm     weatherType = 3
	weatherThunders  weatherType = 86
	weatherBlackRain weatherType = 90
)

type zoneWeather struct {
	Zone      uint32
	Chances   [4][3]uint8
	Type      weatherType
	Intensity float32
	Next      time.Time
}

// zoneWeatherOverride is a Map::SetZoneWeather (Map.cpp:4783) row: the raw
// WeatherState + intensity stored per zone, broadcast on set and re-sent
// on zone entry ahead of the default weather object.
type zoneWeatherOverride struct {
	State     uint32
	Intensity float32
}

func (s *Server) weatherInterval() time.Duration {
	if s == nil || s.Config.WeatherChangeInterval == 0 {
		return 10 * time.Minute
	}
	return time.Duration(s.Config.WeatherChangeInterval) * time.Millisecond
}

func (w *zoneWeather) regenerate(now time.Time) bool {
	if w == nil {
		return false
	}
	u := rand.Intn(100)
	if u < 30 {
		return false
	}
	oldType, oldIntensity := w.Type, w.Intensity
	season := ((now.YearDay() - 1 - 78 + 365) / 91) % 4
	if u < 60 && w.Intensity < 0.33333334 {
		w.Type, w.Intensity = weatherFine, 0
	}
	if u < 60 && w.Type != weatherFine {
		w.Intensity -= 0.33333334
		return true
	}
	if u < 90 && w.Type != weatherFine {
		w.Intensity += 0.33333334
		return true
	}
	if w.Type != weatherFine {
		if w.Intensity < 0.33333334 {
			w.Intensity = 0.9999
			return true
		}
		if w.Intensity > 0.6666667 && rand.Intn(100) < 50 {
			w.Intensity -= 0.6666667
			return true
		}
		w.Type, w.Intensity = weatherFine, 0
	}
	chances := w.Chances[season]
	rnd := rand.Intn(100) + 1
	first, second, third := int(chances[0]), int(chances[0]+chances[1]), int(chances[0]+chances[1]+chances[2])
	switch {
	case rnd <= first:
		w.Type = weatherRain
	case rnd <= second:
		w.Type = weatherSnow
	case rnd <= third:
		w.Type = weatherStorm
	default:
		w.Type = weatherFine
	}
	if w.Type == weatherFine {
		w.Intensity = 0
	} else if u < 90 {
		w.Intensity = float32(rand.Float64()) * 0.3333
	} else if rand.Intn(100) < 50 {
		w.Intensity = float32(rand.Float64())*0.3333 + 0.3334
	} else {
		w.Intensity = float32(rand.Float64())*0.3333 + 0.6667
	}
	return w.Type != oldType || w.Intensity != oldIntensity
}

// weatherState mirrors Weather::GetWeatherState (Weather.cpp): the
// packet state for the stored type/intensity, with the same 0.27/0.40/
// 0.70 thresholds and the same state values (sandstorm 22/41/42,
// thunders 86, blackrain 90). packet() and the WEATHER_EVENT_ON_CHANGE
// fire both use it, so the event state always matches the wire state.
func (w *zoneWeather) weatherState() uint32 {
	if w == nil {
		return 0
	}
	intensity := w.Intensity
	if intensity >= 1 {
		intensity = 0.9999
	} else if intensity < 0 {
		intensity = 0.0001
	}
	if intensity < 0.27 {
		return 0
	}
	switch w.Type {
	case weatherRain:
		if intensity < 0.40 {
			return 3
		} else if intensity < 0.70 {
			return 4
		}
		return 5
	case weatherSnow:
		if intensity < 0.40 {
			return 6
		} else if intensity < 0.70 {
			return 7
		}
		return 8
	case weatherStorm:
		if intensity < 0.40 {
			return 22
		} else if intensity < 0.70 {
			return 41
		}
		return 42
	case weatherThunders:
		return 86
	case weatherBlackRain:
		return 90
	}
	return 0
}

func (w *zoneWeather) packet() []byte {
	if w == nil {
		return nil
	}
	intensity := w.Intensity
	if intensity >= 1 {
		intensity = 0.9999
	}
	if intensity < 0 {
		intensity = 0.0001
	}
	state := w.weatherState()
	return protocol.BuildWeather(state, intensity, false)
}

// getOrGenerateZoneWeather mirrors Map::GetOrGenerateZoneDefaultWeather
// (Map.cpp:4766-4781): zones with no game_weather row get no weather object
// (nil) and no dynamic-info entry, otherwise the object is created once
// with an initial ReGenerate + UpdateWeather. The function itself carries
// no CONFIG_WEATHER gate — callers gate (Player::UpdateZone, .wchange) or
// don't (the Eluna SetWeather arm).
func (s *Server) getOrGenerateZoneWeather(ctx context.Context, zone uint32) *zoneWeather {
	if s == nil || zone == 0 || s.WorldStore == nil || s.WorldStore.DB == nil {
		return nil
	}
	s.weatherMu.Lock()
	weather := s.weather[zone]
	s.weatherMu.Unlock()
	if weather != nil {
		return weather
	}
	var values [12]int64
	args := make([]any, len(values)+1)
	args[0] = zone
	for i := range values {
		args[i+1] = &values[i]
	}
	if err := s.WorldStore.DB.QueryRowContext(ctx, `SELECT spring_rain_chance, spring_snow_chance, spring_storm_chance, summer_rain_chance, summer_snow_chance, summer_storm_chance, fall_rain_chance, fall_snow_chance, fall_storm_chance, winter_rain_chance, winter_snow_chance, winter_storm_chance FROM game_weather WHERE zone = ?`, args...).Scan(args[1:]...); err != nil {
		return nil
	}
	weather = &zoneWeather{Zone: zone, Next: time.Now().Add(s.weatherInterval())}
	for season := 0; season < 4; season++ {
		for kind := 0; kind < 3; kind++ {
			value := values[season*3+kind]
			// WeatherMgr::LoadWeatherData (WeatherMgr.cpp:77-92) resets
			// any chance > 100 to 25; a negative DB value reaches that
			// arm too, because Field::GetUInt8 (Field.cpp) runs strtoul
			// and truncates to uint8 (e.g. -1 -> 255) before the check.
			if value < 0 || value > 100 {
				value = 25
			}
			weather.Chances[season][kind] = uint8(value)
		}
	}
	weather.regenerate(time.Now())
	// UpdateWeather (Weather.cpp:206-272) clamps the stored intensity
	// in place before the creation broadcast.
	if weather.Intensity >= 1 {
		weather.Intensity = 0.9999
	} else if weather.Intensity < 0 {
		weather.Intensity = 0.0001
	}
	s.weatherMu.Lock()
	if s.weather == nil {
		s.weather = make(map[uint32]*zoneWeather)
	}
	created := false
	if existing := s.weather[zone]; existing != nil {
		weather = existing
	} else {
		s.weather[zone] = weather
		created = true
	}
	packet := weather.packet()
	state, grade := weather.weatherState(), weather.Intensity
	s.weatherMu.Unlock()
	if created {
		// The creation UpdateWeather broadcasts to the zone and
		// fires OnWeatherChange when anyone received it; the
		// creating entrant then gets the SendZoneDynamicInfo copy
		// too, exactly as C++ sends both.
		s.broadcastZoneWeather(zone, packet)
		if s.zoneHasPlayers(zone) && s.Features != nil && s.Features.Scripts != nil {
			_, _ = s.Features.Scripts.TriggerServerEvent(ctx, scripting.ServerEventWeatherChange, zone, state, grade)
		}
	}
	return weather
}

// broadcastZoneWeather mirrors Weather::UpdateWeather (Weather.cpp): the
// packet goes to every player in the zone. The intensity clamp lives in
// packet(); callers that mutate stored state clamp it in place first.
func (s *Server) broadcastZoneWeather(zone uint32, packet []byte) {
	if s == nil || packet == nil {
		return
	}
	s.sessionsMu.RLock()
	sessions := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil && sess.player.Zone == zone {
			sessions = append(sessions, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range sessions {
		_ = sess.write(uint16(protocol.OpcodeSMSG_WEATHER), packet, true)
	}
}

// setZoneWeather mirrors Weather::SetWeather (Weather.cpp): a no-op when
// type and intensity already match, otherwise the zone weather is replaced
// and broadcast immediately. The stored intensity is clamped in place the
// way UpdateWeather does it (>= 1 to 0.9999, < 0 to 0.0001).
func (s *Server) setZoneWeather(ctx context.Context, zone uint32, wtype weatherType, intensity float32) {
	if s == nil {
		return
	}
	s.weatherMu.Lock()
	w := s.weather[zone]
	if w == nil || (w.Type == wtype && w.Intensity == intensity) {
		s.weatherMu.Unlock()
		return
	}
	w.Type, w.Intensity = wtype, intensity
	if w.Intensity >= 1 {
		w.Intensity = 0.9999
	} else if w.Intensity < 0 {
		w.Intensity = 0.0001
	}
	packet := w.packet()
	state, grade := w.weatherState(), w.Intensity
	s.weatherMu.Unlock()
	s.broadcastZoneWeather(zone, packet)
	// Weather::SetWeather fires OnWeatherChange only via UpdateWeather,
	// which fires only when players in the zone received the packet.
	if s.zoneHasPlayers(zone) && s.Features != nil && s.Features.Scripts != nil {
		_, _ = s.Features.Scripts.TriggerServerEvent(ctx, scripting.ServerEventWeatherChange, zone, state, grade)
	}
}

// setZoneWeatherOverride mirrors Map::SetZoneWeather (Map.cpp:4783-4800):
// the raw state + intensity are stored in the zone override and broadcast
// immediately to players in the zone. Unlike Weather::SetWeather it takes
// an already-derived WeatherState (FOG, DRIZZLE, BLACKSNOW are reachable
// only here — GetWeatherState never derives them), stores unconditionally
// (no same-value no-op), sends the intensity verbatim (no clamp), and
// fires no WEATHER_EVENT_ON_CHANGE. The override is per-zone, matching
// Go's zone-global weather model (C++ ZoneDynamicInfo is per-Map);
// periodic regeneration keeps broadcasting the default object, exactly
// as C++ Weather::Update does, so the override wins again only on the
// next zone entry (Map::SendZoneWeather).
func (s *Server) setZoneWeatherOverride(zone uint32, state uint32, intensity float32) {
	if s == nil {
		return
	}
	s.weatherMu.Lock()
	if s.weatherOverrides == nil {
		s.weatherOverrides = make(map[uint32]zoneWeatherOverride)
	}
	s.weatherOverrides[zone] = zoneWeatherOverride{State: state, Intensity: intensity}
	packet := protocol.BuildWeather(state, intensity, false)
	s.weatherMu.Unlock()
	s.broadcastZoneWeather(zone, packet)
}

// zoneLightOverride is a Map::SetZoneOverrideLight (Map.cpp:4802) row:
// one override per area light, keyed by zone. The store mirrors the
// C++ erase-then-maybe-append exactly: clearing (override 0) removes
// the row, so zone entry resends only live overrides.
type zoneLightOverride struct {
	Area       uint32
	Override   uint32
	Transition uint32
}

func (s *Server) broadcastZoneLight(zone uint32, packet []byte) {
	if s == nil || packet == nil {
		return
	}
	s.sessionsMu.RLock()
	sessions := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil && sess.player.Zone == zone {
			sessions = append(sessions, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range sessions {
		_ = sess.write(uint16(protocol.OpcodeSMSG_OVERRIDE_LIGHT), packet, true)
	}
}

// setZoneLightOverride mirrors Map::SetZoneOverrideLight
// (Map.cpp:4802-4834): rows matching the area light are erased, a new
// row is appended only when the override id is nonzero, and the packet
// is broadcast to players in the zone unconditionally (including the
// clear). Like the weather override it is per-zone, where C++
// ZoneDynamicInfo is per-Map, and it fires no script event.
func (s *Server) setZoneLightOverride(zone, area, override, transition uint32) {
	if s == nil {
		return
	}
	s.weatherMu.Lock()
	if s.zoneLightOverrides == nil {
		s.zoneLightOverrides = make(map[uint32][]zoneLightOverride)
	}
	rows := s.zoneLightOverrides[zone]
	kept := rows[:0]
	for _, row := range rows {
		if row.Area != area {
			kept = append(kept, row)
		}
	}
	if override != 0 {
		kept = append(kept, zoneLightOverride{Area: area, Override: override, Transition: transition})
	}
	if len(kept) == 0 {
		delete(s.zoneLightOverrides, zone)
	} else {
		s.zoneLightOverrides[zone] = kept
	}
	packet := protocol.BuildOverrideLight(area, override, transition)
	s.weatherMu.Unlock()
	s.broadcastZoneLight(zone, packet)
}

// setZoneMusic mirrors Map::SetZoneMusic (Map.cpp:4749-4764): the
// music id is stored (0 included — the gunship clear) and PlayMusic
// broadcasts to players in the zone unconditionally, 0 included.
// Zone entry re-sends only a nonzero id (SendZoneDynamicInfo). Like
// the weather/light overrides it is per-zone, where C++
// ZoneDynamicInfo is per-Map, and it fires no script event.
func (s *Server) setZoneMusic(zone, music uint32) {
	if s == nil {
		return
	}
	s.weatherMu.Lock()
	if s.zoneMusic == nil {
		s.zoneMusic = make(map[uint32]uint32)
	}
	s.zoneMusic[zone] = music
	s.weatherMu.Unlock()
	packet := make([]byte, 4)
	packet[0] = byte(music)
	packet[1] = byte(music >> 8)
	packet[2] = byte(music >> 16)
	packet[3] = byte(music >> 24)
	s.sessionsMu.RLock()
	sessions := make([]*session, 0, len(s.sessions))
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil && sess.player.Zone == zone {
			sessions = append(sessions, sess)
		}
	}
	s.sessionsMu.RUnlock()
	for _, sess := range sessions {
		_ = sess.write(uint16(protocol.OpcodeSMSG_PLAY_MUSIC), packet, true)
	}
}

// zoneDynamicInfoExists reports whether a ZoneDynamicInfo entry
// stands for the zone: any of the operator[]-creating setters
// (SetZoneMusic/SetZoneWeather/SetZoneOverrideLight) or a generated
// default weather object. SendZoneDynamicInfo sends nothing without
// one (Map.cpp:4706-4708).
func (s *Server) zoneDynamicInfoExists(zone uint32) bool {
	s.weatherMu.Lock()
	defer s.weatherMu.Unlock()
	if _, ok := s.zoneMusic[zone]; ok {
		return true
	}
	if _, ok := s.weatherOverrides[zone]; ok {
		return true
	}
	if len(s.zoneLightOverrides[zone]) > 0 {
		return true
	}
	return s.weather[zone] != nil
}

// sendZoneLightOverrides is the Map::SendZoneDynamicInfo (Map.cpp:4704)
// light leg: every stored override for the zone is re-sent to the
// entering player, in stored order, after the music and weather legs.
func (s *Server) sendZoneLightOverrides(zone uint32, sess *session) {
	if s == nil || sess == nil {
		return
	}
	s.weatherMu.Lock()
	rows := append([]zoneLightOverride(nil), s.zoneLightOverrides[zone]...)
	s.weatherMu.Unlock()
	for _, row := range rows {
		_ = sess.write(uint16(protocol.OpcodeSMSG_OVERRIDE_LIGHT), protocol.BuildOverrideLight(row.Area, row.Override, row.Transition), true)
	}
}

func (s *Server) zoneWeatherOverride(zone uint32) (zoneWeatherOverride, bool) {
	if s == nil {
		return zoneWeatherOverride{}, false
	}
	s.weatherMu.Lock()
	defer s.weatherMu.Unlock()
	override, ok := s.weatherOverrides[zone]
	return override, ok
}

func (s *Server) zoneHasPlayers(zone uint32) bool {
	if s == nil {
		return false
	}
	s.sessionsMu.RLock()
	defer s.sessionsMu.RUnlock()
	for sess := range s.sessions {
		if sess.worldReady.Load() && sess.player != nil && sess.player.Zone == zone {
			return true
		}
	}
	return false
}

// ensureZoneWeather is the zone-entry SendZoneDynamicInfo
// (Map.cpp:4704-4723) plus the Player::UpdateZone generation leg
// (Player.cpp:7223-7226): music (nonzero only), then weather, then
// light overrides, in C++ order. The weather leg is
// SendZoneWeather (Map.cpp:4734-4747): a nonzero stored override
// verbatim, else the default object, else the fine packet — but
// only when a dynamic-info entry exists; with no entry and no
// default object nothing is sent. Generation is gated on
// CONFIG_WEATHER at this caller, the send legs are not.
func (s *Server) ensureZoneWeather(ctx context.Context, zone uint32, sess *session) {
	if s == nil || zone == 0 || sess == nil {
		return
	}
	s.weatherMu.Lock()
	music := s.zoneMusic[zone]
	s.weatherMu.Unlock()
	if music != 0 {
		packet := make([]byte, 4)
		packet[0] = byte(music)
		packet[1] = byte(music >> 8)
		packet[2] = byte(music >> 16)
		packet[3] = byte(music >> 24)
		_ = sess.write(uint16(protocol.OpcodeSMSG_PLAY_MUSIC), packet, true)
	}
	if override, ok := s.zoneWeatherOverride(zone); ok && override.State != 0 {
		_ = sess.write(uint16(protocol.OpcodeSMSG_WEATHER), protocol.BuildWeather(override.State, override.Intensity, false), true)
	} else {
		var weather *zoneWeather
		if s.Config.WeatherEnabled {
			weather = s.getOrGenerateZoneWeather(ctx, zone)
		} else {
			s.weatherMu.Lock()
			weather = s.weather[zone]
			s.weatherMu.Unlock()
		}
		if weather != nil {
			s.weatherMu.Lock()
			packet := weather.packet()
			s.weatherMu.Unlock()
			if packet != nil {
				_ = sess.write(uint16(protocol.OpcodeSMSG_WEATHER), packet, true)
			}
		} else if s.zoneDynamicInfoExists(zone) {
			// Weather::SendFineWeatherUpdateToPlayer
			// (Weather.cpp:199-203): state 0, intensity 0.
			_ = sess.write(uint16(protocol.OpcodeSMSG_WEATHER), protocol.BuildWeather(0, 0, false), true)
		}
	}
	s.sendZoneLightOverrides(zone, sess)
}

func (s *Server) updateWeather(ctx context.Context, now time.Time) {
	if s == nil || !s.Config.WeatherEnabled {
		return
	}
	type update struct {
		zone   uint32
		packet []byte
		state  uint32
		grade  float32
	}
	updates := make([]update, 0)
	changedZones := make([]uint32, 0)
	s.weatherMu.Lock()
	for zone, weather := range s.weather {
		if weather == nil || now.Before(weather.Next) {
			continue
		}
		weather.Next = now.Add(s.weatherInterval())
		if weather.regenerate(now) {
			// Weather::UpdateWeather (Weather.cpp) clamps the stored
			// intensity in place (>= 1 to 0.9999, < 0 to 0.0001) before
			// sending; packet() alone only clamped the wire copy, so a
			// worse-arm stack past 1.0 (radical 0.9999 + 0.3333) drifted
			// the stored value and every later regenerate trajectory.
			if weather.Intensity >= 1 {
				weather.Intensity = 0.9999
			} else if weather.Intensity < 0 {
				weather.Intensity = 0.0001
			}
			changedZones = append(changedZones, zone)
		}
	}
	s.weatherMu.Unlock()
	// Map::Update (Map.cpp:895-897): "Weather will be removed if not updated
	// (no players in zone anymore)" — a weather object whose regeneration
	// changed the weather but found no players in the zone is destroyed, so
	// the next entry starts fresh at FINE with a new ReGenerate.
	for _, zone := range changedZones {
		if !s.zoneHasPlayers(zone) {
			s.weatherMu.Lock()
			delete(s.weather, zone)
			s.weatherMu.Unlock()
			continue
		}
		s.weatherMu.Lock()
		w := s.weather[zone]
		var packet []byte
		var state uint32
		var grade float32
		if w != nil {
			packet = w.packet()
			state = w.weatherState()
			grade = w.Intensity
		}
		s.weatherMu.Unlock()
		if packet != nil {
			updates = append(updates, update{zone: zone, packet: packet, state: state, grade: grade})
		}
	}
	if len(updates) == 0 {
		return
	}
	for _, update := range updates {
		s.broadcastZoneWeather(update.zone, update.packet)
		// Weather::UpdateWeather fires OnWeatherChange only for zones
		// whose packet reached players (SendZoneMessage true); the
		// zoneHasPlayers gate above is that same gate, so the fire
		// sits on the broadcast leg, not the regeneration leg.
		if s.Features != nil && s.Features.Scripts != nil {
			_, _ = s.Features.Scripts.TriggerServerEvent(ctx, scripting.ServerEventWeatherChange, update.zone, update.state, update.grade)
		}
	}
}
