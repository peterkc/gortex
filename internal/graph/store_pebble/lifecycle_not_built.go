package store_pebble

import (
	"context"
	"time"

	"github.com/zzet/gortex/internal/storage"
)

// These operations stay unavailable until their feature slices implement the
// complete effect. In particular, an empty input is not successful cleanup.
func (s *store) SupportsShadowReplacementRetirement() bool { return false }

func (s *store) EvictRepoForShadowReplacement(context.Context, string) (int, int, error) {
	return 0, 0, notBuiltFeature("retire", "EvictRepoForShadowReplacement")
}
func (s *store) RetirePayloadGeneration(context.Context, int64, func(int64) bool) error {
	return notBuiltFeature("retire", "RetirePayloadGeneration")
}
func (s *store) RetirePayloadGenerationSlice(context.Context, int64, func(int64) bool, time.Duration) error {
	return notBuiltFeature("retire", "RetirePayloadGenerationSlice")
}
func (s *store) RetirePayloadGenerationQuantum(context.Context, int64, func(int64) bool) (storage.PayloadRetirementProgress, error) {
	return storage.PayloadRetirementProgress{}, notBuiltFeature("retire", "RetirePayloadGenerationQuantum")
}
func (s *store) RetirePayloadGenerationQuantumFenced(context.Context, int64, func(int64) bool) (storage.PayloadRetirementProgress, error) {
	return storage.PayloadRetirementProgress{}, notBuiltFeature("retire", "RetirePayloadGenerationQuantumFenced")
}
func (s *store) FencePayloadGenerationRetirement(context.Context, int64, func(int64) bool) error {
	return notBuiltFeature("retire", "FencePayloadGenerationRetirement")
}
func (s *store) MarkPayloadGenerationSuperseded(context.Context, int64) error {
	return notBuiltFeature("retire", "MarkPayloadGenerationSuperseded")
}

func (c *catalog) BeginRepositoryCleanup(context.Context, string) (storage.RepositoryCleanupIdentity, bool, error) {
	return storage.RepositoryCleanupIdentity{}, false, notBuiltFeature("cleanup", "BeginRepositoryCleanup")
}
func (c *catalog) ListRepositoryCleanupGenerations(context.Context, string) ([]int64, error) {
	return nil, notBuiltFeature("cleanup", "ListRepositoryCleanupGenerations")
}
func (c *catalog) ListRepositoryCleanupOwners(context.Context) ([]storage.RepositoryCleanupIdentity, error) {
	return nil, notBuiltFeature("cleanup", "ListRepositoryCleanupOwners")
}
func (c *catalog) ReleaseRepositoryCleanupPublication(context.Context, storage.RepositoryCleanupIdentity) error {
	return notBuiltFeature("cleanup", "ReleaseRepositoryCleanupPublication")
}
func (c *catalog) RetirementCandidateShapes(context.Context, []int64) (map[int64]storage.RetirementCandidateShape, error) {
	return nil, notBuiltFeature("retire", "RetirementCandidateShapes")
}
func (c *catalog) ReleaseRefViewGeneration(context.Context, string, int64) (bool, error) {
	return false, notBuiltFeature("retire", "ReleaseRefViewGeneration")
}
func (c *catalog) MarkUnreferencedRefViewGenerationSuperseded(context.Context, int64) (bool, error) {
	return false, notBuiltFeature("retire", "MarkUnreferencedRefViewGenerationSuperseded")
}

func (s *store) SetFileMasks([]storage.FileMask) error {
	return notBuiltFeature("delta", "SetFileMasks")
}
func (s *store) SetEdgeSourceMasks([]storage.EdgeSourceMask) error {
	return notBuiltFeature("delta", "SetEdgeSourceMasks")
}
func (s *store) SetNodeTombstones([]string) error {
	return notBuiltFeature("delta", "SetNodeTombstones")
}
func (s *store) SetNodeIdentityReplacements([]string) error {
	return notBuiltFeature("delta", "SetNodeIdentityReplacements")
}
func (s *store) BeginChainFoldHandle(context.Context, storage.ChainFoldRequest) (storage.ChainFoldHandle, error) {
	return nil, notBuiltFeature("delta", "BeginChainFoldHandle")
}
func (s *store) BeginDerivedCorrectionHandle(context.Context, storage.DerivedCorrectionRequest) (storage.DerivedCorrectionHandle, error) {
	return nil, notBuiltFeature("delta", "BeginDerivedCorrectionHandle")
}
func (s *store) FlattenGenerationChain(context.Context, []int64, int64) (storage.GenerationCopyCounts, error) {
	return storage.GenerationCopyCounts{}, notBuiltFeature("delta", "FlattenGenerationChain")
}
func (c *catalog) RebaseViewGeneration(context.Context, storage.RebaseViewGenerationRequest) error {
	return notBuiltFeature("delta", "RebaseViewGeneration")
}
func (s *store) Export(context.Context) ([]byte, error) {
	return nil, notBuiltFeature("export", "Export")
}
func (s *store) Import(context.Context, []byte) error {
	return notBuiltFeature("import", "Import")
}
