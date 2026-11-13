package persistence

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"

	"github.com/cockroachdb/pebble/v2"
)

type authoredRead struct {
	kind AuthoredKind
	repo string
	ids  []string
}

func authoredEvent(kind AuthoredKind) bool {
	return kind == AuthoredSavingsEvents || kind == AuthoredCLIEvents
}
func authoredEventID(id string) (int64, error) {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 || strconv.FormatInt(n, 10) != id {
		return 0, fmt.Errorf("authored event ID %q: %w", id, ErrAuthoredInvalid)
	}
	return n, nil
}
func (s *AuthoredStore) decodeRecord(key, raw []byte) (AuthoredRecord, error) {
	var record AuthoredRecord
	if err := decodeAuthoredJSON(raw, &record); err != nil {
		return record, fmt.Errorf("authored stored record: %w: %w", ErrAuthoredInvalid, err)
	}
	normalized, err := normalizeAuthoredRecord(record)
	if err != nil {
		return record, err
	}
	if !bytes.Equal(key, s.recordKey(record)) {
		return record, fmt.Errorf("authored record key mismatch: %w", ErrAuthoredInvalid)
	}
	return normalized, nil
}
func (s *AuthoredStore) readRecord(reader authoredReader, key []byte) (AuthoredRecord, error) {
	raw, closer, err := reader.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return AuthoredRecord{}, nil
	}
	if err != nil {
		return AuthoredRecord{}, err
	}
	defer closer.Close()
	return s.decodeRecord(key, raw)
}

// Nil reads select the scope for explicit export. A nil ID list selects only
// its family; point reads never scan unrelated records or event history.
func (s *AuthoredStore) selectedRecords(reader authoredReader, reads []authoredRead) ([]AuthoredRecord, error) {
	records := map[authoredKey]AuthoredRecord{}
	scan := func(prefix []byte) error {
		iter, err := reader.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: authoredPrefixEnd(prefix)})
		if err != nil {
			return err
		}
		defer iter.Close()
		for valid := iter.First(); valid; valid = iter.Next() {
			record, err := s.decodeRecord(iter.Key(), iter.Value())
			if err != nil {
				return err
			}
			records[record.key()] = record
		}
		return iter.Error()
	}
	if reads == nil {
		if err := scan(authoredTuple('r', s.scope)); err != nil {
			return nil, err
		}
	} else {
		for _, read := range reads {
			if read.ids == nil {
				if err := scan(authoredTuple('r', s.scope, string(read.kind), read.repo)); err != nil {
					return nil, err
				}
			} else {
				for _, id := range read.ids {
					key := authoredTuple('r', s.scope, string(read.kind), read.repo, id)
					record, err := s.readRecord(reader, key)
					if err != nil {
						return nil, err
					}
					if record.Revision != 0 {
						records[record.key()] = record
					}
				}
			}
		}
	}
	if s.recordVisited != nil {
		for range records {
			s.recordVisited()
		}
	}
	return authoredSortedRecords(records), nil
}

func (s *AuthoredStore) eventMaximum(kind AuthoredKind) (int64, error) {
	maximum, err := authoredCounter(s.engine.db, s.metaKey("max/"+string(kind)))
	if err != nil {
		return 0, err
	}
	if maximum > uint64(^uint64(0)>>1) {
		return 0, fmt.Errorf("authored event high-water: %w", ErrAuthoredInvalid)
	}
	return int64(maximum), nil
}
