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
	return writeSyncedJSON(path, marker)
}

// Only a prior-incarnation attempt reaches this path under exclusive ownership.
// Unsealed private work is failed durably before allocating its replacement.
// A terminal marker grants fresh work, never transfer of an old writer.
// Sealed locators keep orphan bytes readable for later explicit adoption/reclaim.
func (c *catalog) priorAttemptTerminal(g *generationEntry, operation string) error {
	record := g.record
	dir := filepath.Join(c.root, "builds", digest([]byte(record.Request.Operation)))
	var failure buildFailure
	_, err := readJSON(filepath.Join(dir, "failure.json"), &failure)
	if err == nil {
		if failure.Format != catalogFormat || failure.Operation != record.Request.Operation || failure.InputDigest != record.InputDigest {
			err = errors.New("invalid durable failure record")
		}
		return wrapPriorAttemptError(record, operation, err)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return wrapPriorAttemptError(record, operation, err)
	}
	var stopped buildStop
	_, err = readJSON(filepath.Join(dir, "stopped.json"), &stopped)
	if err == nil {
		if stopped != (buildStop{Format: catalogFormat, Operation: record.Request.Operation, InputDigest: record.InputDigest}) {
			err = errors.New("invalid durable stopped record")
		}
		return wrapPriorAttemptError(record, operation, err)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return wrapPriorAttemptError(record, operation, err)
	}
	var sealed sealedReference
	_, err = readJSON(filepath.Join(dir, "sealed.json"), &sealed)
	if errors.Is(err, os.ErrNotExist) {
		failure := buildFailure{Format: catalogFormat, Operation: record.Request.Operation, InputDigest: record.InputDigest}
		if err := writeSyncedJSON(filepath.Join(dir, "failure.json"), failure); err != nil {
			return fail(ioFailure, operation, record.Request.Inputs.Version, err)
		}
		return nil
	}
	if err == nil && (sealed.Generation != record.Generation || sealed.Version != record.Request.Inputs.Version || sealed.InputDigest != record.InputDigest || !validDigest(sealed.Seal)) {
		err = errors.New("invalid durable sealed record")
	}
	if err != nil {
		return wrapPriorAttemptError(record, operation, err)
	}
	return nil
}

func wrapPriorAttemptError(record attemptRecord, operation string, err error) error {
	if err == nil {
		return nil
	}
	return fail(corruptPayload, operation, record.Request.Inputs.Version, err)
}
