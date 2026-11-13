package store_pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

func catalogEpochToken(epoch uint64) string {
	if epoch == 0 {
		return ""
	}
	return fmt.Sprintf("%064x", epoch)
}
func catalogTokenEpoch(token string) (uint64, bool) {
	if token == "" {
		return 0, true
	}
	epoch, err := strconv.ParseUint(token, 16, 64)
	return epoch, err == nil && epoch != 0 && catalogEpochToken(epoch) == token
}
func (c *catalog) nativeGenesis() (*catalogPebbleState, error) {
	// A missing database is never permission to replace retained storage.
	for _, name := range []string{"primary", "current", "OWNER"} {
		if _, err := os.Lstat(filepath.Join(c.root, name)); err == nil {
			return nil, fail(corruptPayload, "open native catalog", versionRef{}, errors.New("native catalog is missing; retained storage requires explicit rebuild"))
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	for _, name := range []string{"objects", "builds"} {
		retained, err := os.ReadDir(filepath.Join(c.root, name))
		if err != nil {
			return nil, err
		}
		if len(retained) != 0 {
			return nil, fail(corruptPayload, "open native catalog", versionRef{}, errors.New("native catalog is missing; retained inventory requires explicit rebuild"))
		}
	}
	rows, err := catalogPebbleManifestRows(emptyManifest())
	if err != nil {
		return nil, err
	}
	return &catalogPebbleState{Rows: rows}, nil
}
func (c *catalog) openNativeCatalog() error {
	dir := filepath.Join(c.root, "catalog")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	fresh := true
	for _, entry := range entries {
		if entry.Name() != "LOCK" {
			fresh = false
			break
		}
	}
	var seed *catalogPebbleState
	if fresh {
		seed, err = c.nativeGenesis()
		if err != nil {
			return err
		}
	}
	opts := catalogPebbleOptions{FS: c.opts.metadataFS, Model: &c.manifest, Fault: c.point, InitializeEmpty: c.nativeGenesis}
	opts.Compare = func(before, after catalogPebbleState) bool {
		old, err := catalogPebbleManifestFromRows(before)
		if err != nil {
			return false
		}
		current, err := catalogPebbleManifestFromRows(after)
		if err != nil {
			return false
		}
		return c.onlyAddedAttachments(old, current)
	}
	opts.Validate = func(state catalogPebbleState) error {
		m, err := catalogPebbleManifestFromRows(state)
		if err != nil {
			return err
		}
		if m.Epoch == 0 {
			raw, err := json.Marshal(m)
			if err != nil {
				return err
			}
			empty, _ := json.Marshal(emptyManifest())
			if !bytes.Equal(raw, empty) {
				return fail(corruptPayload, "open native catalog", versionRef{}, errors.New("nonempty initial catalog"))
			}
			return nil
		}
		for _, reference := range m.Attachments {
			if err = validateAttachmentHeader(reference); err != nil {
				return err
			}
		}
		if err = validateManifest(m); err != nil {
			return err
		}
		out, err := catalogPebbleReadOutcome(state.Rows, state.Result, state.Epoch)
		if err != nil {
			return err
		}
		var witness operationWitness
		if err = json.Unmarshal(out.Value, &witness); err != nil {
			return err
		}
		selected, ok := m.Operations[witness.Operation]
		a, err := json.Marshal(selected)
		if err != nil {
			return err
		}
		b, err := json.Marshal(witness)
		if err != nil {
			return err
		}
		if !ok || !bytes.Equal(a, b) || witness.Epoch != state.Epoch || witness.Predecessor != m.Predecessor || state.Selected && m.Predecessor != catalogEpochToken(state.Previous) {
			return fail(corruptPayload, "open native catalog", versionRef{}, errors.New("native result does not select the logical catalog"))
		}
		return c.validateRecoverySelection(m)
	}
	opts.Recover = c.nativeRecoveryChanges
	c.native, err = openCatalogPebbleAdapter(dir, opts, seed)
	if err != nil {
		return err
	}
	return c.installNativeSelection()
}
func (c *catalog) installNativeSelection() error {
	n := c.native
	pointer := currentPointer{Format: catalogFormat, Active: catalogEpochToken(n.header.Epoch), Previous: catalogEpochToken(n.header.Previous)}
	if n.header.Epoch != 0 {
		out, err := catalogPebbleReadOutcome(n.rows, n.header.Result, n.header.Epoch)
		if err != nil {
			return err
		}
		if err = json.Unmarshal(out.Value, &pointer.Witness); err != nil {
			return err
		}
		selected, ok := c.manifest.Operations[pointer.Witness.Operation]
		a, err := json.Marshal(selected)
		if err != nil {
			return err
		}
		b, err := json.Marshal(pointer.Witness)
		if err != nil {
			return err
		}
		if !ok || !bytes.Equal(a, b) || pointer.Witness.Epoch != n.header.Epoch || c.manifest.Predecessor != pointer.Previous {
			return fail(corruptPayload, "recover native catalog", versionRef{}, errors.New("native result does not select the logical catalog"))
		}
	}
	pointer.Checksum = pointerChecksum(pointer)
	c.pointer, c.uncertain = pointer, false
	c.installContractHistory()
	c.installGenerationRecords()
	return nil
}
func (c *catalog) nativeRecoveryChanges(state catalogPebbleState, epoch, suspect uint64) ([]catalogPebbleChange, []byte, error) {
	m, err := catalogPebbleManifestFromRows(state)
	if err != nil {
		return nil, nil, err
	}
	m.pending = &catalogChangeSet{keys: map[string]bool{}, proofs: map[string][]byte{}}
	m.Epoch, m.Predecessor = epoch, ""
	token, err := randomToken()
	if err != nil {
		return nil, nil, err
	}
	versions := map[string]versionRef{}
	for key, ref := range m.Versions {
		versions[key] = ref.Version
	}
	for key, w := range m.Operations {
		if w.CatalogTransition {
			delete(m.Operations, key)
			m.changed("witness/" + key)
		}
	}
	witness := operationWitness{CatalogTransition: true, Operation: "catalog:recovery:" + token, InputDigest: catalogEpochToken(state.Epoch), PublicationDigest: catalogEpochToken(state.Epoch), Epoch: epoch, Versions: versions, RecoveredFrom: catalogEpochToken(suspect)}
	retainOperationWitness(&m, witness)
	m.changed("catalog/scalars")
	if err = validateManifest(m); err != nil {
		return nil, nil, err
	}
	changes, err := catalogCandidateRows(m)
	if err != nil {
		return nil, nil, err
	}
	raw, err := json.Marshal(witness)
	return changes, raw, err
}
func (c *catalog) readMetadata(kind, id string, out any) ([]byte, error) {
	key := "a/" + kind
	if id != "" {
		key += "/" + id
	}
	raw, err := c.native.auxiliary(key)
	if err != nil {
		return nil, err
	}
	return raw, decodeCatalogMetadata(raw, out)
}
func decodeCatalogMetadata(raw []byte, out any) error {
	if len(raw) > maxCatalogBytes {
		return fail(resourceCap, "native catalog metadata", versionRef{}, errors.New("catalog object exceeds 64 MiB"))
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errors.New("native metadata has trailing data")
	}
	return nil
}
func (c *catalog) writeMetadata(ctx context.Context, changes []catalogPebbleChange) error {
	return c.native.commitAuxiliary(ctx, changes)
}
