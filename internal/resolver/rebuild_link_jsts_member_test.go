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
class Box { slice(n: number) { return n; } }
function scopedUserOnly(b: Box) { return b.slice(0); }
class Empty {}
class Base { baseMethod() {} }
class More extends Base {
  baseMethod() { return super.baseMethod(); }
  pick(w: Empty) { return w.pick(w); }
  rec() { return this.rec(); }
}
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
			withheld := map[string]string{
				"app/use.ts::More.baseMethod": "baseMethod",
				"app/use.ts::More.pick":       "pick",
			}
			before := make(map[string]*graph.Edge)
			require.NoError(t, build.RebuildView().VisitEdges(ctx, func(e *graph.Edge) error {
				if e.Kind == graph.EdgeCalls && e.From == "app/use.ts::scopedUserOnly" {
					require.Empty(t, edgeReceiverType(e))
					hint, ok := e.BuiltinReceiverHint()
					require.True(t, ok)
					require.Equal(t, graph.BuiltinReceiverHint{Language: "typescript", Form: "user", Name: "Box"}, hint)
				}
				if name, ok := withheld[e.From]; ok && e.Kind == graph.EdgeCalls {
					require.Equal(t, "unresolved::*."+name, e.To)
					require.NotContains(t, before, e.From)
					before[e.From] = cloneFrameworkEdge(e)
				}
				return nil
			}))
			require.Len(t, before, len(withheld))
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
					if raw := before[e.From]; raw != nil {
						require.Equal(t, raw, e, "keep the original call row from %s", e.From)
					}
				}
				return nil
			}))
			platform, status := graph.LookupPlatformCall(graph.PlatformCatalogRevision, "js", "filter", graph.BuiltinReceiverHint{})
			require.Equal(t, graph.LinkStatusProbablePlatform, status)
			require.Equal(t, map[string][]string{
				"app/use.ts::member":          {"unresolved::*.work"},
				"app/use.ts::nested":          {"unresolved::*.work"},
				"app/use.ts::collision":       {"unresolved::*.map"},
				"app/use.ts::bare":            {"app/use.ts::work"},
				"app/use.ts::namespace":       {"lib/provider.ts::work"},
				"app/use.ts::renamed":         {"lib/provider.ts::Real"},
				"app/use.ts::exact":           {"app/use.ts::Worker.perform"},
				"app/use.ts::scopedUserOnly":  {"app/use.ts::Box.slice"},
				"app/use.ts::More.baseMethod": {"unresolved::*.baseMethod"},
				"app/use.ts::More.pick":       {"unresolved::*.pick"},
				"app/use.ts::More.rec":        {"app/use.ts::More.rec"},
				"app/use.js::platform":        {platform.ID("")},
			}, got)
		})
	}
}
