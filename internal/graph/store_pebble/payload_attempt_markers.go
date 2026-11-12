package store_pebble

import (
	"errors"
	"os"
	"path/filepath"
)

// A stopped attempt is terminal private work, not a retained storage failure.
type buildStop struct {
	Format      int    `json:"format"`
	Operation   string `json:"operation"`
	InputDigest string `json:"input_digest"`
}

func (c *catalog) recordBuildStop(b *buildAttempt) error {
	if err := c.checkClaim(b); err != nil {
		return err
	}
	marker := buildStop{Format: catalogFormat, Operation: b.record.Request.Operation, InputDigest: b.record.InputDigest}
	path := filepath.Join(c.root, "builds", digest([]byte(marker.Operation)), "stopped.json")
	err := writeSyncedJSON(path, marker)
	if errors.Is(err, os.ErrExist) {
		var old buildStop
		if _, err := readJSON(path, &old); err != nil {
			return err
		}
		if old != marker {
			return fail(corruptPayload, "build stop", b.record.Request.Inputs.Version, errors.New("invalid durable stopped record"))
		}
		return nil
	}
	return err
}

// Only the newest exact request reaches this path. A terminal marker grants a
// fresh attempt, not transfer of the old writer or publication of its payload.
// Sealed locators keep orphan bytes readable for later explicit adoption/reclaim.
func (c *catalog) priorAttemptTerminal(g *generationEntry) (bool, error) {
	record := g.record
	dir := filepath.Join(c.root, "builds", digest([]byte(record.Request.Operation)))
	var failure buildFailure
	_, err := readJSON(filepath.Join(dir, "failure.json"), &failure)
	if err == nil {
		if failure.Format != catalogFormat || failure.Operation != record.Request.Operation || failure.InputDigest != record.InputDigest {
			err = errors.New("invalid durable failure record")
		}
		return err == nil, wrapPriorAttemptError(record, err)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false, wrapPriorAttemptError(record, err)
	}
	var stopped buildStop
	_, err = readJSON(filepath.Join(dir, "stopped.json"), &stopped)
	if err == nil {
		if stopped != (buildStop{Format: catalogFormat, Operation: record.Request.Operation, InputDigest: record.InputDigest}) {
			err = errors.New("invalid durable stopped record")
		}
		return err == nil, wrapPriorAttemptError(record, err)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return false, wrapPriorAttemptError(record, err)
	}
	var sealed sealedReference
	_, err = readJSON(filepath.Join(dir, "sealed.json"), &sealed)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err == nil && (sealed.Generation != record.Generation || sealed.Version != record.Request.Inputs.Version || sealed.InputDigest != record.InputDigest || !validDigest(sealed.Seal)) {
		err = errors.New("invalid durable sealed record")
	}
	if err != nil {
		return false, wrapPriorAttemptError(record, err)
	}
	g.reference = sealed
	return true, nil
}

func wrapPriorAttemptError(record attemptRecord, err error) error {
	if err == nil {
		return nil
	}
	return fail(corruptPayload, "begin payload generation", record.Request.Inputs.Version, err)
}
