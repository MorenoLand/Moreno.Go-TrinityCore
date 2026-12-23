package world

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/md5"
	"io"

	"github.com/MorenoLand/Moreno.Go-MorenoCore/engine/database"
	"github.com/MorenoLand/Moreno.Go-MorenoCore/pkg/protocol"
)

const (
	maxSecureAddons         = 25
	addonBanned       uint8 = 0
	addonSecureHidden uint8 = 2
)

var addonTData = []byte{
	0xC3, 0x5B, 0x50, 0x84, 0xB9, 0x3E, 0x32, 0x42, 0x8C, 0xD0, 0xC7, 0x48, 0xFA, 0x0E, 0x5D, 0x54,
	0x5A, 0xA3, 0x0E, 0x14, 0xBA, 0x9E, 0x0D, 0xB9, 0x5D, 0x8B, 0xEE, 0xB6, 0x84, 0x93, 0x45, 0x75,
	0xFF, 0x31, 0xFE, 0x2F, 0x64, 0x3F, 0x3D, 0x6D, 0x07, 0xD9, 0x44, 0x9B, 0x40, 0x85, 0x59, 0x34,
	0x4E, 0x10, 0xE1, 0xE7, 0x43, 0x69, 0xEF, 0x7C, 0x16, 0xFC, 0xB4, 0xED, 0x1B, 0x95, 0x28, 0xA8,
	0x23, 0x76, 0x51, 0x31, 0x57, 0x30, 0x2B, 0x79, 0x08, 0x50, 0x10, 0x1C, 0x4A, 0x1A, 0x2C, 0xC8,
	0x8B, 0x8F, 0x05, 0x2D, 0x22, 0x3D, 0xDB, 0x5A, 0x24, 0x7A, 0x0F, 0x13, 0x50, 0x37, 0x8F, 0x5A,
	0xCC, 0x9E, 0x04, 0x44, 0x0E, 0x87, 0x01, 0xD4, 0xA3, 0x15, 0x94, 0x16, 0x34, 0xC6, 0xC2, 0xC3,
	0xFB, 0x49, 0xFE, 0xE1, 0xF9, 0xDA, 0x8C, 0x50, 0x3C, 0xBE, 0x2C, 0xBB, 0x57, 0xED, 0x46, 0xB9,
	0xAD, 0x8B, 0xC6, 0xDF, 0x0E, 0xD6, 0x0F, 0xBE, 0x80, 0xB3, 0x8B, 0x1E, 0x77, 0xCF, 0xAD, 0x22,
	0xCF, 0xB7, 0x4B, 0xCF, 0xFB, 0xF0, 0x6B, 0x11, 0x45, 0x2D, 0x7A, 0x81, 0x18, 0xF2, 0x92, 0x7E,
	0x98, 0x56, 0x5D, 0x5E, 0x69, 0x72, 0x0A, 0x0D, 0x03, 0x0A, 0x85, 0xA2, 0x85, 0x9C, 0xCB, 0xFB,
	0x56, 0x6E, 0x8F, 0x44, 0xBB, 0x8F, 0x02, 0x22, 0x68, 0x63, 0x97, 0xBC, 0x85, 0xBA, 0xA8, 0xF7,
	0xB5, 0x40, 0x68, 0x3C, 0x77, 0x86, 0x6F, 0x4B, 0xD7, 0x88, 0xCA, 0x8A, 0xD7, 0xCE, 0x36, 0xF0,
	0x45, 0x6E, 0xD5, 0x64, 0x79, 0x0F, 0x17, 0xFC, 0x64, 0xDD, 0x10, 0x6F, 0xF3, 0xF5, 0xE0, 0xA6,
	0xC3, 0xFB, 0x1B, 0x8C, 0x29, 0xEF, 0x8E, 0xE5, 0x34, 0xCB, 0xD1, 0x2A, 0xCE, 0x79, 0xC3, 0x9A,
	0x0D, 0x36, 0xEA, 0x01, 0xE0, 0xAA, 0x91, 0x20, 0x54, 0xF0, 0x72, 0xD8, 0x1E, 0xC7, 0x89, 0xD2,
}

type secureAddon struct {
	name   string
	status uint8
	hasKey bool
}

type bannedAddon struct {
	id                  uint32
	nameMD5, versionMD5 [md5.Size]byte
	timestamp           uint32
}

