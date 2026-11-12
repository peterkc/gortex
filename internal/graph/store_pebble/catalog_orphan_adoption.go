package store_pebble

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"

	"github.com/zzet/gortex/internal/storage"
)

// A recovered claim authorizes only this sealed locator. It never reopens the
// abandoned writer, selects a route, or changes the immutable attempt record.
type recoveredGenerationClaim struct {
	Reference   sealedReference `json:"reference"`
	Incarnation string          `json:"incarnation"`
	OwnerToken  string          `json:"owner_token"`
}

func validateRecoveredGenerationClaim(m catalogManifest, claim recoveredGenerationClaim) error {
	if claim.Reference.Generation <= 0 || claim.Incarnation == "" || claim.OwnerToken == "" || m.SealedGenerations[claim.Reference.Generation] != claim.Reference {
		return nativeCatalogInvalid("invalid recovered generation claim")
	}
	return nil
}

// Adopt explicitly admits an abandoned sealed orphan to SealedGenerations.
// The original request proves exact inputs; expected guards the current catalog.
func (c *catalog) Adopt(ctx context.Context, request baseBuildRequest, locator sealedReference, expected catalogGuard) error {
	if err := contextError(ctx, "adopt sealed generation", locator.Version); err != nil {
		return err
	}
	req, fingerprint, err := captureBuildRequest(request)
	if err != nil {
		return err
	}
	c.mu.Lock()
	if err := c.check("adopt sealed generation"); err != nil {
		c.mu.Unlock()
		return err
	}
	entry := c.generations[locator.Generation]
	if entry != nil && (entry.attempt != nil || entry.record.Incarnation == c.incarnation) {
		c.mu.Unlock()
		return fail(staleOwner, "adopt sealed generation", locator.Version, errors.New("current incarnation owns the candidate"))
	}
	if locator.Generation <= 0 || entry == nil || entry.reference != locator || entry.record.InputDigest != fingerprint || locator.InputDigest != fingerprint || locator.Version != req.Inputs.Version {
		c.mu.Unlock()
		return fail(invalidInput, "adopt sealed generation", locator.Version, storage.ErrCatalogInvalidValue)
	}
	record := entry.record
	c.mu.Unlock()
	if err := c.validateSeal(locator); err != nil {
		return err
	}
	// These terminal markers do not grant sealed adoption authority.
	dir := filepath.Join(c.root, "builds", digest([]byte(req.Operation)))
	for _, name := range []string{"failure.json", "stopped.json"} {
		var marker buildStop
		if _, err := readJSON(filepath.Join(dir, name), &marker); !errors.Is(err, os.ErrNotExist) {
			if err != nil {
				return fail(corruptPayload, "adopt sealed generation", locator.Version, err)
			}
			return fail(staleOwner, "adopt sealed generation", locator.Version, storage.ErrPayloadGenerationIncomplete)
		}
	}
	token, err := randomToken()
	if err != nil {
		return fail(ioFailure, "adopt sealed generation", locator.Version, err)
	}
	key := nativeCatalogKey("recovered-generation", strconv.FormatInt(locator.Generation, 10))
	return c.changeRecords(ctx, "adopt sealed generation", func(m *catalogManifest) error {
		prior, found, err := nativeCatalogRead[recoveredGenerationClaim](*m, key)
		if err != nil {
			return err
		}
		if found {
			if prior.Reference != locator {
				return nativeCatalogStale("adopted locator changed")
			}
			return nil // completed adoption is inspectable across owners; no second claim
		}
		if err := c.checkGuard(expected); err != nil {
			return err
		}
		if err := c.checkInputs(req.Inputs); err != nil {
			return err
		}
		if entry.attempt != nil || entry.record.InputDigest != fingerprint || entry.reference != locator {
			return nativeCatalogStale("candidate ownership changed")
		}
		if _, found := m.SealedGenerations[locator.Generation]; found || m.CleanupFences[locator.Version.key()] != "" {
			return nativeCatalogStale("candidate already published or fenced")
		}
		m.SealedGenerations[locator.Generation] = locator
		if err := recordNativeGenerationPublication(m, &buildAttempt{record: record}, 0); err != nil {
			return err
		}
		return nativeCatalogPut(m, key, recoveredGenerationClaim{Reference: locator, Incarnation: c.incarnation, OwnerToken: token})
	})
}
