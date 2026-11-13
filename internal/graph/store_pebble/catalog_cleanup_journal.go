package store_pebble

import (
	"context"
	"encoding/json"

	"github.com/zzet/gortex/internal/storage"
)

func validateNativeCleanupEntry(entry storage.CleanupEntry) error {
	if err := nativeCatalogIDs(entry.CleanupID, entry.OpaqueTargetIDs, entry.Reason); err != nil {
		return err
	}
	if err := nativeCatalogText(entry.LastError); err != nil {
		return err
	}
	switch entry.Phase {
	case storage.CleanupPhasePending, storage.CleanupPhaseGrace, storage.CleanupPhaseDeleting, storage.CleanupPhaseDone, storage.CleanupPhaseFailed:
		return nil
	default:
		return nativeCatalogInvalid("invalid cleanup phase")
	}
}

func (c *catalog) UpsertCleanupEntry(ctx context.Context, entry storage.CleanupEntry) error {
	if err := validateNativeCleanupEntry(entry); err != nil {
		return err
	}
	return c.changeRecords(ctx, "upsert cleanup entry", func(m *catalogManifest) error {
		return nativeCatalogPut(m, nativeCatalogKey("cleanup", entry.CleanupID), entry)
	})
}
func (c *catalog) GetCleanupEntry(ctx context.Context, id string) (storage.CleanupEntry, bool, error) {
	if err := nativeCatalogText(id); err != nil {
		return storage.CleanupEntry{}, false, err
	}
	return nativeCatalogGet[storage.CleanupEntry](ctx, c, nativeCatalogKey("cleanup", id))
}
func (c *catalog) ListCleanupEntries(ctx context.Context) ([]storage.CleanupEntry, error) {
	return nativeCatalogList[storage.CleanupEntry](ctx, c, "cleanup")
}
func (c *catalog) DeleteCleanupEntry(ctx context.Context, id string) error {
	if err := nativeCatalogIDs(id); err != nil {
		return err
	}
	return c.changeRecords(ctx, "delete cleanup entry", func(m *catalogManifest) error {
		key := nativeCatalogKey("cleanup", id)
		if _, found := m.Records[key]; !found {
			return storage.ErrCatalogNotFound
		}
		catalogDeleteRecord(m, key)
		return nil
	})
}

