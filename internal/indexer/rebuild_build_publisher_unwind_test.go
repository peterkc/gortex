package indexer

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/excludes"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestRebuildBuildPublisherUnwind(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows refuses before staged publication; TestRebuildBuildChildStages checks the refusal")
	}
	for _, name := range []string{"panic", "goexit"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			root, src := rebuildInputFixture(t)
			require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.org/unwind\n"), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(root, "sample.go"), []byte("package p\nfunc Work() {}\n"), 0o600))
			cfg := config.Default().Index
			reg := parser.NewRegistry()
			languages.RegisterAll(reg)
			idx := New(graph.New(), reg, cfg, zap.NewNop())
			defer idx.Close()
			req := rebuildBuildRequest{
				Root: root, Incarnation: rebuildTestIncarnation,
				ParseDir: t.TempDir(), ParseLimit: 1 << 20,
				Policy: freezeRebuildParsePolicy(root, cfg), Recipes: map[string]rebuildDigest{"go": {1}},
				Bounds:  rebuildTransformBounds{CaptureBytes: 1024, FileBytes: 64 << 10},
				Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{2}, Profile: store_pebble.FullProfile, Stage: store_pebble.StageManifest},
			}
			exe, err := os.Executable()
			require.NoError(t, err)
			t.Setenv("GORTEX_TEST_REBUILD_BUILD_CHILD", "1")
			leases, headDir := t.TempDir(), t.TempDir()
			const sentinel = "P1 publisher panic"
			var guard *time.Timer
			var stage store_pebble.Stage
			var recovered any
			var returned bool
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer func() { recovered = recover() }()
				err = idx.runRebuildCheckout(ctx, src, req, excludes.New(nil), false,
					exe, []string{"-test.run=^TestRebuildBuildChildEntry$", "--"}, leases, headDir,
					func(_ context.Context, offer store_pebble.StageTables) error {
						stage = offer.Witness.Stage
						// Bound only the unwind. Broken cleanup reaches this
						// cancellation before Wait can reap the child.
						guard = time.AfterFunc(3*time.Second, cancel)
						if name == "panic" {
							panic(sentinel)
						}
						runtime.Goexit()
						return nil
					})
				returned = true
			}()
			<-done
			require.Equal(t, store_pebble.StageManifest, stage, "real child reached publisher: %v", err)
			require.NotNil(t, guard)
			require.True(t, guard.Stop(), "owner waits for child until unwind watchdog cancels")
			require.False(t, returned, "abnormal publisher exit must not become a normal return")
			if name == "panic" {
				require.Equal(t, sentinel, recovered)
			} else {
				require.Nil(t, recovered)
			}
		})
	}
}
