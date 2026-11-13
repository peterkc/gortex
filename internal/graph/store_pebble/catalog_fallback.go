package store_pebble

import (
	"errors"
	"io"
	"os"
	"strings"

	"github.com/zzet/gortex/internal/storage"
)

// Only proven byte damage or missing objects permits fallback. Operational
// failures and digest-valid malformed content must leave the publication intact.
type damagedObject struct{ error }

func (e *damagedObject) Unwrap() error { return e.error }

func missingOrShortRead(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func damagedJSON(raw []byte, expected string, err error) bool {
	var failure *lifecycleError
	if errors.As(err, &failure) && (failure.Kind == resourceCap || failure.Kind == unsupported) {
		return false
	}
	if raw != nil {
		return digest(raw) != expected
	}
	return missingOrShortRead(err)
}

func previousRecoveryRefusal(kind errorKind, cause, detail error) error {
	return fail(kind, "recover previous; rebuild derived data", versionRef{}, errors.Join(detail, cause))
}

// Unselected retained locators and attachment proofs remain lazy. Only actual
// selected route/graph/ref roots participate in the startup completeness check.
func (c *catalog) validateRecoverySelection(m catalogManifest) error {
	references := make(map[int64]sealedReference, len(m.Versions))
	for _, reference := range m.Versions {
		references[reference.Generation] = reference
	}
	add := func(id int64) error {
		if id == 0 {
			return nil
		}
		reference, found := m.SealedGenerations[id]
		if !found {
			if id < 0 || id > m.GenerationHighWater {
				return fail(corruptPayload, "recover selection", versionRef{}, errors.New("selected generation is outside the recorded allocation"))
			}
			// Like SQLite, catalog routes/graphs/refs may name Building work.
			// This metadata reference neither seals it nor adopts its writer.
			return nil
		}
		references[id] = reference
		return nil
	}
	for key := range m.Records {
		if !strings.HasPrefix(key, nativeCatalogPrefix) {
			continue
		}
		kind := strings.Split(strings.TrimPrefix(key, nativeCatalogPrefix), "/")[0]
		switch kind {
		case "graph":
			value, _, err := nativeCatalogRead[storage.DedicatedGraph](m, key)
			if err != nil {
				return err
			}
			if err := add(value.ActiveGenerationID); err != nil {
				return err
			}
		case "ref":
			value, _, err := nativeCatalogRead[storage.RefView](m, key)
			if err != nil {
				return err
			}
			if err := add(value.ActiveGenerationID); err != nil {
				return err
			}
		case "route":
			value, _, err := nativeCatalogRead[storage.CheckoutRoute](m, key)
			if err != nil {
				return err
			}
			if value.State == storage.RouteActive {
				if err := add(value.CommitGenerationID); err != nil {
					return err
				}
				if err := add(value.DirtyGenerationID); err != nil {
					return err
				}
			}
		}
	}
	for _, reference := range references {
		if err := c.validateSeal(reference); err != nil {
			return err
		}
	}
	return nil
}
