package store_pebble

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

var (
	_ graph.ContractAttachmentReader     = (*store)(nil)
	_ graph.ContractAttachmentWorkReader = (*store)(nil)
)

func contractAttachmentKey(key graph.ContractAttachmentKey) string {
	raw, _ := json.Marshal(key)
	return string(raw)
}
func contractStateKey(state graph.ContractInputState) graph.ContractAttachmentKey {
	return graph.ContractAttachmentKey{RepoPrefix: state.RepoPrefix, CheckoutID: state.CheckoutID, InputVersion: state.InputVersion, InputFingerprint: state.InputFingerprint}
}
func attachmentKeyOf(a graph.ContractAttachment) graph.ContractAttachmentKey {
	return graph.ContractAttachmentKey{RepoPrefix: a.RepoPrefix, CheckoutID: a.CheckoutID, InputVersion: a.InputVersion, InputFingerprint: a.InputFingerprint}
}
func contractLogicalKey(state graph.ContractInputState) string {
	raw, _ := json.Marshal([3]string{state.RepoPrefix, state.InputVersion, state.InputFingerprint})
	return string(raw)
}
func contractSourceKey(w graph.ContractInputWitness) string {
	raw, _ := json.Marshal(struct {
		Generation                        int64
		Repo, Actor, Version, Fingerprint string
	}{w.GenerationID, w.State.RepoPrefix, w.State.CheckoutID, w.State.InputVersion, w.State.InputFingerprint})
	return string(raw)
}
func contractProofIdentity(witnesses []graph.ContractInputWitness) map[string]bool {
	out := map[string]bool{}
	effective := graph.EffectiveContractInputSlots(witnesses)
	for _, w := range witnesses {
		raw, _ := json.Marshal([3]string{w.State.RepoPrefix, "", ""})
		out[string(raw)] = true
		if effective[graph.ContractWitnessSlot(w)] {
			out[contractLogicalKey(w.State)] = true
		}
	}
	return out
}
func (c *catalog) installContractHistory() {
	history := c.manifest.PublishedInputs
	c.identity.publishedInputs.Store(&history)
	c.proofMu.Lock()
	defer c.proofMu.Unlock()
	retained := make(map[string]contractAttachmentRecord, len(c.manifest.Attachments))
	for _, reference := range c.manifest.Attachments {
		if header, ok := c.verifiedProofs[reference.ProofDigest]; ok {
			retained[reference.ProofDigest] = header
		}
	}
	c.verifiedProofs = retained
}

