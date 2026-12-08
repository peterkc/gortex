package resolver

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

func TestRebuildJSTSInterfaceWithhold(t *testing.T) {
	const caller = "src/use.ts"
	for _, tc := range []struct{ name, alpha, beta string }{
		{"same_dir", "src/alpha.ts", "src/beta.ts"},
		{"first", "other/alpha.ts", "other/beta.ts"},
		{"first_reversed", "other/z.ts", "other/a.ts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts := []store_pebble.ParseFacts{
				rebuildWithholdTSFacts(t, caller, `export interface Reader { fetch(): number }
export function Dispatch(value: Reader) {
  const r: Reader = value;
  return r.fetch();
}`),
				rebuildWithholdTSFacts(t, tc.alpha, `export class Alpha { fetch() { return 1; } }`),
				rebuildWithholdTSFacts(t, tc.beta, `export class Beta { fetch() { return 2; } }`),
			}
			facts = append(facts, rebuildWithholdTSFacts(t, "control/use.ts", `export class ConcreteOwner { choose() { return 3; } }
export function Concrete() {
  const r = new ConcreteOwner();
  return r.choose();
}`))
			sites := []rebuildWithholdSite{{from: caller + "::Dispatch", line: 4, to: "unresolved::*.fetch", kind: graph.EdgeCalls},
				{from: "control/use.ts::Concrete", line: 4, to: "control/use.ts::ConcreteOwner.choose", kind: graph.EdgeCalls}}
			checkRebuildWithhold(t, facts, sites, false)
		})
	}
}

func rebuildWithholdTSFacts(t *testing.T, file, source string) store_pebble.ParseFacts {
	t.Helper()
	return rebuildWithholdJSTSFacts(t, languages.NewTypeScriptExtractor(), file, source)
}

func rebuildWithholdJSTSFacts(t *testing.T, extractor parser.Extractor, file, source string) store_pebble.ParseFacts {
	t.Helper()
	res, err := parser.Extract(extractor, file, []byte(source), parser.ExtractionOptions{CaptureJSTSImportFacts: true, CaptureBuiltinReceiverFacts: true})
	require.NoError(t, err)
	t.Cleanup(res.ReleaseTree)
	return rebuildEventFacts(file, extractor.Language(), res.Nodes, res.Edges...)
}

type rebuildWithholdSite struct {
	from string
	line int
	to   string
	kind graph.EdgeKind
}

