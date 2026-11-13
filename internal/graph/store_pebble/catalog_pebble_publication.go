package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"

	"github.com/zzet/gortex/internal/storage"
)

// Capture is the start of this live publication, not retained global history.
// The caller holds the catalog exclusion through capture/request construction.
func (c *catalog) captureGuard(records map[string]recordGuard) (catalogGuard, error) {
	p, err := c.native.begin()
	if err != nil {
		return catalogGuard{}, err
	}
	return catalogGuard{Owner: p.token.Owner, Manifest: catalogEpochToken(p.token.Epoch), Records: records, live: p}, nil
}
func (p *catalogPebblePublication) baseline() (catalogManifest, error) {
	c := p.owner
	c.mu.Lock()
	defer c.mu.Unlock()
	if p.ended != nil {
		return catalogManifest{}, p.ended
	}
	header, rows, before, err := catalogPebbleReadState(p.snapshot)
	if err != nil {
		return catalogManifest{}, err
	}
	c.counts.Scans++
	c.counts.Reads += len(rows) + len(before) + 1
	return catalogPebbleManifestFromRows(catalogPebbleState{Epoch: header.Epoch, Previous: header.Previous, Result: header.Result, Rows: rows})
}
func (c *catalog) publicationAuthority(guard catalogGuard) (*catalogPebblePublication, error) {
	epoch, ok := catalogTokenEpoch(guard.Manifest)
	if !ok || guard.Owner != c.native.owner {
		return nil, fail(staleGuard, "publish", versionRef{}, storage.ErrCatalogStaleGuard)
	}
	if p := guard.live; p != nil {
		c.native.mu.Lock()
		defer c.native.mu.Unlock()
		if p.owner != c.native || p.token.Owner != guard.Owner || p.token.Epoch != epoch || p.ended != nil || p.snapshot == nil {
			return nil, fail(staleGuard, "publish", versionRef{}, storage.ErrCatalogStaleGuard)
		}
		return p, nil
	}
	if guard.Manifest != c.pointer.Active {
		return nil, fail(staleGuard, "publish", versionRef{}, storage.ErrCatalogStaleGuard)
	}
	return c.native.begin()
}
func (b *buildAttempt) releaseBaseline() {
	if p := b.baseline.Swap(nil); p != nil {
		p.release()
	}
}
func releaseUnusedGuard(guard catalogGuard) {
	p := guard.live
	if p == nil {
		return
	}
	c := p.owner
	c.mu.Lock()
	defer c.mu.Unlock()
	if !p.assigned {
		p.finish(fail(staleOwner, "unused publication released", versionRef{}, storage.ErrCatalogStaleGuard))
	}
}
func (c *catalogPebbleAdapter) encodeCandidate(m catalogManifest) ([]catalogPebbleChange, []catalogPebbleChange, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if m.pending == nil {
		return nil, nil, storage.ErrCatalogInvalidValue
	}
	m.changed("catalog/scalars")
	changes, err := catalogCandidateRows(m)
	if err != nil {
		return nil, nil, err
	}
	for _, change := range changes {
		if !change.Delete {
			c.counts.Encodes++
		}
	}
	keys := make([]string, 0, len(m.pending.proofs))
	for key := range m.pending.proofs {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	auxiliary := make([]catalogPebbleChange, 0, len(keys))
	for _, key := range keys {
		auxiliary = append(auxiliary, catalogPebbleChange{Key: "a/proof/" + key, Value: m.pending.proofs[key]})
	}
	return changes, auxiliary, nil
}

// Every domain guard is already checked under the catalog writer exclusion.
// The fresh native request commits that exact current-to-candidate transition.
func (c *catalog) commitNativeManifest(ctx context.Context, m catalogManifest, w operationWitness, v versionRef) error {
	if m.Epoch != c.manifest.Epoch+1 {
		return fail(invalidInput, "publish", v, errors.New("invalid next catalog epoch"))
	}
	changes, auxiliary, err := c.native.encodeCandidate(m)
	if err != nil {
		return err
	}
	result, err := json.Marshal(w)
	if err != nil {
		return err
	}
	p, err := c.native.begin()
	if err != nil {
		return err
	}
	_, err = p.publish(ctx, catalogPebbleRequest{Operation: "selection/" + strconv.FormatUint(m.Epoch, 10) + "/" + w.Operation, InputDigest: w.InputDigest, Changes: changes, Auxiliary: auxiliary, Result: result})
	if err != nil {
		return err
	}
	for _, header := range m.pending.verifiedProofs {
		c.rememberAttachmentProof(header)
	}
	m.pending = nil
	c.manifest = m
	return c.installNativeSelection()
}
