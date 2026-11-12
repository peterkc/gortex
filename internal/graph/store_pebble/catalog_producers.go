package store_pebble

import (
	"context"
	"encoding/json"
	"github.com/zzet/gortex/internal/storage"
	"strconv"
)

// Withdrawal is a catalog fact, not an edit of immutable sealed bytes. The
// payload fingerprint prevents a later private producer write reviving it.
type producerWithdrawal struct {
	Generation         int64  `json:"generation"`
	Producer           string `json:"producer"`
	Reason             string `json:"reason"`
	PayloadFingerprint string `json:"payload_fingerprint"`
}
type producerPayload struct {
	storage.ProducerCompleteness
	WriteID string `json:"write_id,omitempty"`
}

func producerWithdrawalKey(id int64, producer string) string {
	return nativeCatalogKey("withdrawn-producer", strconv.FormatInt(id, 10), producer)
}
func (s *store) WithdrawProducer(ctx context.Context, id int64, producer, reason string) error {
	if s.IsNilGenerationHandle() || s.catalog == nil {
		return storage.ErrCatalogInvalidValue
	}
	return s.catalog.WithdrawProducer(ctx, id, producer, reason)
}
func (c *catalog) WithdrawProducer(ctx context.Context, id int64, producer, reason string) error {
	if id <= 0 {
		return nativeCatalogInvalid("positive generation required")
	}
	if err := nativeCatalogIDs(producer); err != nil {
		return err
	}
	if err := nativeCatalogText(reason); err != nil {
		return err
	}
	if err := contextError(ctx, "withdraw producer", versionRef{}); err != nil {
		return err
	}
	source, err := c.primary.generationStore(id)
	if err != nil {
		return err
	}
	if source == nil {
		return nativeCatalogStale("producer is undeclared")
	}
	return c.changeRecords(ctx, "withdraw producer", func(m *catalogManifest) error {
		return source.readContext(ctx, func(r baseRows) error {
			raw, err := r.get(sidecarKey(producerNS, producer))
			if err != nil {
				return err
			}
			if raw == nil {
				return nativeCatalogStale("producer is undeclared")
			}
			effective, err := effectiveProducerRaw(*m, id, producer, raw)
			if err != nil {
				return err
			}
			var row producerPayload
			if err := json.Unmarshal(effective, &row); err != nil {
				return err
			}
			if row.State == storage.ProducerStateUnavailable {
				return nativeCatalogStale("producer is already unavailable")
			}
			return nativeCatalogPut(m, producerWithdrawalKey(id, producer), producerWithdrawal{id, producer, reason, digest(raw)})
		})
	})
}
func effectiveProducerRaw(m catalogManifest, id int64, producer string, raw []byte) ([]byte, error) {
	withdrawn, found, err := nativeCatalogRead[producerWithdrawal](m, producerWithdrawalKey(id, producer))
	if err != nil {
		return nil, err
	}
	if !found || withdrawn.PayloadFingerprint != digest(raw) {
		return raw, nil
	}
	var row producerPayload
	if err := json.Unmarshal(raw, &row); err != nil {
		return nil, err
	}
	row.State = storage.ProducerStateUnavailable
	row.Reason = withdrawn.Reason
	return json.Marshal(row)
}
func (s *store) producerRecords() catalogManifest {
	if s.catalog != nil {
		if records := s.catalog.generationRecords.Load(); records != nil {
			return catalogManifest{Records: *records}
		}
	}
	return catalogManifest{}
}
func effectiveProducerRows(r baseRows, m catalogManifest, id int64, visit func(storage.ProducerCompleteness) error) error {
	return r.scan(sidecarKey(producerNS), func(key, raw []byte) (bool, error) {
		parts, err := sidecarParts(key)
		if err != nil {
			return false, err
		}
		if len(parts) != 1 {
			return false, invalid("invalid producer key")
		}
		raw, err = effectiveProducerRaw(m, id, parts[0], raw)
		if err != nil {
			return false, err
		}
		var row storage.ProducerCompleteness
		if err := json.Unmarshal(raw, &row); err != nil {
			return false, err
		}
		err = visit(row)
		return err == nil, err
	})
}
func (s *store) validateEffectiveProducers(r baseRows, required []string) error {
	missing := make(map[string]bool, len(required))
	for _, name := range required {
		missing[name] = true
	}
	err := effectiveProducerRows(r, s.producerRecords(), s.ViewGeneration(), func(row storage.ProducerCompleteness) error {
		if row.State == storage.ProducerStateBuilding {
			return storage.ErrPayloadGenerationIncomplete
		}
		if row.State == storage.ProducerStateComplete {
			delete(missing, row.Producer)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(missing) != 0 {
		return storage.ErrPayloadGenerationIncomplete
	}
	return nil
}

// S carries an effective withdrawal into its new immutable copy. The source
// and its sealed inventory never change, including on a failed S.
func (s *store) copyProducerWithdrawals(ctx context.Context, r baseRows, destination *store) error {
	records := s.producerRecords()
	return r.scan(sidecarKey(producerNS), func(key, raw []byte) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		parts, err := sidecarParts(key)
		if err != nil {
			return false, err
		}
		if len(parts) != 1 {
			return false, invalid("invalid producer key")
		}
		effective, err := effectiveProducerRaw(records, s.ViewGeneration(), parts[0], raw)
		if err != nil {
			return false, err
		}
		if string(effective) == string(raw) {
			return true, nil
		}
		err = destination.write(func(w *baseWrite) error { return w.b.Set(key, effective, nil) })
		return err == nil, err
	})
}
