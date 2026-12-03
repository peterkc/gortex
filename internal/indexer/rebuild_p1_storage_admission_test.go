package indexer

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildP1StorageAdmission(t *testing.T) {
	for _, revision := range []struct {
		name     string
		revision p1StorageRevision
		paths    []string
		held     bool
	}{
		{"v0", p1StorageV0, []string{"a.go", "control.ts", "gone.go", "handler.go", "observer.ts", "routes.go"}, false},
		{"v1", p1StorageV1, []string{"a.go", "control.ts", "handler.go", "observer.ts", "routes.go", "testdata/held.py"}, true},
	} {
		for _, profile := range []store_pebble.Profile{store_pebble.FullProfile, store_pebble.DefaultProfile} {
			t.Run(revision.name+"/"+string(profile), func(t *testing.T) {
				var cuts []*p1StorageSnapshot
				head, _ := buildP1StorageHead(t, revision.revision, profile, captureP1StorageCuts(t, &cuts))
				defer func() {
					for _, cut := range cuts {
						require.NoError(t, cut.close())
					}
					require.NoError(t, head.Close())
				}()
				var seen []store_pebble.Stage
				for _, cut := range cuts {
					s := cut.snap
					ctx := t.Context()
					w, err := s.Publication()
					require.NoError(t, err)
					require.Equal(t, cut.stage, w.Stage)
					require.Equal(t, profile, w.Profile)
					seen = append(seen, w.Stage)
					switch w.Stage {
					case store_pebble.StageManifest:
						var paths []string
						require.NoError(t, s.ManifestFiles(ctx, func(f store_pebble.ManifestFile) error {
							paths = append(paths, f.Path)
							return nil
						}))
						require.Equal(t, revision.paths, paths)
						require.NotZero(t, w.Input)
						require.NotZero(t, w.FrozenInputs)
					case store_pebble.StageRelations, store_pebble.StageContracts, store_pebble.StageDerived, store_pebble.StageSearch:
						require.NotNil(t, w.Relations)
						require.True(t, w.Relations.IsolationChecked)
						if !revision.held {
							require.Empty(t, w.Relations.DeferredLanguages)
							require.NoError(t, s.RequireRelationCoverageContext(ctx, nil, nil))
							break
						}
						require.Equal(t, []string{"python"}, w.Relations.DeferredLanguages)
						requireP1StorageGoCoverage(t, s, w.Stage)
						requireP1StorageTypeScriptCoverage(t, s, w.Stage)
					}
					require.NoError(t, s.ReadError())
				}
				require.Equal(t, p1StorageStages[:], seen)
			})
		}
	}
}

// The observer endpoint cohort admits callables regardless of language.
// The Go chain and the observer cohort both leave the constant unaffected.
func requireP1StorageTypeScriptCoverage(t *testing.T, s *store_pebble.Snapshot, stage store_pebble.Stage) {
	t.Helper()
	control := s.GetNode("control.ts::CoverageAnchor")
	require.NotNil(t, control)
	require.Equal(t, graph.KindConstant, control.Kind)
	err := s.RequireRelationCoverageContext(t.Context(), []string{"typescript"}, []string{"control.ts"})
	var partial *store_pebble.ErrLinksNotAvailable
	if errors.As(err, &partial) {
		t.Fatalf("%s control.ts: unexpected held scopes %+v; languages %v", stage, partial.Affected, partial.Languages)
	}
	require.NoError(t, err)

	probe := s.GetNode("observer.ts::ObserverProbe")
	require.NotNil(t, probe)
	require.Equal(t, graph.KindFunction, probe.Kind)
	// Query the whole TypeScript scope so extra affected files also fail.
	partial = nil
	err = s.RequireRelationCoverageContext(t.Context(), []string{"typescript"}, nil)
	require.ErrorAs(t, err, &partial, "%s observer-channel coverage", stage)
	require.Equal(t, []string{"python"}, partial.Languages, "%s observer-channel languages", stage)
	require.Equal(t, []store_pebble.RebuildIsolationAffectedScope{
		{FilePath: "observer.ts", SupportedLanguage: "typescript", DeferredLanguage: "python", Cause: "held-scope", Count: 1},
	}, partial.Affected, "%s observer-channel scopes", stage)
}

// All Go scopes must be accounted for, including the registrar callable.
func requireP1StorageGoCoverage(t *testing.T, s *store_pebble.Snapshot, stage store_pebble.Stage) {
	t.Helper()
	var partial *store_pebble.ErrLinksNotAvailable
	err := s.RequireRelationCoverageContext(t.Context(), []string{"go"}, nil)
	require.ErrorAs(t, err, &partial, "%s Go coverage", stage)
	require.Equal(t, []string{"python"}, partial.Languages, "%s Go languages", stage)
	require.Equal(t, []store_pebble.RebuildIsolationAffectedScope{
		{FilePath: "a.go", SupportedLanguage: "go", DeferredLanguage: "python", Cause: "held-endpoint", Count: 1},
		{FilePath: "handler.go", SupportedLanguage: "go", DeferredLanguage: "python", Cause: "held-scope", Count: 1},
		{FilePath: "routes.go", SupportedLanguage: "go", DeferredLanguage: "python", Cause: "held-scope", Count: 1},
	}, partial.Affected, "%s Go scopes: held endpoint and coarse chain", stage)
}
