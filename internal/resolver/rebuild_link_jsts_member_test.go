package resolver

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestRebuildJSTSMemberNeedsReceiverEvidence(t *testing.T) {
	for _, mode := range []string{"batch/raw", "scalar/raw", "batch/settled", "scalar/settled"} {
		t.Run(mode, func(t *testing.T) {
			ctx, build, opts := frontierFixture(t, 0)
			sources := map[string]string{
				"app/use.ts": `import * as ns from '../lib/provider';
import { Real as Call } from '../lib/provider';
function work() {}
function member(obj: any) { return obj.work(); }
function nested(obj: any) { return obj.api.work(); }
function collision(obj: any) { return obj.map(); }
function bare() { return work(); }
function namespace() { return ns.work(); }
function renamed() { return Call(); }
class Worker { perform() {} }
function exact(w: Worker) { return w.perform(); }
`,
				"app/use.js":      `function platform(obj) { return obj.filter(); }`,
				"app/decoy.ts":    `export function work() {} export function map() {} export function perform() {}`,
				"lib/provider.ts": `export function work() {} export function Real() {}`,
			}
			for _, file := range slices.Sorted(maps.Keys(sources)) {
				var extractor parser.Extractor = languages.NewTypeScriptExtractor()
				if strings.HasSuffix(file, ".js") {
					extractor = languages.NewJavaScriptExtractor()
				}
				res, err := parser.Extract(extractor, file, []byte(sources[file]), parser.ExtractionOptions{CaptureBuiltinReceiverFacts: true, CaptureJSTSImportFacts: true})
				require.NoError(t, err)
				build.AddBatch(res.Nodes, res.Edges)
				res.ReleaseTree()
			}
			apply := func(reduce func(context.Context, *rebuildLinkFrontier, []*graph.Edge) ([]graph.EdgeReindex, error), depsOnly bool) {
				t.Helper()
				require.NoError(t, runRebuildLinkFrontier(ctx, build, opts, nil, func(f *rebuildLinkFrontier, page []*graph.Edge) error {
					if depsOnly {
						page = slices.DeleteFunc(page, func(e *graph.Edge) bool { return e.Kind != graph.EdgeImports })
					}
					f.imports = rebuildMainImportInputs{requireRelativeCallEndpoint: true}
					moves, err := reduce(ctx, f, page)
					if err != nil {
						return err
					}
					return build.ApplyLinkReindexes(ctx, moves)
				}))
			}
			if strings.HasSuffix(mode, "settled") {
				apply(reduceRebuildMainPage, true)
			}
			reduce := reduceRebuildMainPage
			if strings.HasPrefix(mode, "scalar") {
				reduce = scalarRebuildBatchFixture
			}
			apply(reduce, false)

			got := make(map[string][]string)
			require.NoError(t, build.RebuildView().VisitEdges(ctx, func(e *graph.Edge) error {
				if e.Kind == graph.EdgeCalls {
					got[e.From] = append(got[e.From], e.To)
				}
				return nil
			}))
			platform, status := graph.LookupPlatformCall(graph.PlatformCatalogRevision, "js", "filter", graph.BuiltinReceiverHint{})
			require.Equal(t, graph.LinkStatusProbablePlatform, status)
			require.Equal(t, map[string][]string{
				"app/use.ts::member":    {"unresolved::*.work"},
				"app/use.ts::nested":    {"unresolved::*.work"},
				"app/use.ts::collision": {"unresolved::*.map"},
				"app/use.ts::bare":      {"app/use.ts::work"},
				"app/use.ts::namespace": {"lib/provider.ts::work"},
				"app/use.ts::renamed":   {"lib/provider.ts::Real"},
				"app/use.ts::exact":     {"app/use.ts::Worker.perform"},
				"app/use.js::platform":  {platform.ID("")},
			}, got)
		})
	}
}
