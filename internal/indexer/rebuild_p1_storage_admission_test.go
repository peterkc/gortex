package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildP1StorageAdmission(t *testing.T) {
	for _, revision := range []struct {
		name     string
		revision p1StorageRevision
		paths    []string
		held     bool
	}{
		{"v0", p1StorageV0, []string{"a.go", "control.ts", "gone.go", "handler.go", "routes.go"}, false},
		{"v1", p1StorageV1, []string{"a.go", "control.ts", "handler.go", "routes.go", "testdata/held.py"}, true},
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
						var partial *store_pebble.ErrLinksNotAvailable
						require.ErrorAs(t, s.RequireRelationCoverageContext(ctx, []string{"go"}, []string{"a.go"}), &partial)
						require.Equal(t, []string{"python"}, partial.Languages)
						require.Equal(t, []store_pebble.RebuildIsolationAffectedScope{
							{FilePath: "a.go", SupportedLanguage: "go", DeferredLanguage: "python", Cause: "held-endpoint", Count: 1},
						}, partial.Affected)
						partial = nil
						require.ErrorAs(t, s.RequireRelationCoverageContext(ctx, []string{"go"}, []string{"handler.go"}), &partial)
						require.Equal(t, []string{"python"}, partial.Languages)
						require.Equal(t, []store_pebble.RebuildIsolationAffectedScope{
							{FilePath: "handler.go", SupportedLanguage: "go", DeferredLanguage: "python", Cause: "held-scope", Count: 1},
						}, partial.Affected, "coarse chain")
						// The Go link-chain seed cannot reach the independent web-language control.
						require.NotNil(t, s.GetNode("control.ts::CoverageAnchor"))
						require.NoError(t, s.RequireRelationCoverageContext(ctx, []string{"typescript"}, []string{"control.ts"}))
					}
					require.NoError(t, s.ReadError())
				}
				require.Equal(t, p1StorageStages[:], seen)
			})
		}
	}
}