func addContractIndexes(m *catalogManifest, record contractAttachmentRecord) {
	for _, key := range record.InputKeys {
		m.PublishedInputs[key] = true
		m.changed("input/" + key)
	}
	for _, key := range record.SourceKeys {
		m.PublishedSources[key] = true
		m.changed("source/" + key)
	}
}
func summarizeAttachment(record contractAttachmentRecord) contractAttachmentRecord {
	inputs, sources, generations := map[string]bool{}, map[string]bool{}, map[int64]bool{}
	a := record.Attachment
	inputs[contractLogicalKey(graph.ContractInputState{RepoPrefix: a.RepoPrefix, InputVersion: a.InputVersion, InputFingerprint: a.InputFingerprint})] = true
	effective := graph.EffectiveContractInputSlots(record.Witnesses)
	for _, w := range record.Witnesses {
		if w.GenerationID > 0 {
			generations[w.GenerationID] = true
		}
		if effective[graph.ContractWitnessSlot(w)] {
			inputs[contractLogicalKey(w.State)], sources[contractSourceKey(w)] = true, true
		}
	}
	record.InputKeys, record.SourceKeys, record.SourceGenerations = []string{}, []string{}, []int64{}
	for key := range inputs {
		record.InputKeys = append(record.InputKeys, key)
	}
	for key := range sources {
		record.SourceKeys = append(record.SourceKeys, key)
	}
	for id := range generations {
		record.SourceGenerations = append(record.SourceGenerations, id)
	}
	slices.Sort(record.InputKeys)
	slices.Sort(record.SourceKeys)
	slices.Sort(record.SourceGenerations)
	return record
}
func validateContractAttachments(m catalogManifest) error {
	indexes := emptyManifest()
	for key, record := range m.Attachments {
		a := record.Attachment
		if key != contractAttachmentKey(attachmentKeyOf(a)) || a.PayloadGeneration <= 0 || !validDigest(record.ProofDigest) || record.PublishedAt < 0 || record.Epoch == 0 || record.Epoch > m.Epoch || m.SealedGenerations[a.PayloadGeneration].Generation != a.PayloadGeneration {
			return invalid("invalid contract attachment reference")
		}
		if err := validateAttachmentHeader(record); err != nil {
			return err
		}
		for _, id := range record.SourceGenerations {
			if id <= 0 || m.SealedGenerations[id].Generation != id {
				return invalid("attachment source has no retained generation")
			}
		}
		addContractIndexes(&indexes, record)
	}
	if !maps.Equal(indexes.PublishedInputs, m.PublishedInputs) || !maps.Equal(indexes.PublishedSources, m.PublishedSources) {
		return invalid("contract publication index mismatch")
	}
	return nil
}
func validateAttachmentProof(record contractAttachmentRecord) error {
	a := record.Attachment
	if err := validateContractWitnessShape(record.Witnesses); err != nil {
		return err
	}
	logical, err := graph.ComposeContractInputState(a.RepoPrefix, a.CheckoutID, record.Witnesses)
	if err != nil || !logical.Accepted || logical.InputVersion != a.InputVersion || logical.InputFingerprint != a.InputFingerprint {
		return graph.ErrContractInputVector
	}
	if err := validateAttachmentWork(logical, record.Witnesses, a, record.Work); err != nil {
		return err
	}
	summary := summarizeAttachment(record)
	if !slices.Equal(record.InputKeys, summary.InputKeys) || !slices.Equal(record.SourceKeys, summary.SourceKeys) || !slices.Equal(record.SourceGenerations, summary.SourceGenerations) {
		return invalid("attachment proof index summary mismatch")
	}
	return nil
}
func validateAttachmentWork(expected graph.ContractInputState, witnesses []graph.ContractInputWitness, attachment graph.ContractAttachment, work []graph.ContractWork) error {
	if err := validateContractWork(work); err != nil {
		return err
	}
	tokens := make([]string, 0, len(work))
	for _, row := range work {
		actor := false
		for _, witness := range witnesses {
			if witness.Found && witness.State.RepoPrefix == expected.RepoPrefix && witness.State.CheckoutID == row.CheckoutID {
				actor = true
				break
			}
		}
		if row.RepoPrefix != expected.RepoPrefix || row.State != graph.ContractWorkPending || !actor {
			return fmt.Errorf("%w: attachment work namespace/state", storage.ErrCatalogInvalidValue)
		}
		tokens = append(tokens, row.Token)
	}
	slices.Sort(tokens)
	declared := slices.Clone(attachment.CompletedTokens)
	slices.Sort(declared)
	if !slices.Equal(tokens, declared) {
		return fmt.Errorf("%w: attachment acknowledgment batch", storage.ErrCatalogInvalidValue)
	}
	return nil
}
func (s *store) contractAttachmentRecord(ctx context.Context, key graph.ContractAttachmentKey) (contractAttachmentRecord, bool, error) {
	if err := contextError(ctx, "read contract attachment", versionRef{}); err != nil {
		return contractAttachmentRecord{}, false, err
	}
	if s.IsNilGenerationHandle() || s.catalog == nil || key.InputVersion == "" || key.InputFingerprint == "" {
		return contractAttachmentRecord{}, false, storage.ErrCatalogInvalidValue
	}
	c := s.catalog
	c.mu.Lock()
	if err := c.check("read contract attachment"); err != nil {
		c.mu.Unlock()
		return contractAttachmentRecord{}, false, err
	}
	record, found := c.manifest.Attachments[contractAttachmentKey(key)]
	retired := found && c.manifest.SealedGenerations[record.Attachment.PayloadGeneration].Generation == 0
	c.mu.Unlock()
	if retired {
		return contractAttachmentRecord{}, false, graph.ErrContractPredecessorRetired
	}
	if !found {
		return contractAttachmentRecord{}, false, nil
	}
	record, err := c.loadAttachmentProof(record)
	return record, err == nil, err
}
func (s *store) GetContractAttachmentContext(ctx context.Context, key graph.ContractAttachmentKey) (*graph.ContractAttachment, error) {
	record, found, err := s.contractAttachmentRecord(ctx, key)
	if err != nil || !found {
		return nil, err
	}
	a := record.Attachment
	a.CompletedTokens = nil
	if len(record.Attachment.CompletedTokens) != 0 {
		a.CompletedTokens = slices.Clone(record.Attachment.CompletedTokens)
	}
	return &a, nil
}
func (s *store) ContractAttachmentProofContext(ctx context.Context, key graph.ContractAttachmentKey) (*graph.ContractAttachment, []graph.ContractInputWitness, error) {
	record, found, err := s.contractAttachmentRecord(ctx, key)
	if err != nil || !found {
		return nil, nil, err
	}
	a := record.Attachment
	a.CompletedTokens = nil // the proof header carries identity, not acknowledgments
	witnesses, err := graph.CanonicalContractWitnesses(record.Witnesses)
	if err != nil {
		return nil, nil, err
	}
	return &a, witnesses, nil
}
func (s *store) ContractInputIdentityPublishedContext(ctx context.Context, w graph.ContractInputWitness) (bool, error) {
	if err := contextError(ctx, "published contract input", versionRef{}); err != nil {
		return false, err
	}
	if !w.Found || w.State.InputVersion == "" || w.State.InputFingerprint == "" {
		return false, graph.ErrContractInputVector
	}
	if s.IsNilGenerationHandle() || s.catalog == nil {
		return false, storage.ErrCatalogInvalidValue
	}
	c := s.catalog
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check("published contract input"); err != nil {
		return false, err
	}
	return c.manifest.PublishedSources[contractSourceKey(w)], nil
}
func (s *store) ContractWorkForAttachmentScopeContext(ctx context.Context, key graph.ContractAttachmentKey, repo, actor string) ([]graph.ContractWork, error) {
	if repo != key.RepoPrefix {
		return nil, storage.ErrCatalogInvalidValue
	}
	rows, err := s.ContractWorkForScopeContext(ctx, repo, actor)
	if err != nil {
		return nil, err
	}
	record, found, err := s.contractAttachmentRecord(ctx, key)
	if err != nil {
		return nil, err
	}
	if !found {
		return rows, nil
	}
	acks := make(map[string]graph.ContractWork, len(record.Work))
	for _, row := range record.Work {
		acks[row.Token] = row
	}
	for i, row := range rows {
		if row.State != graph.ContractWorkPending {
			continue
		}
		ack, ok := acks[row.Token]
		if !ok {
			continue
		}
		equal, err := contractValuesEqual(row, ack)
		if err != nil {
			return nil, err
		}
		if equal {
			rows[i].State = graph.ContractWorkComplete
		}
	}
	return rows, nil
}

