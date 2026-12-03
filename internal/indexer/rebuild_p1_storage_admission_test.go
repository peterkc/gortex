package indexer

import (
	"context"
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
		{"v0", p1StorageV0, []string{"a.go", "gone.go", "handler.go", "routes.go"}, false},
		{"v1", p1StorageV1, []string{"a.go", "handler.go", "routes.go", "testdata/held.py"}, true},
	} {
		for _, profile := range []store_pebble.Profile{store_pebble.FullProfile, store_pebble.DefaultProfile} {
			t.Run(revision.name+"/"+string(profile), func(t *testing.T) {
				var seen []store_pebble.Stage
				head, _ := buildP1StorageHead(t, revision.revision, profile,
					func(ctx context.Context, head *store_pebble.Head, offer store_pebble.StageTables, _ store_pebble.HeadDigest) error {
						s := head.OpenSnapshot()
						defer func() { require.NoError(t, s.Close()) }()
						w, err := s.Publication()
						require.NoError(t, err)
						require.Equal(t, offer.Witness.Stage, w.Stage)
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
							require.NoError(t, s.RequireRelationCoverageContext(ctx, []string{"go"}, []string{"handler.go"}))
						}
						return s.ReadError()
					})
				require.NoError(t, head.Close())
				require.Equal(t, p1StorageStages[:], seen)
			})
		}
	}
}