// loadAddons mirrors AddonMgr::LoadFromDB (AddonMgr.cpp:44-96); banned rows are numbered after the client's own BannedAddOns.dbc.
func (s *Server) loadAddons(ctx context.Context) {
	if s == nil || s.CharactersStore == nil || s.CharactersStore.DB == nil {
		return
	}
	s.knownAddons, s.bannedAddons = make(map[string]uint32), nil
	rows, err := s.CharactersStore.DB.QueryContext(ctx, "SELECT name, crc FROM addons")
	if err != nil {
		s.Logger.Warn("failed to load known addons", "error", err)
		return
	}
	for rows.Next() {
		var name string
		var crc uint32
		if err := rows.Scan(&name, &crc); err == nil {
			s.knownAddons[name] = crc
		}
	}
	_ = rows.Close()
	dbcRows := uint32(0)
	if s.Data != nil {
		if file, err := s.Data.File("BannedAddOns"); err == nil {
			for index := 0; index < file.Records(); index++ {
				if record, err := file.Record(index); err == nil {
					dbcRows = max(dbcRows, record.Uint32Unchecked(0)+1)
				}
			}
		}
	}
	query := "SELECT Id, Name, Version, UNIX_TIMESTAMP(Timestamp) FROM banned_addons ORDER BY Timestamp"
	if s.CharactersStore.Backend == database.BackendSQLite {
		query = "SELECT Id, Name, Version, CAST(strftime('%s', Timestamp) AS INTEGER) FROM banned_addons ORDER BY Timestamp"
	}
	if rows, err = s.CharactersStore.DB.QueryContext(ctx, query); err != nil {
		s.Logger.Warn("failed to load banned addons", "error", err)
		return
	}
	defer rows.Close()
	for rows.Next() {
		var addon bannedAddon
		var name, version string
		if err := rows.Scan(&addon.id, &name, &version, &addon.timestamp); err != nil {
			s.Logger.Warn("banned addon row skipped", "error", err)
			continue
		}
		addon.id += dbcRows
		addon.nameMD5, addon.versionMD5 = md5.Sum([]byte(name)), md5.Sum([]byte(version))
		s.bannedAddons = append(s.bannedAddons, addon)
	}
	s.Logger.Info("loaded addons", "known", len(s.knownAddons), "banned", len(s.bannedAddons))
}

// readAddonsInfo mirrors WorldSession::ReadAddonsInfo (WorldSession.cpp:1071-1147); addons after a truncated entry stay banned without a key.
func (s *Server) readAddonsInfo(payload []byte) []secureAddon {
	reader := protocol.NewReader(payload)
	size, err := reader.ReadU32()
	if err != nil || size == 0 || size > 0xFFFFF {
		return nil
	}
	stream, err := zlib.NewReader(bytes.NewReader(payload[reader.Position():]))
	if err != nil {
		return nil
	}
	defer stream.Close()
	decoded, err := io.ReadAll(io.LimitReader(stream, int64(size)+1))
	if err != nil || len(decoded) > int(size) {
		return nil
	}
	data := protocol.NewReader(append(decoded, make([]byte, int(size)-len(decoded))...))
	count, err := data.ReadU32()
	if err != nil {
		return nil
	}
	addons := make([]secureAddon, min(count, maxSecureAddons))
	for i := range addons {
		addon := &addons[i]
		if addon.name, err = data.ReadCString(); err != nil {
			break
		}
		key, err := data.ReadI8()
		if err != nil {
			break
		}
		addon.hasKey = key > 0
		crc, err := data.ReadU32()
		if err != nil {
			break
		}
		if _, err = data.ReadU32(); err != nil {
			break
		}
		if known, ok := s.knownAddons[addon.name]; ok && (crc == known || !addon.hasKey) {
			addon.status = addonSecureHidden
		}
	}
	return addons
}

// buildAddonsInfo mirrors WorldSession::SendAddonsInfo (WorldSession.cpp:1149-1224).
func (s *Server) buildAddonsInfo(addons []secureAddon) []byte {
	response := protocol.NewBuffer(4 + len(addons)*8)
	for _, addon := range addons {
		infoProvided := addon.status != addonBanned || addon.hasKey
		response.WriteU8(addon.status)
		response.WriteBool(infoProvided)
		if infoProvided {
			response.WriteBool(!addon.hasKey)
			if !addon.hasKey {
				response.Write(addonTData)
			}
			response.WriteU32(0)
		}
		response.WriteU8(0)
	}
	response.WriteU32(uint32(len(s.bannedAddons)))
	for _, banned := range s.bannedAddons {
		response.WriteU32(banned.id)
		response.Write(banned.nameMD5[:])
		response.Write(banned.versionMD5[:])
		response.WriteU32(banned.timestamp)
		response.WriteU32(1)
	}
	return response.Bytes()
}