// Publish validates the entire cohort before sealing any reservation. Sealed
// losing work may remain orphaned after a later refusal; no route or proof is
// installed until the single manifest pointer commits all targets together.
func (s *store) PublishContractAttachmentsWithInputsContext(ctx context.Context, targets []storage.ContractAttachmentPublishTarget, publishedAt int64) ([]storage.ContractAttachmentPublication, error) {
	if err := contextError(ctx, "publish contract attachments", versionRef{}); err != nil {
		return nil, err
	}
	if s.IsNilGenerationHandle() || s.catalog == nil || publishedAt < 0 {
		return nil, storage.ErrCatalogInvalidValue
	}
	stores := make([]*store, len(targets))
	reservations := map[int64]bool{}
	keys := map[string]bool{}
	for i, target := range targets {
		native, ok := target.Store.(*store)
		if !ok || native.IsNilGenerationHandle() || !s.SharesSymbolSearchCore(native) {
			return nil, fmt.Errorf("%w: attachment stores differ", storage.ErrCatalogInvalidValue)
		}
		key := contractAttachmentKey(attachmentKeyOf(target.Attachment))
		if reservations[target.Attachment.PayloadGeneration] || keys[key] {
			return nil, fmt.Errorf("%w: shared attachment reservation or key", storage.ErrCatalogInvalidValue)
		}
		reservations[target.Attachment.PayloadGeneration], keys[key] = true, true
		stores[i] = native
	}
	c := s.catalog
	c.mu.Lock()
	preload := cloneManifest(c.manifest)
	c.mu.Unlock()
	proofs := make(map[string]contractAttachmentRecord)
	for key := range keys {
		if reference, ok := preload.Attachments[key]; ok {
			record, err := c.loadAttachmentProof(reference)
			if err != nil {
				return nil, err
			}
			proofs[key] = record
		}
	}
	s.identity.writeMu.Lock()
	locked := true
	defer func() {
		if locked {
			s.identity.writeMu.Unlock()
		}
	}()
	c.mu.Lock()
	if err := c.check("publish contract attachments"); err != nil {
		c.mu.Unlock()
		return nil, err
	}
	manifest := cloneManifest(c.manifest)
	predecessor := c.pointer.Active
	c.mu.Unlock()
	results := make([]storage.ContractAttachmentPublication, len(targets))
	builds := make([]*baseBuild, len(targets))
	for i, target := range targets {
		native := stores[i]
		a := target.Attachment
		if a.PayloadGeneration <= 0 || a.PayloadGeneration == native.ViewGeneration() || attachmentKeyOf(a) != contractStateKey(target.Expected) {
			return nil, storage.ErrCatalogInvalidValue
		}
		if source := native.contractSource; source != nil && (source.expected != target.Expected || !slices.Equal(source.witnesses, target.Witnesses)) {
			return nil, storage.ErrCatalogStaleGuard
		}
		if err := native.validateContractSelection(ctx, target.Expected, target.Witnesses); err != nil {
			return nil, err
		}
		if err := native.validateProjectionWitness(ctx, target.ProjectionWitness, target.Witnesses); err != nil {
			return nil, err
		}
		if err := validateAttachmentWork(target.Expected, target.Witnesses, a, target.Work); err != nil {
			return nil, err
		}
		c.mu.Lock()
		entry := c.generations[a.PayloadGeneration]
		reservationExists := entry != nil && (entry.attempt != nil || manifest.SealedGenerations[a.PayloadGeneration].Generation != 0)
		c.mu.Unlock()
		if !reservationExists {
			return nil, storage.ErrCatalogNotFound
		}
		if reference, ok := manifest.Attachments[contractAttachmentKey(attachmentKeyOf(a))]; ok {
			existing, loaded := proofs[contractAttachmentKey(attachmentKeyOf(a))]
			if !loaded || !reflect.DeepEqual(reference, attachmentReference(existing)) {
				return nil, storage.ErrCatalogStaleGuard
			}
			if !maps.Equal(contractProofIdentity(existing.Witnesses), contractProofIdentity(target.Witnesses)) {
				return nil, storage.ErrCatalogStaleGuard
			}
			if !equalContractWorkBatch(existing.Work, target.Work) {
				return nil, storage.ErrCatalogStaleGuard
			}
			results[i].PayloadGeneration = existing.Attachment.PayloadGeneration
			if a.PayloadGeneration != results[i].PayloadGeneration {
				results[i].UnusedPayloadGeneration = a.PayloadGeneration
			}
			continue
		}
		if err := native.validateCapturedWork(ctx, target.Expected.RepoPrefix, target.Witnesses, target.Work); err != nil {
			return nil, err
		}
		c.mu.Lock()
		entry = c.generations[a.PayloadGeneration]
		if entry == nil || entry.attempt == nil {
			c.mu.Unlock()
			return nil, storage.ErrCatalogNotFound
		}
		b := entry.attempt
		if err := c.checkClaim(b); err != nil {
			c.mu.Unlock()
			return nil, err
		}
		if b.state.Load() != building && b.state.Load() != sealed {
			c.mu.Unlock()
			return nil, storage.ErrPayloadGenerationIncomplete
		}
		if manifest.SealedGenerations[a.PayloadGeneration].Generation != 0 {
			c.mu.Unlock()
			return nil, storage.ErrPayloadGenerationSealed
		}
		c.mu.Unlock()
		if err := b.payload.validateContractWitnesses(ctx, b.record.Request.Inputs.ContractWitnesses); err != nil {
			return nil, err
		}
		if err := b.payload.readContext(ctx, func(r baseRows) error { return b.payload.validateEffectiveProducers(r, []string{"graph.contracts"}) }); err != nil {
			return nil, err
		}
		builds[i] = &baseBuild{Version: b.record.Request.Inputs.Version, Operation: b.record.Request.Operation, Store: b.payload, attempt: b}
	}
	// Bulk seal construction does not hold the shared writer gate. The exact
	// sources, projections and debt are rechecked at the final effect boundary.
	s.identity.writeMu.Unlock()
	locked = false
	changed := false
	for i, b := range builds {
		if b == nil {
			continue
		}
		candidate := b.attempt.result
		if candidate == nil {
			var err error
			candidate, err = c.Seal(ctx, b)
			if err != nil {
				return nil, err
			}
		}
		manifest.SealedGenerations[candidate.reference.Generation] = candidate.reference
		manifest.changedGeneration(candidate.reference.Generation)
		a := targets[i].Attachment
		a.CompletedTokens = slices.Clone(a.CompletedTokens)
		slices.Sort(a.CompletedTokens)
		// The durable object detaches scopes and every caller-owned proof slice.
		record, proofBody, err := c.prepareAttachmentProof(contractAttachmentRecord{Epoch: manifest.Epoch + 1, Attachment: a, Witnesses: targets[i].Witnesses, Work: targets[i].Work, PublishedAt: publishedAt})
		if err != nil {
			return nil, err
		}
		if proofBody != nil {
			manifest.pending.proofs[record.ProofDigest] = proofBody
		}
		if manifest.pending.verifiedProofs == nil {
			manifest.pending.verifiedProofs = make(map[string]contractAttachmentRecord)
		}
		manifest.pending.verifiedProofs[record.ProofDigest] = attachmentReference(record)
		manifest.Attachments[contractAttachmentKey(attachmentKeyOf(a))] = attachmentReference(record)
		manifest.changed("attachment/" + contractAttachmentKey(attachmentKeyOf(a)))
		addContractIndexes(&manifest, record)
		results[i].PayloadGeneration = a.PayloadGeneration
		changed = true
	}
	if !changed {
		return results, nil
	}
	s.identity.writeMu.Lock()
	locked = true
	for i, target := range targets {
		if err := stores[i].validateContractSelection(ctx, target.Expected, target.Witnesses); err != nil {
			return nil, err
		}
		if err := stores[i].validateProjectionWitness(ctx, target.ProjectionWitness, target.Witnesses); err != nil {
			return nil, err
		}
		if builds[i] != nil {
			if err := stores[i].validateCapturedWork(ctx, target.Expected.RepoPrefix, target.Witnesses, target.Work); err != nil {
				return nil, err
			}
			if err := builds[i].attempt.payload.validateContractWitnesses(ctx, builds[i].attempt.record.Request.Inputs.ContractWitnesses); err != nil {
				return nil, err
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.check("publish contract attachments"); err != nil {
		return nil, err
	}
	if c.pointer.Active != predecessor {
		return nil, storage.ErrCatalogStaleGuard
	}
	for _, b := range builds {
		if b != nil {
			if err := c.checkClaim(b.attempt); err != nil {
				return nil, err
			}
			if err := b.attempt.payload.readContext(ctx, func(r baseRows) error {
				return b.attempt.payload.validateEffectiveProducers(r, []string{"graph.contracts"})
			}); err != nil {
				return nil, err
			}
			if err := c.checkInputs(b.attempt.record.Request.Inputs); err != nil {
				return nil, err
			}
		}
	}
	manifest.GenerationHighWater = c.generationHighWater
	manifest.Epoch++
	manifest.Predecessor = predecessor
	rawTargets, _ := json.Marshal(attachmentReferences(manifest.Attachments))
	operation := "contract-attachments-" + digest(rawTargets)
	versions := map[string]versionRef{}
	for key, reference := range manifest.Versions {
		versions[key] = reference.Version
	}
	witness := operationWitness{AdapterPublication: true, Operation: operation, InputDigest: digest(rawTargets), PublicationDigest: digest(rawTargets), PublishedAt: publishedAt, Epoch: manifest.Epoch, Versions: versions, Predecessor: predecessor}
	retainOperationWitness(&manifest, witness)
	if err := validateManifest(manifest); err != nil {
		return nil, err
	}
	if err := c.commitManifest(ctx, manifest, witness, versionRef{}); err != nil {
		return nil, err
	}
	return results, nil
}
func equalContractWorkBatch(a, b []graph.ContractWork) bool {
	if len(a) != len(b) {
		return false
	}
	byToken := make(map[string]graph.ContractWork, len(a))
	for _, row := range a {
		byToken[row.Token] = row
	}
	for _, row := range b {
		old, ok := byToken[row.Token]
		if !ok {
			return false
		}
		equal, err := contractValuesEqual(old, row)
		if err != nil || !equal {
			return false
		}
	}
	return true
}
func (s *store) validateCapturedWork(ctx context.Context, repo string, witnesses []graph.ContractInputWitness, work []graph.ContractWork) error {
	// Full-base selected work shadows primary debt. Only an explicit own-repo
	// primary witness admits primary work, never a companion's inheritance.
	chain := []int64{s.ViewGeneration()}
	for _, w := range witnesses {
		if w.GenerationID == 0 && w.Found && w.State.RepoPrefix == repo && s.ViewGeneration() != 0 {
			chain = append(chain, 0)
			break
		}
	}
	for _, row := range work {
		found := false
		for _, id := range chain {
			handle, err := s.contractReadyGeneration(id)
			if err != nil {
				return err
			}
			var actual graph.ContractWork
			err = handle.readContext(ctx, func(r baseRows) error {
				var e error
				actual, found, e = sidecarValue[graph.ContractWork](r, sidecarKey(contractWorkNS, row.Token))
				return e
			})
			if err != nil {
				return err
			}
			if !found {
				continue
			}
			equal, err := contractValuesEqual(actual, row)
			if err != nil {
				return err
			}
			if !equal {
				return storage.ErrCatalogStaleGuard
			}
			break
		}
		if !found {
			return storage.ErrCatalogStaleGuard
		}
	}
	return nil
}
