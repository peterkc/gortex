package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"os"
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
	raw, err := json.Marshal(marker)
	if err != nil {
		return err
	}
	err = c.writeMetadata(context.Background(), []catalogPebbleChange{{Key: "a/stopped/" + digest([]byte(marker.Operation)), Value: raw}})
	if err == nil {
		b.releaseBaseline()
	}
	return err
}

// Only a prior-incarnation attempt reaches this path under exclusive ownership.
// Unsealed private work is failed durably before allocating its replacement.
// A terminal marker grants fresh work, never transfer of an old writer.
// Sealed locators keep orphan bytes readable for later explicit adoption/reclaim.
type priorAttemptStatus uint8

const (
	priorAttemptUnsealed priorAttemptStatus = iota
	priorAttemptEnded
	priorAttemptSealed
)

// Reads exactly the evidence used by restart admission. Collection uses the
// same classification but never writes a marker or grants a replacement writer.
func (c *catalog) readPriorAttemptStatus(record attemptRecord) (priorAttemptStatus, error) {
	operationDigest := digest([]byte(record.Request.Operation))
	var failure buildFailure
	_, err := c.readMetadata("failure", operationDigest, &failure)
	if err == nil {
		if failure.Format != catalogFormat || failure.Operation != record.Request.Operation || failure.InputDigest != record.InputDigest {
			return priorAttemptEnded, errors.New("invalid durable failure record")
		}
		return priorAttemptEnded, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return priorAttemptEnded, err
	}
	var stopped buildStop
	_, err = c.readMetadata("stopped", operationDigest, &stopped)
	if err == nil {
		if stopped != (buildStop{Format: catalogFormat, Operation: record.Request.Operation, InputDigest: record.InputDigest}) {
			return priorAttemptEnded, errors.New("invalid durable stopped record")
		}
		return priorAttemptEnded, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return priorAttemptEnded, err
	}
	var sealed sealedReference
	_, err = c.readMetadata("sealed", operationDigest, &sealed)
	if errors.Is(err, os.ErrNotExist) {
		return priorAttemptUnsealed, nil
	}
	if err == nil && (sealed.Generation != record.Generation || sealed.Version != record.Request.Inputs.Version || sealed.InputDigest != record.InputDigest || !validDigest(sealed.Seal)) {
		err = errors.New("invalid durable sealed record")
	}
	return priorAttemptSealed, err
}
func (c *catalog) priorAttemptTerminal(g *generationEntry, operation string) error {
	record := g.record
	status, err := c.readPriorAttemptStatus(record)
	if err != nil {
		return wrapPriorAttemptError(record, operation, err)
	}
	if status == priorAttemptUnsealed {
		failure := buildFailure{Format: catalogFormat, Operation: record.Request.Operation, InputDigest: record.InputDigest}
		raw, err := json.Marshal(failure)
		if err != nil {
			return err
		}
		if err := c.writeMetadata(context.Background(), []catalogPebbleChange{{Key: "a/failure/" + digest([]byte(record.Request.Operation)), Value: raw}}); err != nil {
			return fail(ioFailure, operation, record.Request.Inputs.Version, err)
		}
	}
	return nil
}

func wrapPriorAttemptError(record attemptRecord, operation string, err error) error {
	if err == nil {
		return nil
	}
	return fail(corruptPayload, operation, record.Request.Inputs.Version, err)
}
