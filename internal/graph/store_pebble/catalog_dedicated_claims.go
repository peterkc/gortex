package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/storage"
)

func nativeClaimMatches(a, b storage.DedicatedBaseBuildClaim) bool {
	return a.Desire == b.Desire && a.AttemptToken == b.AttemptToken && a.GenerationID == b.GenerationID &&
		a.BaseGenerationID == b.BaseGenerationID && a.ExpectedActiveGenerationID == b.ExpectedActiveGenerationID && a.LayerID == b.LayerID && a.LowerViewFingerprint == b.LowerViewFingerprint
}
func nativePublicationClaim(p storage.DedicatedBasePublication) storage.DedicatedBaseBuildClaim {
	out := p.Claim
	out.Status = p.AttemptState
	out.AlreadyAdopted = p.AttemptState == "adopted"
	if out.AlreadyAdopted {
		out.Status = "ready"
	}
	return out
}
func nativeCurrentPublication(m catalogManifest, d storage.DedicatedBaseDesire) (storage.DedicatedGraph, storage.DedicatedBasePublication, error) {
	g, err := nativeDedicatedOwner(m, d.Authority.GraphID, d.Authority.Owner)
	if err != nil {
		return g, storage.DedicatedBasePublication{}, err
	}
	p, found, err := nativeCatalogRead[storage.DedicatedBasePublication](m, nativeCatalogKey("publication", g.GraphID))
	if err != nil {
		return g, p, err
	}
	if !found || p.Desire != d || d.Epoch <= 0 || g.RepoPrefix != d.Authority.RepoPrefix || g.FamilyID != d.Authority.FamilyID {
		return g, p, nativeCatalogStale("claim desire changed")
	}
	return g, p, nil
}
func (c *catalog) validateNativeClaimCandidate(m catalogManifest, claim storage.DedicatedBaseBuildClaim, allowBuilding bool) (storage.ViewGeneration, error) {
	g, err := nativeDedicatedCandidate(m, claim.Desire, claim.GenerationID, allowBuilding)
	if err != nil {
		return g, err
	}
	if g.BaseGenerationID != claim.BaseGenerationID || g.LayerID != claim.LayerID || g.LowerViewFingerprint != claim.LowerViewFingerprint {
		return g, dedicatedCandidate("physical claim identity mismatch")
	}
	if err := c.validateDedicatedPhysical(m, g); err != nil {
		return g, err
	}
	return g, nil
}

