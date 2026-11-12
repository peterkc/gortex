package persistence

import "strconv"

type authoredFamily struct {
	kind AuthoredKind
	repo string
}

// A nil IDs slice selects a family in one repo. A non-nil slice selects only
// those keys, including an empty ID where that is the family's actual key.
type authoredRead struct {
	kind AuthoredKind
	repo string
	ids  []string
}

func (s *AuthoredStore) indexRecord(record AuthoredRecord) {
	key := record.key()
	s.records[key] = record
	if authoredEvent(record.Kind) {
		// normalizeAuthoredRecord already established a positive decimal ID.
		id, _ := strconv.ParseInt(record.ID, 10, 64)
		s.eventMax[record.Kind] = max(s.eventMax[record.Kind], id)
	}
	family := authoredFamily{key.kind, key.repo}
	if s.families[family] == nil {
		s.families[family] = make(map[authoredKey]struct{})
	}
	s.families[family][key] = struct{}{}
}

// The mutex protects both indices and the payload copy. Full Snapshot remains
// an explicit export path; adapters select their own families or exact keys.
func (s *AuthoredStore) selectedRecords(reads []authoredRead) []AuthoredRecord {
	records := s.records
	if reads != nil {
		records = make(map[authoredKey]AuthoredRecord)
		for _, read := range reads {
			if read.ids != nil {
				for _, id := range read.ids {
					key := authoredKey{read.kind, read.repo, id}
					if record, ok := s.records[key]; ok {
						records[key] = record
					}
				}
				continue
			}
			for key := range s.families[authoredFamily{read.kind, read.repo}] {
				records[key] = s.records[key]
			}
		}
	}
	if s.recordVisited != nil {
		for range records {
			s.recordVisited()
		}
	}
	return authoredSortedRecords(records)
}
