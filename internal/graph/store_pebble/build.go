package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"unicode/utf8"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

// Full-base input identity is separate from physical slots and paths. Empty
// selections are explicit maps; "none" fingerprints represent absent lower/masks.
type baseInputs struct {
	Version              versionRef            `json:"version"`
	SourceManifest       string                `json:"source_manifest"`
	Fingerprints         map[string]string     `json:"fingerprints"`
	LowerViewFingerprint string                `json:"lower_view_fingerprint"`
	Dependencies         map[string]versionRef `json:"dependencies"`
	ConfigRecipe         string                `json:"config_recipe"`
	ExtractorRecipes     map[string]string     `json:"extractor_recipes"`
	ResolverRecipe       string                `json:"resolver_recipe"`
	SourceProvenance     string                `json:"source_provenance"`
	RequiredCapabilities []string              `json:"required_capabilities"`
	RequiredProducers    []string              `json:"required_producers,omitempty"`
	MasksFingerprint     string                `json:"masks_fingerprint"`

	ContractInputs []graph.ContractInputState `json:"contract_inputs"`

	ContractWitnesses []graph.ContractInputWitness `json:"contract_witnesses"`

	PayloadRequest *storage.PayloadGenerationRequest `json:"payload_request,omitempty"`
}
type baseBuildRequest struct {
	Operation string       `json:"operation"`
	Inputs    baseInputs   `json:"inputs"`
	Expected  catalogGuard `json:"expected"`
}
type attemptRecord struct {
	Generation  int64            `json:"generation"`
	Format      int              `json:"format"`
	Request     baseBuildRequest `json:"request"`
	InputDigest string           `json:"input_digest"`
	Incarnation string           `json:"incarnation"`
	OwnerToken  string           `json:"owner_token"`
}

const (
	building uint32 = iota
	sealing
	sealed
	failed
)

type buildFailure struct {
	Format      int    `json:"format"`
	Operation   string `json:"operation"`
	InputDigest string `json:"input_digest"`
}

type buildClaim struct{ incarnation, token string }
type buildAttempt struct {
	baseline atomic.Pointer[catalogPebblePublication]
	claim    atomic.Pointer[buildClaim]
	record   attemptRecord
	payload  *store
	state    atomic.Uint32
	result   *sealedBase
}

// Store is the neutral graph write handle. Its actual write boundary checks the
// private attempt and owner, including calls retained after Seal or Close.
type baseBuild struct {
	Version   versionRef
	Operation string
	Store     graph.Store
	Completed *operationWitness
	attempt   *buildAttempt
}
type sealedBase struct {
	reference sealedReference
	owner     *catalog
	attempt   *buildAttempt
}

