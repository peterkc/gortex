//go:build !windows

package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

// The selected line has two Lane uses, but the persisted edge identity has no
// column. Check the allowed compiler targets, not an invented occurrence order.
// A retained unresolved read is preferable to a wrong field at any confidence.
func TestRebuildLane209FieldTargets(t *testing.T) {
	const miniLane = `package p

import "slices"

type budgetEvidence struct { Lane string }
type laneConfig struct { Lane string }

func makeLanePlan(p policy, c laneConfig) bool {
	for _, b := range p.Budgets {
		if !slices.Contains(b.Lane, c.Lane) {
			return false
		}
	}
	return true
}

func neutral(c laneConfig) bool {
	return slices.Contains([]string{"smoke"}, c.Lane)
}
`
	const miniPolicy = `package p

type policy struct { Budgets []budget }
type budget struct { Lane []string }
`
	for _, tc := range []struct {
		name, laneFile, policyFile string
		line, neutralLine          int
		neutralFunc                string
		files                      func(*testing.T) map[string][]byte
	}{
		{
			name: "D26", laneFile: "bench/check-budgets/lane.go", policyFile: "bench/check-budgets/policy.go",
			line: 209, neutralLine: 203, neutralFunc: "makeLanePlan", files: rebuildLane209D26Files,
		},
		{
			name: "minimal", laneFile: "lane.go", policyFile: "policy.go",
			line: 10, neutralLine: 18, neutralFunc: "neutral",
			files: func(*testing.T) map[string][]byte {
				return map[string][]byte{
					"go.mod":  []byte("module example.test/lane\n\ngo 1.27.3\n"),
					"lane.go": []byte(miniLane), "policy.go": []byte(miniPolicy),
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := tc.files(t)
			root, src := rebuildInputFixture(t)
			for rel, data := range files {
				writeRebuildTSAliasFixtureFile(t, root, rel, string(data))
			}
			cfg := config.Default().Index
			cfg.Workers = 2
			cfg.SkipUntrackedAssets = false
			reg := parser.NewRegistry()
			languages.RegisterAll(reg)
			idx := New(graph.New(), reg, cfg, zap.NewNop())
			t.Cleanup(idx.Close)
			req := rebuildBuildRequest{
				Root: root, ParseDir: t.TempDir(), ParseLimit: 32 << 20, Incarnation: rebuildTestIncarnation,
				Policy: freezeRebuildParsePolicy(root, cfg), Recipes: map[string]rebuildDigest{"go": {1}},
				Bounds:  rebuildTransformBounds{CaptureBytes: 1024, FileBytes: 64 << 10},
				Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{2}, Profile: store_pebble.FullProfile, Stage: store_pebble.StageManifest},
			}
			t.Setenv("GORTEX_TEST_REBUILD_BUILD_CHILD", "1")
			exe, err := os.Executable()
			require.NoError(t, err)
			headDir := filepath.Join(t.TempDir(), "head")
			deadline := 60 * time.Second
			if tc.name == "D26" {
				deadline = 600 * time.Second // Disposable diagnostic only; do not land.
			}
			diagnosticStart := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), deadline)
			defer cancel()
			dumpDone := make(chan struct{})
			stopDump := context.AfterFunc(ctx, func() {
				defer close(dumpDone)
				if ctx.Err() == context.DeadlineExceeded {
					buf := make([]byte, 32<<10)
					n := runtime.Stack(buf, true)
					t.Logf("lane209 owner goroutines on deadline at %s: bytes=%d capped=%t\n%s", time.Since(diagnosticStart), n, n == len(buf), buf[:n])
				}
			})
			defer func() {
				// Join a deadline dump before the test and its logger end.
				if ctx.Err() == context.DeadlineExceeded || !stopDump() {
					<-dumpDone
				}
			}()
			var staged, published []*graph.Edge
			var stages []store_pebble.Stage
			collect := func(s *store_pebble.Snapshot) []*graph.Edge {
				t.Helper()
				defer func() { require.NoError(t, s.Close()) }()
				require.NoError(t, s.RequireStage(store_pebble.StageRelations))
				for _, id := range []string{
					tc.laneFile + "::budgetEvidence.Lane", tc.laneFile + "::laneConfig.Lane", tc.policyFile + "::budget.Lane",
				} {
					n := s.GetNode(id)
					require.NotNil(t, n, id)
					require.Equal(t, graph.KindField, n.Kind, id)
				}
				seen := make(map[string]bool)
				require.NoError(t, s.ManifestFiles(ctx, func(f store_pebble.ManifestFile) error {
					data, ok := files[f.Path]
					require.True(t, ok, f.Path)
					require.Equal(t, "go", f.Language)
					require.Equal(t, store_pebble.HeadDigest(blake3.Sum256(data)), f.Content)
					seen[f.Path] = true
					return nil
				}))
				for rel := range files {
					if rel != "go.mod" {
						require.True(t, seen[rel], "missing admitted source %s", rel)
					}
				}
				var selected []*graph.Edge
				for _, e := range s.AllEdges() {
					if e.FilePath != tc.laneFile || (e.Line != tc.line && e.Line != tc.neutralLine) {
						continue
					}
					if e.Kind != graph.EdgeReads && e.Kind != graph.EdgeAccessesField {
						continue
					}
					// D26 also reads other fields on both selected lines.
					if strings.HasSuffix(e.To, ".Lane") || e.To == "unresolved::*.Lane" || e.To == "unresolved::Lane" {
						selected = append(selected, e)
					}
				}
				require.NoError(t, s.ReadError())
				return selected
			}
			// First visit the accepted relations stage in its publication callback.
			// Close the owner after all core stages, then reopen the on-disk head.
			func() {
				h, err := store_pebble.OpenHead(headDir, req.Incarnation, req.Witness.Profile)
				require.NoError(t, err)
				defer func() { require.NoError(t, h.Close()) }()
				err = idx.runRebuildCheckout(ctx, src, req, nil, false, exe,
					[]string{"-test.run=^TestRebuildBuildChildEntry$", "--"}, t.TempDir(), headDir,
					func(ctx context.Context, offer store_pebble.StageTables) error {
						t.Logf("lane209 offer %s at %s", offer.Witness.Stage, time.Since(diagnosticStart))
						stages = append(stages, offer.Witness.Stage)
						if _, err := h.PublishStage(ctx, offer); err != nil {
							return err
						}
						if offer.Witness.Stage == store_pebble.StageRelations {
							staged = collect(h.OpenSnapshot())
						}
						t.Logf("lane209 callback complete %s at %s", offer.Witness.Stage, time.Since(diagnosticStart))
						return nil
					})
				t.Logf("lane209 worker returned at %s", time.Since(diagnosticStart))
				require.NoError(t, err)
			}()
			wantStages := store_pebble.CoreStages()
			require.Equal(t, wantStages[:], stages)
			func() {
				h, err := store_pebble.OpenHead(headDir, req.Incarnation, req.Witness.Profile)
				require.NoError(t, err)
				defer func() { require.NoError(t, h.Close()) }()
				s := h.OpenSnapshot()
				require.NoError(t, s.RequireStage(store_pebble.StageSearch))
				published = collect(s)
			}()

			// D26 compiler truth: lane.go:209 has b.Lane -> policy.go:47
			// (budget.Lane) and c.Lane -> lane.go:49 (laneConfig.Lane).
			// The wrong competitor is lane.go:34 (budgetEvidence.Lane).
			// The minimal fixture preserves the untyped range receiver/typed
			// config receiver and same-line selector arguments.
			correct := []string{tc.policyFile + "::budget.Lane", tc.laneFile + "::laneConfig.Lane"}
			for _, visit := range []struct {
				name string
				rows []*graph.Edge
			}{{"staged-relations", staged}, {"reopened-published", published}} {
				t.Run(visit.name, func(t *testing.T) {
					var neutralReads, neutralAccesses int
					for _, e := range visit.rows {
						if e.Line == tc.neutralLine {
							if e.From != tc.laneFile+"::"+tc.neutralFunc || e.To != correct[1] {
								t.Errorf("neutral Lane use has wrong endpoint: %+v", *e)
								continue
							}
							if e.Kind == graph.EdgeReads {
								neutralReads++
							} else {
								neutralAccesses++
							}
							continue
						}
						if e.From != tc.laneFile+"::makeLanePlan" {
							t.Errorf("collision Lane use has wrong source: %+v", *e)
						}
						if e.Kind == graph.EdgeReads {
							if e.To == "unresolved::*.Lane" || e.To == "unresolved::Lane" {
								continue
							}
						}
						if !slices.Contains(correct, e.To) {
							t.Errorf("wrong field at same-line Lane use: %+v; compiler targets %v", *e, correct)
						}
					}
					if neutralReads != 1 || neutralAccesses != 1 {
						t.Errorf("missing neutral control: reads=%d, accesses_field=%d", neutralReads, neutralAccesses)
					}
				})
			}
		})
	}
}

func rebuildLane209D26Files(t *testing.T) map[string][]byte {
	t.Helper()
	const dir = "testdata/rebuild-lane-209-d26"
	manifest, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	require.NoError(t, err)
	require.Equal(t, "a9cb75b9910bae006d93ffa77fa43854d74cf95407cc4e88b6743d63814d4dc7", fmt.Sprintf("%x", sha256.Sum256(manifest)))
	var spec struct {
		Files map[string]string `json:"files"`
	}
	require.NoError(t, json.Unmarshal(manifest, &spec))
	files := make(map[string][]byte)
	require.NoError(t, fs.WalkDir(os.DirFS(filepath.Join(dir, "src")), ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		require.True(t, d.Type().IsRegular(), rel)
		require.Contains(t, spec.Files, rel)
		data, err := os.ReadFile(filepath.Join(dir, "src", filepath.FromSlash(rel)))
		if err != nil {
			return err
		}
		require.Equal(t, spec.Files[rel], fmt.Sprintf("%x", sha256.Sum256(data)), rel)
		files[rel] = data
		return nil
	}))
	require.Len(t, files, 5)
	require.Len(t, files, len(spec.Files))
	return files
}