func nativeCleanupAttemptID(entry storage.CleanupEntry) (string, error) {
	var envelope struct {
		ID string `json:"cleanup_attempt_id"`
	}
	if err := json.Unmarshal([]byte(entry.OpaqueTargetIDs), &envelope); err != nil {
		return "", err
	}
	return envelope.ID, nil
}
func requireNativeCleanupAttempt(entry storage.CleanupEntry, expected string) error {
	id, err := nativeCleanupAttemptID(entry)
	if err != nil || expected == "" || id != expected {
		return nativeCatalogStale("cleanup attempt changed")
	}
	return nil
}
func setNativeCleanupAttempt(entry storage.CleanupEntry, id string) (storage.CleanupEntry, error) {
	if id == "" {
		return storage.CleanupEntry{}, nativeCatalogStale("empty cleanup attempt")
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal([]byte(entry.OpaqueTargetIDs), &payload); err != nil {
		return storage.CleanupEntry{}, err
	}
	if payload == nil {
		return storage.CleanupEntry{}, nativeCatalogStale("cleanup target is not an object")
	}
	raw, err := json.Marshal(id)
	if err != nil {
		return storage.CleanupEntry{}, err
	}
	payload["cleanup_attempt_id"] = raw
	raw, err = json.Marshal(payload)
	if err != nil {
		return storage.CleanupEntry{}, err
	}
	entry.OpaqueTargetIDs = string(raw)
	return entry, nil
}

func (c *catalog) CreateCleanupAttempt(ctx context.Context, entry storage.CleanupEntry, expected string) error {
	if err := validateNativeCleanupEntry(entry); err != nil {
		return err
	}
	if err := requireNativeCleanupAttempt(entry, expected); err != nil {
		return err
	}
	return c.changeRecords(ctx, "create cleanup attempt", func(m *catalogManifest) error {
		key := nativeCatalogKey("cleanup", entry.CleanupID)
		if _, found := m.Records[key]; found {
			return nativeCatalogStale("cleanup already exists")
		}
		return nativeCatalogPut(m, key, entry)
	})
}
func (c *catalog) GetCleanupAttempt(ctx context.Context, id, expected string) (storage.CleanupEntry, error) {
	entry, found, err := c.GetCleanupEntry(ctx, id)
	if err != nil {
		return storage.CleanupEntry{}, err
	}
	if !found {
		return storage.CleanupEntry{}, nativeCatalogStale("cleanup completed")
	}
	if err := requireNativeCleanupAttempt(entry, expected); err != nil {
		return storage.CleanupEntry{}, err
	}
	return entry, nil
}
func (c *catalog) AdvanceCleanupAttempt(ctx context.Context, entry storage.CleanupEntry, expected string) error {
	if err := validateNativeCleanupEntry(entry); err != nil {
		return err
	}
	if err := requireNativeCleanupAttempt(entry, expected); err != nil {
		return err
	}
	return c.changeRecords(ctx, "advance cleanup attempt", func(m *catalogManifest) error {
		key := nativeCatalogKey("cleanup", entry.CleanupID)
		current, found, err := nativeCatalogRead[storage.CleanupEntry](*m, key)
		if err != nil {
			return err
		}
		if !found {
			return nativeCatalogStale("cleanup completed")
		}
		if err := requireNativeCleanupAttempt(current, expected); err != nil {
			return err
		}
		return nativeCatalogPut(m, key, entry)
	})
}
func (c *catalog) UpgradeCleanupAttempt(ctx context.Context, snapshot storage.CleanupEntry, attempt string) (storage.CleanupEntry, error) {
	var out storage.CleanupEntry
	err := c.changeRecords(ctx, "upgrade cleanup attempt", func(m *catalogManifest) error {
		key := nativeCatalogKey("cleanup", snapshot.CleanupID)
		current, found, err := nativeCatalogRead[storage.CleanupEntry](*m, key)
		if err != nil {
			return err
		}
		if !found || current != snapshot {
			return nativeCatalogStale("legacy cleanup moved")
		}
		id, err := nativeCleanupAttemptID(current)
		if err != nil {
			return err
		}
		if id != "" {
			return nativeCatalogStale("cleanup already has an attempt")
		}
		out, err = setNativeCleanupAttempt(current, attempt)
		if err != nil {
			return err
		}
		return nativeCatalogPut(m, key, out)
	})
	return out, err
}
func (c *catalog) DeleteCleanupAttempt(ctx context.Context, id, expected string) error {
	if err := nativeCatalogIDs(id); err != nil {
		return err
	}
	return c.changeRecords(ctx, "delete cleanup attempt", func(m *catalogManifest) error {
		key := nativeCatalogKey("cleanup", id)
		current, found, err := nativeCatalogRead[storage.CleanupEntry](*m, key)
		if err != nil {
			return err
		}
		if !found {
			return nativeCatalogStale("cleanup completed")
		}
		if err := requireNativeCleanupAttempt(current, expected); err != nil {
			return err
		}
		catalogDeleteRecord(m, key)
		return nil
	})
}

func (c *catalog) DeleteCompletedCleanupForRecovery(ctx context.Context, checkout, incarnation, id string) error {
	if err := nativeCatalogText(checkout, incarnation, id); err != nil {
		return err
	}
	return c.changeRecords(ctx, "delete completed cleanup for recovery", func(m *catalogManifest) error {
		row, found, err := nativeCatalogRead[storage.Checkout](*m, nativeCatalogKey("checkout", checkout))
		if err != nil {
			return err
		}
		if !found || row.Incarnation != incarnation || row.State != storage.CheckoutStateReconciling || row.ActiveIntentTransitionID != "" {
			return nil
		}
		key := nativeCatalogKey("cleanup", id)
		entry, found, err := nativeCatalogRead[storage.CleanupEntry](*m, key)
		if err != nil {
			return err
		}
		if found && entry.Phase == storage.CleanupPhaseDone {
			catalogDeleteRecord(m, key)
		}
		return nil
	})
}