func captureBuildRequest(req baseBuildRequest) (baseBuildRequest, string, error) {
	i := req.Inputs
	if i.PayloadRequest != nil {
		request := *i.PayloadRequest
		i.PayloadRequest = &request
	}
	if !validBuildRequestText(req) {
		return req, "", fail(invalidInput, "build", i.Version, storage.ErrCatalogInvalidValue)
	}
	if req.Operation == "" || !i.Version.valid() || i.SourceManifest == "" || len(i.Fingerprints) == 0 || i.LowerViewFingerprint == "" || i.Dependencies == nil || i.ConfigRecipe == "" || len(i.ExtractorRecipes) == 0 || i.ResolverRecipe == "" || i.SourceProvenance == "" || len(i.RequiredCapabilities) == 0 || i.MasksFingerprint == "" || req.Expected.Records == nil {
		return req, "", fail(invalidInput, "build", i.Version, storage.ErrCatalogInvalidValue)
	}
	if i.LowerViewFingerprint != "none" || i.MasksFingerprint != "none" {
		return req, "", fail(unsupported, "build", i.Version, &notBuiltError{Capability: "delta"})
	}
	for _, values := range []map[string]string{i.Fingerprints, i.ExtractorRecipes} {
		for key, value := range values {
			if key == "" || value == "" {
				return req, "", fail(invalidInput, "build", i.Version, storage.ErrCatalogInvalidValue)
			}
		}
	}
	for key, version := range i.Dependencies {
		if key == "" || !version.valid() {
			return req, "", fail(invalidInput, "build", i.Version, storage.ErrCatalogInvalidValue)
		}
	}
	if req.Expected.Manifest != "" && !validDigest(req.Expected.Manifest) {
		return req, "", fail(invalidInput, "build", i.Version, storage.ErrCatalogInvalidValue)
	}
	for key, guard := range req.Expected.Records {
		if key == "" || guard.Revision == 0 && guard.Fingerprint != "" || guard.Revision != 0 && guard.Fingerprint == "" {
			return req, "", fail(invalidInput, "build", i.Version, storage.ErrCatalogInvalidValue)
		}
	}
	i.Fingerprints, i.Dependencies, i.ExtractorRecipes = maps.Clone(i.Fingerprints), maps.Clone(i.Dependencies), maps.Clone(i.ExtractorRecipes)
	i.RequiredCapabilities = slices.Clone(i.RequiredCapabilities)
	i.RequiredProducers = slices.Clone(i.RequiredProducers)
	i.ContractWitnesses = slices.Clone(i.ContractWitnesses)
	if len(i.ContractWitnesses) > 0 {
		if err := validateContractWitnessShape(i.ContractWitnesses); err != nil {
			return req, "", err
		}
	}
	i.ContractInputs = slices.Clone(i.ContractInputs)
	slices.SortFunc(i.ContractInputs, compareContractInputs)
	for index, state := range i.ContractInputs {
		if err := validateContractInput(state); err != nil || !state.Accepted || index > 0 && compareContractInputs(i.ContractInputs[index-1], state) == 0 {
			return req, "", fail(invalidInput, "build", i.Version, storage.ErrCatalogInvalidValue)
		}
	}
	slices.Sort(i.RequiredProducers)
	for index, producer := range i.RequiredProducers {
		if producer == "" || index > 0 && i.RequiredProducers[index-1] == producer {
			return req, "", fail(invalidInput, "build", i.Version, storage.ErrGenerationMaskInvalidValue)
		}
	}
	slices.Sort(i.RequiredCapabilities)
	for index, capability := range i.RequiredCapabilities {
		if capability != "graph" {
			return req, "", fail(unsupported, "build", i.Version, &notBuiltError{Capability: capability})
		}
		if index > 0 && i.RequiredCapabilities[index-1] == capability {
			return req, "", fail(invalidInput, "build", i.Version, errors.New("duplicate required capability"))
		}
	}
	req.Inputs, req.Expected.Records = i, maps.Clone(req.Expected.Records)
	raw, err := json.Marshal(req)
	if err != nil {
		return req, "", fail(invalidInput, "build", i.Version, err)
	}
	return req, digest(raw), nil
}
func (c *catalog) Begin(ctx context.Context, request baseBuildRequest) (*baseBuild, error) {
	if err := contextError(ctx, "build", request.Inputs.Version); err != nil {
		releaseUnusedGuard(request.Expected)
		return nil, err
	}
	req, fingerprint, err := captureBuildRequest(request)
	if err != nil {
		releaseUnusedGuard(request.Expected)
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.beginCaptured(req, fingerprint)
}

// Caller holds c.mu across coalescing and allocation.
func (c *catalog) beginCaptured(req baseBuildRequest, fingerprint string) (*baseBuild, error) {
	defer releaseUnusedGuard(req.Expected)
	var err error
	if err = c.check("build"); err != nil {
		return nil, err
	}
	if witness, ok := c.manifest.Operations[req.Operation]; ok {
		if witness.InputDigest != fingerprint {
			return nil, fail(invalidInput, "build", req.Inputs.Version, errors.New("operation ID has different inputs"))
		}
		return &baseBuild{Version: req.Inputs.Version, Operation: req.Operation, Completed: cloneWitness(witness)}, nil
	}
	if existing := c.builds[req.Operation]; existing != nil {
		if c.manifest.SealedGenerations[existing.record.Generation].Generation != 0 {
			return nil, storage.ErrCatalogNotFound
		}
		if existing.record.InputDigest != fingerprint {
			return nil, fail(invalidInput, "build", req.Inputs.Version, errors.New("operation ID has different inputs"))
		}
		if existing.state.Load() == failed {
			return nil, fail(corruptPayload, "build", req.Inputs.Version, storage.ErrPayloadGenerationIncomplete)
		}
		return &baseBuild{Version: req.Inputs.Version, Operation: req.Operation, Store: existing.payload, attempt: existing}, nil
	}
	dir := filepath.Join(c.root, "builds", digest([]byte(req.Operation)))
	var previous attemptRecord
	_, err = c.readMetadata("attempt", digest([]byte(req.Operation)), &previous)
	if err == nil {
		if c.manifest.SealedGenerations[previous.Generation].Generation != 0 {
			return nil, storage.ErrCatalogNotFound
		}
		if previous.Format != catalogFormat {
			return nil, fail(unsupported, "build", req.Inputs.Version, errors.New("unsupported attempt format"))
		}
		if previous.Request.Operation != req.Operation || previous.InputDigest != fingerprint {
			return nil, fail(invalidInput, "build", req.Inputs.Version, errors.New("operation ID has different inputs"))
		}
		var failure buildFailure
		if _, failureErr := c.readMetadata("failure", digest([]byte(req.Operation)), &failure); failureErr == nil {
			if failure.Format != catalogFormat || failure.Operation != req.Operation || failure.InputDigest != fingerprint {
				return nil, fail(corruptPayload, "build", req.Inputs.Version, errors.New("invalid durable failure record"))
			}
			return nil, fail(corruptPayload, "build", req.Inputs.Version, storage.ErrPayloadGenerationIncomplete)
		} else if !errors.Is(failureErr, os.ErrNotExist) {
			return nil, fail(corruptPayload, "build", req.Inputs.Version, failureErr)
		}
		// Abandoned sealed attempts require explicit Adopt, never writer transfer.
		return nil, fail(staleOwner, "build", req.Inputs.Version, errors.New("prior incarnation owns this attempt; explicit recovery/adoption is required"))
	}
	if !errors.Is(err, os.ErrNotExist) {
		if incompleteAttempt(err) {
			return nil, fail(corruptPayload, "build", req.Inputs.Version, errIncompleteAttempt)
		}
		return nil, fail(corruptPayload, "build", req.Inputs.Version, err)
	}
	baseline, err := c.publicationAuthority(req.Expected)
	if err != nil {
		return nil, err
	}
	assigned := false
	defer func() {
		if !assigned && baseline != req.Expected.live {
			baseline.release()
		}
	}()
	token, err := randomToken()
	if err != nil {
		return nil, fail(ioFailure, "build", req.Inputs.Version, err)
	}
	if c.generationHighWater == math.MaxInt64 {
		return nil, fail(resourceCap, "allocate generation", versionRef{}, errors.New("numeric generation space exhausted"))
	}
	next := c.generationHighWater + 1
	record := attemptRecord{Generation: next, Format: catalogFormat, Request: req, InputDigest: fingerprint, Incarnation: c.incarnation, OwnerToken: token}
	raw, _ := json.Marshal(record) // capture already encoded the request; the record adds only scalars
	if len(raw) > maxCatalogBytes {
		return nil, fail(resourceCap, "build", req.Inputs.Version, errors.New("catalog object exceeds 64 MiB"))
	}
	reservation, _ := json.Marshal(next)
	if err = c.writeMetadata(context.Background(), []catalogPebbleChange{{Key: "a/attempt/" + digest([]byte(req.Operation)), Value: raw}, {Key: "a/reservation", Value: reservation}}); err != nil {
		return nil, fail(ioFailure, "build", req.Inputs.Version, err)
	}
	c.generationHighWater = next
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, fail(ioFailure, "build", req.Inputs.Version, err)
	}
	payload, err := openBase(filepath.Join(dir, "private"))
	if err != nil {
		return nil, fail(ioFailure, "build", req.Inputs.Version, err)
	}
	payload.writeOptions = pebble.NoSync
	payload.fullBase = true
	attempt := &buildAttempt{record: record, payload: payload}
	baseline.owner.mu.Lock()
	baseline.assigned = true
	baseline.owner.mu.Unlock()
	attempt.baseline.Store(baseline)
	assigned = true
	attempt.claim.Store(&buildClaim{incarnation: c.incarnation, token: token})
	payload.admit = func() error { return c.checkWriter(attempt) }
	payload.failWrite = func(error) error {
		if attempt.state.Load() != building {
			return nil
		}
		return c.recordBuildFailure(attempt)
	}
	c.bindGeneration(payload, next)
	c.generations[next].attempt = attempt
	c.generations[next].record = record
	c.builds[req.Operation] = attempt
	return &baseBuild{Version: req.Inputs.Version, Operation: req.Operation, Store: payload, attempt: attempt}, nil
}
func (c *catalog) checkWriter(b *buildAttempt) error {
	v := b.record.Request.Inputs.Version
	if err := c.checkClaim(b); err != nil {
		return err
	}
	if b.state.Load() != building {
		return fail(staleOwner, "write", v, storage.ErrPayloadGenerationSealed)
	}
	return c.checkGenerationLabel(b)
}
func (c *catalog) checkClaim(b *buildAttempt) error {
	claim := b.claim.Load()
	if !c.alive.Load() || claim == nil || claim.incarnation != c.incarnation || claim.token != b.record.OwnerToken || claim.token == "" {
		return fail(staleOwner, "claim", b.record.Request.Inputs.Version, errors.New("stale build owner"))
	}
	return nil
}
func cloneWitness(w operationWitness) *operationWitness {
	w.Versions = maps.Clone(w.Versions)
	return &w
}
func (c *catalog) checkGuard(expected catalogGuard) error {
	if expected.Owner != c.native.owner || expected.Manifest != c.pointer.Active {
		return fail(staleGuard, "publish", versionRef{}, storage.ErrCatalogStaleGuard)
	}
	for key, guard := range expected.Records {
		record := c.manifest.Records[key]
		if record.Revision != guard.Revision || record.Fingerprint != guard.Fingerprint {
			return fail(staleGuard, "publish", versionRef{}, storage.ErrCatalogStaleGuard)
		}
	}
	return nil
}
func (c *catalog) checkInputs(inputs baseInputs) error {
	for _, dependency := range inputs.Dependencies {
		if c.manifest.Versions[dependency.key()].Version != dependency {
			return fail(staleGuard, "publish", inputs.Version, storage.ErrPayloadInputChanged)
		}
	}
	return nil
}