func (c *catalog) ClaimDedicatedBaseBuild(ctx context.Context, req storage.ClaimDedicatedBaseBuildRequest) (storage.DedicatedBaseBuildClaim, error) {
	if err := nativeCatalogIDs(req.AttemptToken); err != nil {
		return storage.DedicatedBaseBuildClaim{}, err
	}
	if err := nativeCatalogText(req.LayerID, req.LowerViewFingerprint, req.ProvenanceCommitOID); err != nil {
		return storage.DedicatedBaseBuildClaim{}, err
	}
	if req.ExistingGenerationID < 0 || req.ExpectedActiveGenerationID < 0 || req.BaseGenerationID < 0 {
		return storage.DedicatedBaseBuildClaim{}, nativeCatalogInvalid("negative claim generation")
	}
	var out storage.DedicatedBaseBuildClaim
	err := c.changeRecords(ctx, "claim dedicated build", func(m *catalogManifest) error {
		graph, p, err := nativeCurrentPublication(*m, req.Desire)
		if err != nil {
			return err
		}
		if req.ExistingGenerationID > 0 && (p.Claim.GenerationID != req.ExistingGenerationID || p.Claim.AttemptToken != req.AttemptToken || (p.AttemptState != "building" && p.AttemptState != "ready" && p.AttemptState != "adopted")) {
			return nativeCatalogStale("existing claim changed or is no longer live")
		}
		if p.AttemptState == "adopted" {
			if graph.ActiveGenerationID != p.Claim.GenerationID {
				return nativeCatalogStale("adopted active pointer changed")
			}
			if _, err := c.validateNativeClaimCandidate(*m, p.Claim, false); err != nil {
				return err
			}
			out = nativePublicationClaim(p)
			return nil
		}
		if graph.ActiveGenerationID != req.ExpectedActiveGenerationID {
			return nativeCatalogStale("claim active pointer changed")
		}
		if p.AttemptState == "building" || p.AttemptState == "ready" {
			if p.Claim.ExpectedActiveGenerationID != graph.ActiveGenerationID {
				return nativeCatalogStale("existing claim active pointer changed")
			}
			entry := c.generations[p.Claim.GenerationID]
			physicalFailed, err := c.dedicatedAttemptEnded(entry)
			if err != nil {
				return err
			}
			if physicalFailed && req.ExistingGenerationID == 0 && p.AttemptState == "building" {
				// Validate the original association before replacing a failed physical writer.
				if _, err := c.validateNativeClaimCandidate(*m, p.Claim, true); err != nil {
					return err
				}
				old, _, err := nativeCatalogRead[storage.ViewGeneration](*m, nativeGenerationKey(p.Claim.GenerationID))
				if err != nil {
					return err
				}
				old.State = storage.ViewGenerationFailed
				if err := nativeCatalogPut(m, nativeGenerationKey(old.GenerationID), old); err != nil {
					return err
				}
				p.AttemptState = "failed"
			} else {
				if _, err := c.validateNativeClaimCandidate(*m, p.Claim, p.AttemptState == "building"); err != nil {
					return err
				}
				_, ready := m.SealedGenerations[p.Claim.GenerationID]
				if !ready && (entry == nil || entry.attempt == nil) {
					return fail(staleOwner, "claim dedicated build", versionRef{}, errors.New("prior incarnation owns this attempt; explicit recovery/adoption is required"))
				}
				if physicalFailed {
					return dedicatedCandidate("claimed physical build failed")
				}
				out = nativePublicationClaim(p)
				if ready {
					out.Status = "ready"
				}
				return nil
			}
		}
		if req.ExistingGenerationID > 0 {
			return nativeCatalogStale("existing claim cannot be validated")
		}
		if p.Claim.AttemptToken != "" && req.AttemptToken == p.Claim.AttemptToken {
			return nativeCatalogStale("retired attempt token reused")
		}
		out = storage.DedicatedBaseBuildClaim{Desire: req.Desire, AttemptToken: req.AttemptToken, ExpectedActiveGenerationID: graph.ActiveGenerationID}
		var candidates []int64
		for key := range m.Records {
			if !strings.HasPrefix(key, nativeCatalogPrefix+"generation/") {
				continue
			}
			g, _, err := nativeCatalogRead[storage.ViewGeneration](*m, key)
			if err != nil {
				return err
			}
			if g.GenerationID > req.Desire.Authority.GenerationFloor && g.OwnerKind == "dedicated_graph" && g.GenerationKind == "dedicated" && g.GraphID == graph.GraphID && g.CheckoutID == req.Desire.Authority.Owner.CheckoutID && g.TreeOID == req.Desire.Identity.TreeOID && g.ConfigHash == req.Desire.Identity.ConfigHash && g.ExtractorVersions == req.Desire.Identity.ExtractorVersions && g.ResolverVersion == req.Desire.Identity.ResolverVersion && g.DependencyRevision == req.Desire.Identity.DependencyRevision && (g.State == storage.ViewGenerationReady || g.State == storage.ViewGenerationSuperseded) {
				candidates = append(candidates, g.GenerationID)
			}
		}
		slices.SortFunc(candidates, func(a, b int64) int {
			if a > b {
				return -1
			}
			if a < b {
				return 1
			}
			return 0
		})
		for _, id := range candidates[:min(len(candidates), 16)] {
			g, err := nativeDedicatedCandidate(*m, req.Desire, id, false)
			if errors.Is(err, storage.ErrDedicatedBaseCandidate) {
				continue
			}
			if err != nil {
				return err
			}
			if err := c.validateDedicatedPhysical(*m, g); err != nil {
				return err
			}
			out.GenerationID, out.BaseGenerationID, out.LayerID, out.LowerViewFingerprint, out.Status = g.GenerationID, g.BaseGenerationID, g.LayerID, g.LowerViewFingerprint, "ready"
			return nativeCatalogPut(m, nativeCatalogKey("publication", graph.GraphID), storage.DedicatedBasePublication{Desire: req.Desire, Claim: out, AttemptState: "ready"})
		}
		if req.BaseGenerationID > 0 {
			return notBuiltFeature("delta", "claim dedicated build")
		}
		r := storage.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GraphID: graph.GraphID, CheckoutID: req.Desire.Authority.Owner.CheckoutID, GenerationKind: "dedicated", LayerID: req.LayerID, LowerViewFingerprint: req.LowerViewFingerprint, TreeOID: req.Desire.Identity.TreeOID, ProvenanceCommitOID: req.ProvenanceCommitOID, ConfigHash: req.Desire.Identity.ConfigHash, ExtractorVersions: req.Desire.Identity.ExtractorVersions, ResolverVersion: req.Desire.Identity.ResolverVersion, DependencyRevision: req.Desire.Identity.DependencyRevision, CreatedAt: req.CreatedAt}
		identity, err := payloadRequestIdentity(r)
		if err != nil {
			return err
		}
		// Operation identity binds the claim, not its clock or catalog predecessor.
		raw, _ := json.Marshal(struct {
			Desire storage.DedicatedBaseDesire
			Token  string
		}{req.Desire, req.AttemptToken})
		operation := "dedicated:" + digest(raw)
		if prior := c.builds[operation]; prior != nil {
			original := prior.record.Request.Inputs.PayloadRequest
			if original != nil {
				r.CreatedAt = original.CreatedAt
			}
		}
		request, fingerprint, err := captureBuildRequest(payloadBaseRequest(r, identity, operation, catalogGuard{Records: map[string]recordGuard{}}))
		if err != nil {
			return err
		}
		build, err := c.beginCaptured(request, fingerprint)
		if err != nil {
			return err
		}
		out.GenerationID, out.LayerID, out.LowerViewFingerprint, out.Status = build.attempt.record.Generation, r.LayerID, r.LowerViewFingerprint, "building"
		m.GenerationHighWater = c.generationHighWater
		if err := nativeCatalogPut(m, nativeGenerationKey(out.GenerationID), generationFromRequest(out.GenerationID, r)); err != nil {
			return err
		}
		if err := nativeCatalogPut(m, nativeCatalogKey("publication", graph.GraphID), storage.DedicatedBasePublication{Desire: req.Desire, Claim: out, AttemptState: "building"}); err != nil {
			return err
		}
		out.Status = "allocated"
		return nil
	})
	if err != nil {
		return storage.DedicatedBaseBuildClaim{}, err
	}
	return out, nil
}

