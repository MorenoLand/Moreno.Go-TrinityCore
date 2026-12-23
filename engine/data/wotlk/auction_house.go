package wotlk

// AuctionHouseEntry is one AuctionHouse.dbc row; DepositRate is stored as one third of the real percentage.
type AuctionHouseEntry struct {
	ID              uint32
	FactionID       uint32
	DepositRate     uint32
	ConsignmentRate uint32
}

func (s *Store) AuctionHouse(id uint32) (AuctionHouseEntry, bool, error) {
	file, err := s.File("AuctionHouse")
	if err != nil {
		return AuctionHouseEntry{}, false, err
	}
	record, found := file.Find(id)
	if !found {
		return AuctionHouseEntry{}, false, nil
	}
	entry := AuctionHouseEntry{ID: id}
	for index, field := range []*uint32{&entry.FactionID, &entry.DepositRate, &entry.ConsignmentRate} {
		if *field, err = record.Uint32(1 + index); err != nil {
			return AuctionHouseEntry{}, false, err
		}
	}
	return entry, true, nil
}
