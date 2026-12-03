package indexer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildP1StorageAdmission(t *testing.T) {
	var seen []store_pebble.Stage
	head, _ := buildP1StorageHead(t, p1StorageV0, store_pebble.FullProfile,
		func(ctx context.Context, head *store_pebble.Head, offer store_pebble.StageTables, _ store_pebble.HeadDigest) error {
			s := head.OpenSnapshot()
			defer func() { require.NoError(t, s.Close()) }()
			w, err := s.Publication()
			require.NoError(t, err)
			require.Equal(t, offer.Witness.Stage, w.Stage)
			require.Equal(t, store_pebble.FullProfile, w.Profile)
			seen = append(seen, w.Stage)
			if w.Stage == store_pebble.StageManifest {
				var paths []string
				require.NoError(t, s.ManifestFiles(ctx, func(f store_pebble.ManifestFile) error {
					paths = append(paths, f.Path)
					return nil
				}))
				require.Equal(t, []string{"a.go", "gone.go", "handler.go", "routes.go"}, paths)
				require.NotZero(t, w.Input)
				require.NotZero(t, w.FrozenInputs)
			}
			if w.Stage >= store_pebble.StageRelations {
				require.NoError(t, s.RequireRelationCoverageContext(ctx, nil, nil))
				require.True(t, w.Relations.IsolationChecked)
			}
			return s.ReadError()
		})
	require.NoError(t, head.Close())
	require.Equal(t, p1StorageStages[:], seen)
}