// recordBuildFailure runs only while this owner still holds the store lock.
func (c *catalog) recordBuildFailure(b *buildAttempt) error {
	if err := c.checkClaim(b); err != nil {
		return err
	}
	req := b.record.Request
	failure := buildFailure{Format: catalogFormat, Operation: req.Operation, InputDigest: b.record.InputDigest}
	id := digest([]byte(req.Operation))
	var previous buildFailure
	if _, err := c.readMetadata("failure", id, &previous); err == nil {
		if previous != failure {
			return fail(corruptPayload, "build failure", req.Inputs.Version, errors.New("invalid durable failure record"))
		}
		b.releaseBaseline()
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	raw, err := json.Marshal(failure)
	if err != nil {
		return err
	}
	if err = c.writeMetadata(context.Background(), []catalogPebbleChange{{Key: "a/failure/" + id, Value: raw}}); err != nil {
		return err
	}
	b.releaseBaseline()
	return nil
}

func validBuildRequestText(req baseBuildRequest) bool {
	i := req.Inputs
	if i.PayloadRequest != nil {
		if _, err := payloadRequestIdentity(*i.PayloadRequest); err != nil {
			return false
		}
	}
	texts := []string{req.Operation, i.Version.Repository, i.Version.View, i.Version.Version, i.SourceManifest, i.LowerViewFingerprint, i.ConfigRecipe, i.ResolverRecipe, i.SourceProvenance, i.MasksFingerprint, req.Expected.Manifest, req.Expected.Owner}
	texts = append(texts, i.RequiredCapabilities...)
	texts = append(texts, i.RequiredProducers...)
	for _, values := range []map[string]string{i.Fingerprints, i.ExtractorRecipes} {
		for key, value := range values {
			texts = append(texts, key, value)
		}
	}
	for key, v := range i.Dependencies {
		texts = append(texts, key, v.Repository, v.View, v.Version)
	}
	for key, guard := range req.Expected.Records {
		texts = append(texts, key, guard.Fingerprint)
	}
	states := slices.Clone(i.ContractInputs)
	for _, w := range i.ContractWitnesses {
		states = append(states, w.State)
	}
	for _, s := range states {
		texts = append(texts, s.RepoPrefix, s.CheckoutID, s.InputVersion, s.InputFingerprint, s.PreviousInputVersion, s.PreviousInputFingerprint)
	}
	for _, text := range texts {
		if !utf8.ValidString(text) {
			return false
		}
	}
	return true
}
