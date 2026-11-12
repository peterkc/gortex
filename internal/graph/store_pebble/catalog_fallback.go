package store_pebble

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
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

// A fallback is a new whole-publication commit, never a replacement of one
// repository or a blind rollback of an uncertain pointer. The checked pointer
// supplies the sole eligible predecessor; its predecessor is never followed.
func (c *catalog) recoverPrevious(ctx context.Context, pointer currentPointer, cause error) error {
	if pointer.Previous == "" {
		return previousRecoveryRefusal(corruptPayload, cause, errors.New("no previous publication"))
	}
	var previous catalogManifest
	raw, err := c.readCatalogManifest(filepath.Join(c.root, "catalog", pointer.Previous+".json"), &previous)
	if err != nil {
		var damaged *damagedObject
		if errors.As(err, &damaged) && raw != nil && digest(raw) != pointer.Previous {
			err = errors.Join(errors.New("previous manifest digest mismatch"), err)
		}
		return previousRecoveryRefusal(corruptPayload, cause, err)
	}
	if digest(raw) != pointer.Previous {
		return previousRecoveryRefusal(corruptPayload, cause, errors.New("previous manifest digest mismatch"))
	}
	if err := validateManifest(previous); err != nil {
		return previousRecoveryRefusal(corruptPayload, cause, err)
	}
	// The content-keyed predecessor retains the witness that originally selected
	// this exact epoch. Do not manufacture a completed result from orphan files.
	witnesses := 0
	for key, witness := range previous.Operations {
		if key == witness.Operation && witness.Epoch == previous.Epoch && witness.Predecessor == previous.Predecessor {
			witnesses++
		}
	}
	if witnesses != 1 {
		return previousRecoveryRefusal(corruptPayload, cause, errors.New("previous publication witness is missing or ambiguous"))
	}
	if err := c.validateRecoverySelection(previous); err != nil {
		return previousRecoveryRefusal(corruptPayload, cause, err)
	}
	if pointer.Witness.Epoch == math.MaxUint64 {
		return previousRecoveryRefusal(resourceCap, cause, errors.New("publication epoch exhausted"))
	}
	if pointer.Witness.Epoch < previous.Epoch {
		return previousRecoveryRefusal(corruptPayload, cause, errors.New("publication epoch is out of order"))
	}
	token, err := randomToken()
	if err != nil {
		return fail(ioFailure, "recover previous", versionRef{}, err)
	}
	previous.Epoch = pointer.Witness.Epoch + 1
	// Clear both fallback links. The suspect state must not become a fallback
	// again on this or the next owner, and recovery follows no older root.
	previous.Predecessor = ""
	for key, old := range previous.Operations {
		if old.CatalogTransition {
			delete(previous.Operations, key)
		}
	}
	versions := make(map[string]versionRef, len(previous.Versions))
	for key, ref := range previous.Versions {
		versions[key] = ref.Version
	}
	witness := operationWitness{CatalogTransition: true, Operation: "catalog:recovery:" + token, InputDigest: pointer.Previous, PublicationDigest: pointer.Previous, Epoch: previous.Epoch, Versions: versions, RecoveredFrom: pointer.Active}
	retainOperationWitness(&previous, witness)
	if err := validateManifest(previous); err != nil {
		return err
	}
	if err := c.commitManifest(ctx, previous, witness, versionRef{}); err != nil {
		return err
	}
	slog.Warn("store_pebble recovered previous publication; derived data may be stale", "suspect_manifest", pointer.Active, "recovered_manifest", pointer.Previous, "cause", cause)
	return nil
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
