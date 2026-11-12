package store_pebble

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"path/filepath"
	"strings"

	"github.com/zzet/gortex/internal/storage"
)

// Only byte damage or unreadable/missing objects permits fallback. A valid
// content digest over malformed records or an unknown format is a named refusal.
type damagedObject struct{ error }

func (e *damagedObject) Unwrap() error { return e.error }

// A fallback is a new whole-publication commit, never a replacement of one
// repository or a blind rollback of an uncertain pointer. The checked pointer
// supplies the sole eligible predecessor; its predecessor is never followed.
func (c *catalog) recoverPrevious(ctx context.Context, pointer currentPointer, cause error) error {
	if pointer.Previous == "" {
		return cause
	}
	var previous catalogManifest
	raw, err := c.readCatalogManifest(filepath.Join(c.root, "catalog", pointer.Previous+".json"), &previous)
	if err != nil {
		return errors.Join(cause, fail(corruptPayload, "recover previous", versionRef{}, err))
	}
	if digest(raw) != pointer.Previous {
		return errors.Join(cause, fail(corruptPayload, "recover previous", versionRef{}, errors.New("previous manifest digest mismatch")))
	}
	if err := validateManifest(previous); err != nil {
		return errors.Join(cause, err)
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
		return errors.Join(cause, fail(corruptPayload, "recover previous", versionRef{}, errors.New("previous publication witness is missing or ambiguous")))
	}
	if err := c.validateRecoverySelection(previous); err != nil {
		return errors.Join(cause, err)
	}
	if pointer.Witness.Epoch == math.MaxUint64 || pointer.Witness.Epoch < previous.Epoch {
		return fail(resourceCap, "recover previous", versionRef{}, errors.New("publication epoch exhausted or out of order"))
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
	raw, err = marshalCatalogManifest(previous)
	if err != nil {
		return fail(invalidInput, "recover previous", versionRef{}, err)
	}
	if err := c.commitManifest(ctx, previous, witness, raw, versionRef{}); err != nil {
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
			return fail(corruptPayload, "recover selection", versionRef{}, errors.New("selected generation has no sealed locator"))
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