func checkRebuildWithhold(t *testing.T, facts []store_pebble.ParseFacts, sites []rebuildWithholdSite, replay bool) {
	t.Helper()
	ctx, b, opts := frontierFixture(t, 0)
	opts.SpillBytes = 1
	var inputs []store_pebble.ManifestFile
	var pending []*graph.Edge
	for _, f := range facts {
		inputs = append(inputs, store_pebble.ManifestFile{Path: f.File.FilePath, Language: f.EffectiveLanguage, Kind: 'f'})
		require.NoError(t, b.AddParsedFile("", f))
		for _, e := range f.Edges {
			if graph.IsUnresolvedTarget(e.To) && slices.ContainsFunc(sites, func(s rebuildWithholdSite) bool { return e.From == s.from && e.Line == s.line }) {
				pending = append(pending, e)
			}
		}
	}
	require.Len(t, pending, len(sites), "raw pending input")
	const incarnation = "0198abcd-0123-7abc-8def-0123456789ab"
	dir := filepath.Join(t.TempDir(), "head")
	head, err := store_pebble.OpenHead(dir, incarnation, store_pebble.FullProfile)
	require.NoError(t, err)
	defer func() {
		if head != nil {
			require.NoError(t, head.Close())
		}
	}()
	publish := func(stage store_pebble.StageTables) { _, err := head.PublishStage(ctx, stage); require.NoError(t, err) }
	manifest, err := store_pebble.PrepareManifest(ctx, t.TempDir(), inputs, store_pebble.Witness{
		Stage: store_pebble.StageManifest, Profile: store_pebble.FullProfile, Input: store_pebble.HeadDigest{1}, Recipe: store_pebble.HeadDigest{2},
	}, incarnation)
	require.NoError(t, err)
	publish(manifest)
	files, err := b.PrepareFileGraph(ctx, t.TempDir(), manifest.Witness, incarnation)
	require.NoError(t, err)
	base, err := b.RetainFileGraph(ctx, files)
	require.NoError(t, err)
	publish(files)
	sameSite := func(e, raw *graph.Edge) bool {
		return e.From == raw.From && e.Line == raw.Line && e.FilePath == raw.FilePath
	}
	check := func(cut string, out func(string) []*graph.Edge) {
		t.Helper()
		for _, s := range sites {
			i := slices.IndexFunc(pending, func(e *graph.Edge) bool { return e.From == s.from && e.Line == s.line })
			require.NotEqual(t, -1, i)
			raw := pending[i]
			var rows []*graph.Edge
			for _, e := range out(s.from) {
				if sameSite(e, raw) {
					rows = append(rows, e)
				}
			}
			if assert.Len(t, rows, 1, "%s: %s:%d", cut, s.from, s.line) {
				assert.Equal(t, s.to, rows[0].To, "%s: %s:%d target", cut, s.from, s.line)
				assert.Equal(t, s.kind, rows[0].Kind, "%s: %s:%d kind", cut, s.from, s.line)
			}
		}
	}
	run := func(replay bool) {
		require.NoError(t, runRebuildLinkFrontier(ctx, b, opts, func(page []*graph.Edge) ([]*graph.Edge, error) {
			var chosen []*graph.Edge
			for _, e := range page {
				if slices.ContainsFunc(pending, func(raw *graph.Edge) bool { return sameSite(e, raw) }) {
					chosen = append(chosen, e)
				}
			}
			return chosen, nil
		}, func(f *rebuildLinkFrontier, page []*graph.Edge) error {
			require.NoError(t, prepareRebuildProvides(ctx, f, page))
			scalar, err := scalarRebuildBatchFixture(ctx, f, page)
			require.NoError(t, err)
			moves, err := reduceRebuildMainPage(ctx, f, page)
			require.NoError(t, err)
			require.Equal(t, scalar, moves, "direct and batched resolver must agree")
			if replay {
				assert.Len(t, page, 1, "only the withheld row should still reach the chooser")
				assert.Empty(t, moves, "a replay must not elect a withheld row")
			}
			return b.ApplyLinkReindexes(ctx, moves)
		}))
	}
	run(false)
	if replay {
		run(true)
	}
	private := rebuildFnPointerSaved(t, b)
	check("after ApplyLinkReindexes", func(string) []*graph.Edge { return private })
	relations, err := b.PrepareRelations(ctx, t.TempDir(), base, nil)
	require.NoError(t, err)
	publish(relations)
	snap := head.OpenSnapshot()
	require.NoError(t, snap.RequireStage(store_pebble.StageRelations))
	check("Relations", snap.GetOutEdges)
	require.NoError(t, snap.Close())
	derived, err := store_pebble.PrepareDeferredDerived(t.TempDir(), relations)
	require.NoError(t, err)
	publish(derived)
	search, err := b.PrepareSearch(ctx, t.TempDir(), derived.Witness, incarnation, func(n *graph.Node) (string, bool) {
		return n.Name, n.Name != ""
	})
	require.NoError(t, err)
	publish(search)
	require.NoError(t, head.Close())
	head = nil
	head, err = store_pebble.OpenHead(dir, incarnation, store_pebble.FullProfile)
	require.NoError(t, err)
	snap = head.OpenSnapshot()
	defer func() { require.NoError(t, snap.Close()) }()
	require.NoError(t, snap.RequireStage(store_pebble.StageSearch))
	check("reopened Search", snap.GetOutEdges)
	checkFrontierScratch(t, opts.ScratchParent)
}
