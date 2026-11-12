package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

// Creation time describes the first reservation, not which payload a named
// layer builds. An unnamed layer is never eligible for coalescing.
func payloadRequestIdentity(req storage.PayloadGenerationRequest) (string, error) {
	if req.OwnerKind == "" || req.GenerationKind == "" || req.BaseGenerationID < 0 {
		return "", storage.ErrCatalogInvalidValue
	}
	for _, value := range []string{req.OwnerKind, req.GraphID, req.LayerID, req.CheckoutID, req.GenerationKind, req.LowerViewFingerprint, req.TreeOID, req.ProvenanceCommitOID, req.ConfigHash, req.ExtractorVersions, req.ResolverVersion, req.DependencyRevision} {
		if !utf8.ValidString(value) {
			return "", storage.ErrCatalogInvalidValue
		}
	}
	if req.BaseGenerationID > 0 {
		return "", fail(unsupported, "begin payload generation", versionRef{}, &notBuiltError{Capability: "delta"})
	}
	req.CreatedAt = 0
	raw, _ := json.Marshal(req) // the request contains only strings and integers
	return digest(raw), nil
}

// The caller's opaque fingerprints stay opaque. The captured: encoding keeps
// an explicitly empty field distinct from every supplied value. No dependency
// version, source bytes, producer completion or dedicated-build authority is
// inferred from these request fields.
func payloadBaseRequest(req storage.PayloadGenerationRequest, identity, operation string, expected catalogGuard) baseBuildRequest {
	return baseBuildRequest{Operation: operation, Expected: expected, Inputs: baseInputs{
		Version:        versionRef{Repository: "graph:" + req.GraphID, View: "layer:" + req.LayerID, Version: operation},
		SourceManifest: "captured:" + req.TreeOID, Fingerprints: map[string]string{"payload_request": identity},
		LowerViewFingerprint: "none", Dependencies: map[string]versionRef{},
		ConfigRecipe: "captured:" + req.ConfigHash, ExtractorRecipes: map[string]string{"captured": "captured:" + req.ExtractorVersions},
		ResolverRecipe: "captured:" + req.ResolverVersion, SourceProvenance: "captured:" + req.ProvenanceCommitOID,
		RequiredCapabilities: []string{"graph"}, MasksFingerprint: "none", PayloadRequest: &req,
	}}
}

func (s *store) BeginPayloadGenerationStore(ctx context.Context, req storage.PayloadGenerationRequest) (int64, graph.Store, error) {
	id, handle, _, err := s.BeginPayloadGenerationStoreWithStatus(ctx, req)
	return id, handle, err
}

func (s *store) BeginPayloadGenerationStoreWithStatus(ctx context.Context, req storage.PayloadGenerationRequest) (int64, graph.Store, bool, error) {
	if err := contextError(ctx, "begin payload generation", versionRef{}); err != nil {
		return 0, nil, false, err
	}
	if s.IsNilGenerationHandle() || s.catalog == nil {
		return 0, nil, false, storage.ErrCatalogInvalidValue
	}
	identity, err := payloadRequestIdentity(req)
	if err != nil {
		return 0, nil, false, err
	}
	c := s.catalog
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := contextError(ctx, "begin payload generation", versionRef{}); err != nil {
		return 0, nil, false, err
	}
	if err := c.check("begin payload generation"); err != nil {
		return 0, nil, false, err
	}
	if req.LayerID != "" {
		if g := c.payloadBuilds[identity]; g != nil {
			if _, ready := c.manifest.SealedGenerations[g.identity.id]; !ready {
				if g.attempt == nil {
					var failure buildFailure
					_, err := readJSON(filepath.Join(c.root, "builds", digest([]byte(g.record.Request.Operation)), "failure.json"), &failure)
					if errors.Is(err, os.ErrNotExist) {
						return 0, nil, false, fail(staleOwner, "begin payload generation", g.record.Request.Inputs.Version, errors.New("prior incarnation owns this attempt; explicit recovery/adoption is required"))
					}
					if err != nil {
						return 0, nil, false, fail(corruptPayload, "begin payload generation", g.record.Request.Inputs.Version, err)
					}
					if failure.Format != catalogFormat || failure.Operation != g.record.Request.Operation || failure.InputDigest != g.record.InputDigest {
						return 0, nil, false, fail(corruptPayload, "begin payload generation", g.record.Request.Inputs.Version, errors.New("invalid durable failure record"))
					}
				} else if g.attempt.state.Load() == building || c.flights[g.identity.id] != nil {
					if err := c.checkClaim(g.attempt); err != nil {
						return 0, nil, false, err
					}
					return g.identity.id, &store{baseCore: g.attempt.payload.baseCore, borrowed: true}, true, nil
				}
			}
		}
	}
	token, err := randomToken()
	if err != nil {
		return 0, nil, false, fail(ioFailure, "begin payload generation", versionRef{}, err)
	}
	request := payloadBaseRequest(req, identity, "payload:"+token, catalogGuard{Manifest: c.pointer.Active, Records: map[string]recordGuard{}})
	captured, fingerprint, err := captureBuildRequest(request)
	if err != nil {
		return 0, nil, false, err
	}
	build, err := c.beginCaptured(captured, fingerprint)
	if err != nil {
		return 0, nil, false, err
	}
	id := build.attempt.record.Generation
	if req.LayerID != "" {
		if c.payloadBuilds == nil {
			c.payloadBuilds = make(map[string]*generationEntry)
		}
		c.payloadBuilds[identity] = c.generations[id]
	}
	return id, &store{baseCore: build.attempt.payload.baseCore, borrowed: true}, false, nil
}

// loadPayloadRequest reconstructs only identity, never a prior writer claim.
// It runs during the existing attempt-record pass, without another file scan.
func (c *catalog) loadPayloadRequest(g *generationEntry) error {
	req := g.record.Request.Inputs.PayloadRequest
	if req == nil {
		return nil
	}
	identity, err := payloadRequestIdentity(*req)
	if err != nil {
		return err
	}
	expected := payloadBaseRequest(*req, identity, g.record.Request.Operation, g.record.Request.Expected)
	_, fingerprint, err := captureBuildRequest(expected)
	if err != nil {
		return err
	}
	if fingerprint != g.record.InputDigest {
		return fail(corruptPayload, "load payload request", g.record.Request.Inputs.Version, errors.New("payload request identity disagrees with native attempt"))
	}
	if req.LayerID == "" {
		return nil
	}
	if c.payloadBuilds == nil {
		c.payloadBuilds = make(map[string]*generationEntry)
	}
	// Match the in-process index: only the newest attempt owns this identity's
	// restart decision. Begin skips it when published; an older failed sibling
	// cannot hide a newer abandoned writer or strand a later ready result.
	if old := c.payloadBuilds[identity]; old == nil || old.identity.id < g.identity.id {
		c.payloadBuilds[identity] = g
	}
	return nil
}