func (c *catalog) FailDedicatedBaseBuild(ctx context.Context, req storage.FailDedicatedBaseBuildRequest) error {
	if err := nativeCatalogText(req.Error); err != nil {
		return err
	}
	return c.changeRecords(ctx, "fail dedicated build", func(m *catalogManifest) error {
		_, p, err := nativeCurrentPublication(*m, req.Claim.Desire)
		if err != nil {
			return err
		}
		if !nativeClaimMatches(p.Claim, req.Claim) || p.AttemptState == "adopted" {
			return nativeCatalogStale("failed attempt changed or adopted")
		}
		if p.AttemptState == "failed" {
			return nil
		}
		p.AttemptState, p.Claim.Status, p.Error = "failed", "failed", req.Error
		if len(p.Error) > 1024 {
			p.Error = p.Error[:1024]
			for !utf8.ValidString(p.Error) {
				p.Error = p.Error[:len(p.Error)-1]
			}
		}
		return nativeCatalogPut(m, nativeCatalogKey("publication", p.Desire.Authority.GraphID), p)
	})
}

type dedicatedAdoptionObservers struct {
	mu        sync.Mutex
	next      uint64
	callbacks map[uint64]func(storage.DedicatedBaseAdoptionEvent)
}

func (c *catalog) ObserveDedicatedBaseAdoptions(fn func(storage.DedicatedBaseAdoptionEvent)) func() {
	if c == nil || fn == nil {
		return func() {}
	}
	r := &c.adoptions
	r.mu.Lock()
	r.next++
	id := r.next
	if r.callbacks == nil {
		r.callbacks = map[uint64]func(storage.DedicatedBaseAdoptionEvent){}
	}
	r.callbacks[id] = fn
	r.mu.Unlock()
	var once sync.Once
	return func() { once.Do(func() { r.mu.Lock(); delete(r.callbacks, id); r.mu.Unlock() }) }
}
func (c *catalog) announceDedicatedAdoption(event storage.DedicatedBaseAdoptionEvent) {
	r := &c.adoptions
	r.mu.Lock()
	callbacks := make([]func(storage.DedicatedBaseAdoptionEvent), 0, len(r.callbacks))
	for _, fn := range r.callbacks {
		callbacks = append(callbacks, fn)
	}
	r.mu.Unlock()
	for _, fn := range callbacks {
		fn(event)
	}
}
func (c *catalog) AdoptDedicatedBaseGeneration(ctx context.Context, req storage.AdoptDedicatedBaseGenerationRequest) (storage.DedicatedBaseAdoption, error) {
	claim := req.Claim
	if err := contextError(ctx, "adopt dedicated generation", versionRef{}); err != nil {
		return storage.DedicatedBaseAdoption{}, err
	}
	c.mu.Lock()
	if err := c.check("adopt dedicated generation"); err != nil {
		c.mu.Unlock()
		return storage.DedicatedBaseAdoption{}, err
	}
	reference, ready := c.manifest.SealedGenerations[claim.GenerationID]
	c.mu.Unlock()
	if !ready {
		return storage.DedicatedBaseAdoption{}, dedicatedCandidate("generation has no durable publication")
	}
	if err := c.validateSeal(reference); err != nil {
		return storage.DedicatedBaseAdoption{}, err
	}
	var out storage.DedicatedBaseAdoption
	err := c.changeRecords(ctx, "adopt dedicated generation", func(m *catalogManifest) error {
		graph, p, err := nativeCurrentPublication(*m, claim.Desire)
		if err != nil {
			return err
		}
		if !nativeClaimMatches(p.Claim, claim) || (p.AttemptState != "building" && p.AttemptState != "ready" && p.AttemptState != "adopted") {
			return nativeCatalogStale("adoption attempt changed")
		}
		g, err := c.validateNativeClaimCandidate(*m, claim, false)
		if err != nil {
			return err
		}
		if m.SealedGenerations[claim.GenerationID] != reference {
			return nativeCatalogStale("adoption seal changed")
		}
		out = storage.DedicatedBaseAdoption{GenerationID: g.GenerationID, PreviousGenerationID: graph.ActiveGenerationID}
		if p.AttemptState == "adopted" {
			if graph.ActiveGenerationID != g.GenerationID {
				return nativeCatalogStale("adopted active pointer changed")
			}
			out.AlreadyAdopted = true
			return nil
		}
		if graph.ActiveGenerationID != claim.ExpectedActiveGenerationID {
			return nativeCatalogStale("adoption active pointer changed")
		}
		if graph.ActiveGenerationID > claim.Desire.Authority.GenerationFloor && graph.ActiveGenerationID != g.GenerationID {
			old, found, err := nativeCatalogRead[storage.ViewGeneration](*m, nativeGenerationKey(graph.ActiveGenerationID))
			if err != nil {
				return err
			}
			if found && old.OwnerKind == "dedicated_graph" && old.GenerationKind == "dedicated" && old.GraphID == graph.GraphID && old.CheckoutID == claim.Desire.Authority.Owner.CheckoutID && old.State == storage.ViewGenerationReady {
				old.State = storage.ViewGenerationSuperseded
				if err := nativeCatalogPut(m, nativeGenerationKey(old.GenerationID), old); err != nil {
					return err
				}
				out.PreviousSuperseded = true
			}
		}
		if g.State == storage.ViewGenerationSuperseded {
			g.State = storage.ViewGenerationReady
			if err := nativeCatalogPut(m, nativeGenerationKey(g.GenerationID), g); err != nil {
				return err
			}
			out.AdoptedRestored = true
		}
		graph.ActiveGenerationID = g.GenerationID
		p.AttemptState, p.Claim.Status, p.Claim.AlreadyAdopted, p.Error = "adopted", "ready", true, ""
		if err := nativeCatalogPut(m, nativeCatalogKey("graph", graph.GraphID), graph); err != nil {
			return err
		}
		if err := nativeCatalogPut(m, nativeCatalogKey("publication", graph.GraphID), p); err != nil {
			return err
		}
		checkout, _, err := nativeCatalogRead[storage.Checkout](*m, nativeCatalogKey("checkout", graph.OwnerCheckoutID))
		if err != nil {
			return err
		}
		out.TreeOID, out.CommitOID = g.TreeOID, g.ProvenanceCommitOID
		if checkout.LastSeen <= g.CreatedAt {
			checkout.HeadTree = g.TreeOID
			if g.ProvenanceCommitOID != "" {
				checkout.HeadCommit = g.ProvenanceCommitOID
			}
			checkout.LastSeen = max(checkout.LastSeen, g.CreatedAt)
			if err := nativeCatalogPut(m, nativeCatalogKey("checkout", checkout.CheckoutID), checkout); err != nil {
				return err
			}
			out.HeadAdvanced = true
		}
		return nil
	})
	if err != nil {
		return storage.DedicatedBaseAdoption{}, err
	}
	c.announceDedicatedAdoption(storage.DedicatedBaseAdoptionEvent{GraphID: claim.Desire.Authority.GraphID, FamilyID: claim.Desire.Authority.FamilyID, RepoPrefix: claim.Desire.Authority.RepoPrefix, Owner: claim.Desire.Authority.Owner, Adoption: out})
	return out, nil
}

// Only a verified terminal marker may replace a prior incarnation's private
// claim. A sealed but unpublished orphan still needs explicit recovery/adoption.
func (c *catalog) dedicatedAttemptEnded(entry *generationEntry) (bool, error) {
	if entry == nil {
		return false, nil
	}
	if entry.attempt != nil {
		return entry.attempt.state.Load() == failed, nil
	}
	record := entry.record
	dir := filepath.Join(c.root, "builds", digest([]byte(record.Request.Operation)))
	for _, name := range []string{"failure.json", "stopped.json"} {
		var marker buildFailure
		_, err := readJSON(filepath.Join(dir, name), &marker)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, fail(corruptPayload, "claim dedicated build", record.Request.Inputs.Version, err)
		}
		if marker != (buildFailure{Format: catalogFormat, Operation: record.Request.Operation, InputDigest: record.InputDigest}) {
			return false, dedicatedCandidate("terminal attempt marker identity mismatch")
		}
		return true, nil
	}
	return false, nil
}
