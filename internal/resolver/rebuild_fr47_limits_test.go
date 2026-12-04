package resolver

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildLinkInputSizeLimits(t *testing.T) {
	t.Run("direct-import-path", func(t *testing.T) {
		ctx, b, _ := frontierFixture(t, 0)
		f := rebuildLinkFrontier{view: b.RebuildView()}
		_, err := f.directImportDirectories(ctx, strings.Repeat("a", rebuildDirectImportDirectoryBytes+1))
		require.ErrorContains(t, err, "direct import caller path")
		require.ErrorIs(t, err, store_pebble.ErrRebuildLinkInputSize)
	})

	t.Run("direct-import-result", func(t *testing.T) {
		ctx, b, _ := frontierFixture(t, 0)
		const source = "src/main.ts"
		b.AddNode(rebuildImportFile(source, "typescript"))
		// The source directory plus 4,096 distinct bound target directories
		// cross the result row cap. Short identities stay under byte caps.
		for i := range rebuildDirectImportRows {
			target := fmt.Sprintf("d%04d/item.ts", i)
			b.AddNode(rebuildImportFile(target, "typescript"))
			b.AddEdge(&graph.Edge{From: source, To: target, Kind: graph.EdgeImports})
		}
		f := rebuildLinkFrontier{view: b.RebuildView()}
		_, err := f.directImportDirectories(ctx, source)
		require.ErrorContains(t, err, "direct import directory result")
		require.ErrorIs(t, err, store_pebble.ErrRebuildLinkInputSize)
	})

	t.Run("direct-import-bucket", func(t *testing.T) {
		ctx, b, opts := frontierFixture(t, 0)
		const source = "src/main.ts"
		b.AddNode(rebuildImportFile(source, "typescript"))
		for i := 0; i <= rebuildDirectImportRows; i++ {
			b.AddNode(rebuildImportFile(fmt.Sprintf("lib/item%04d.ts", i), "typescript"))
		}
		// The bare specifier visits all exact-directory identities. None
		// is an index.ts entry point, so no earlier candidate stops it.
		b.AddEdge(rebuildImportEdge(source, "lib", graph.EdgeImports, 1))
		f := rebuildLinkFrontier{view: b.RebuildView(), opts: opts, imports: rebuildMainImportInputs{
			externalNpmDependency: func(_, _ string) (bool, error) { return false, nil },
		}}
		defer func() {
			if f.closeImportDirs != nil {
				require.NoError(t, f.closeImportDirs())
			}
		}()
		_, err := f.directImportDirectories(ctx, source)
		require.ErrorContains(t, err, "direct import directory bucket")
		require.ErrorIs(t, err, store_pebble.ErrRebuildLinkInputSize)
	})

	t.Run("direct-import-page", func(t *testing.T) {
		ctx, b, _ := frontierFixture(t, 0)
		// Each fresh caller adds its own directory. Start one below the cap
		// so this also checks the accumulation on a successful lookup.
		f := rebuildLinkFrontier{view: b.RebuildView(), pageReachDirs: 16383}
		_, err := f.reachableDirectories(ctx, "src/main.ts")
		require.NoError(t, err)
		_, err = f.reachableDirectories(ctx, "dst/main.ts")
		require.ErrorContains(t, err, "direct-import page directories")
		require.ErrorIs(t, err, store_pebble.ErrRebuildLinkInputSize)
	})

	t.Run("direct-import-page-files", func(t *testing.T) {
		ctx, b, _ := frontierFixture(t, 0)
		// Charge one short directory per caller, keeping both the
		// directory and byte totals below their page limits.
		f := rebuildLinkFrontier{view: b.RebuildView()}
		for i := range resolvePendingPageRows {
			_, err := f.reachableDirectories(ctx, fmt.Sprintf("src/file%04d.ts", i))
			require.NoError(t, err)
		}
		_, err := f.reachableDirectories(ctx, "src/next.ts")
		require.ErrorContains(t, err, "direct-import page file count")
		require.ErrorIs(t, err, store_pebble.ErrRebuildLinkInputSize)
	})

	t.Run("guard-spool-page", func(t *testing.T) {
		g := newRebuildCrossPackageGuard(t.TempDir(), 1<<20)
		defer g.spool.close()
		// The small record costs more than 320 but fewer than 512 bytes.
		// The first fits; the next exceeds the page cap by accumulation.
		g.pageBytes = rebuildGuardPageBytes - 512
		edge := &graph.Edge{From: "caller", To: "decl", Kind: graph.EdgeCalls, Origin: graph.OriginTextMatched}
		batch := []graph.EdgeReindex{{Edge: edge, OldTo: "unresolved::Run"}}
		require.NoError(t, g.Append(t.Context(), batch))
		err := g.Append(t.Context(), batch)
		require.ErrorContains(t, err, "guard spool page")
		require.ErrorIs(t, err, store_pebble.ErrRebuildLinkInputSize)
	})

	t.Run("guard-csharp-visibility", func(t *testing.T) {
		ctx, b, _ := frontierFixture(t, 0)
		const file = "App.cs"
		// Each unique name charges at least 96 bytes before insertion.
		usings := make([]string, rebuildGuardPageBytes/96+1)
		for i := range usings {
			usings[i] = fmt.Sprintf("N%d", i)
		}
		b.AddNode(&graph.Node{ID: file, FilePath: file, Kind: graph.KindFile, Language: "csharp", Meta: map[string]any{"usings": usings}})
		s := rebuildGuardStage{ctx: ctx, build: b, view: b.RebuildView()}
		t.Cleanup(func() {
			if s.usings != nil {
				require.NoError(t, s.usings.Close())
			}
		})
		_, err := s.csharpVisibility(file)
		require.ErrorContains(t, err, "guard C# visibility")
		require.ErrorIs(t, err, store_pebble.ErrRebuildLinkInputSize)
	})

	for _, hierarchy := range []bool{false, true} {
		name, message := "external-csharp-types", "C# external-call receiver types"
		if hierarchy {
			name, message = "external-csharp-hierarchy", "C# external-call receiver hierarchy"
		}
		t.Run(name, func(t *testing.T) {
			ctx, b, _ := frontierFixture(t, 0)
			caller := &graph.Node{ID: "app::Run", Kind: graph.KindFunction, Language: "csharp"}
			b.AddNode(&graph.Node{ID: "Owner::Run", Kind: graph.KindMethod, Language: "csharp", Meta: map[string]any{"receiver": "Owner"}})
			b.AddNode(&graph.Node{ID: "Owner", Name: "Owner", Kind: graph.KindType, Language: "csharp"})
			b.AddNode(&graph.Node{ID: "Receiver", Name: "Receiver", Kind: graph.KindType, Language: "csharp"})
			for i := range frameworkScopeRetainedRowCap {
				id := fmt.Sprintf("type-%04d", i)
				name := "Receiver"
				if hierarchy {
					name = "Base"
					b.AddEdge(&graph.Edge{From: "Receiver", To: id, Kind: graph.EdgeExtends})
				}
				b.AddNode(&graph.Node{ID: id, Name: name, Kind: graph.KindType, Language: "csharp"})
			}
			if hierarchy {
				b.AddEdge(&graph.Edge{From: "Receiver", To: "Owner", Kind: graph.EdgeExtends})
			}
			edge := &graph.Edge{From: caller.ID, To: "Owner::Run", Kind: graph.EdgeCalls, Origin: graph.OriginASTInferred,
				Meta: map[string]any{"receiver_type": "Receiver"}}
			_, err := rebuildExternalCSharpDemotion(ctx, b.RebuildView(), edge, caller)
			require.ErrorContains(t, err, message)
			require.ErrorIs(t, err, store_pebble.ErrRebuildLinkInputSize)
		})
	}

	t.Run("primary-type-request", func(t *testing.T) {
		ctx, b, opts := frontierFixture(t, 1) // starts the candidate pass
		const nameBytes = 16 << 10
		edge := &graph.Edge{From: "Source", To: "unresolved::" + strings.Repeat("T", nameBytes), Kind: graph.EdgeTypedAs}
		page := make([]*graph.Edge, resolvePendingPageBytes/nameBytes+1)
		for i := range page {
			page[i] = edge
		}
		err := runRebuildLinkFrontier(ctx, b, opts, nil, func(f *rebuildLinkFrontier, _ []*graph.Edge) error {
			_, err := resolveRebuildTypePage(ctx, f, page)
			return err
		})
		require.ErrorContains(t, err, "primary type request bytes")
		require.ErrorIs(t, err, store_pebble.ErrRebuildLinkInputSize)
	})

	t.Run("primary-type-summary", func(t *testing.T) {
		ctx, b, opts := frontierFixture(t, 1) // starts the candidate pass
		const idBytes = 128 << 10
		b.AddNode(&graph.Node{ID: strings.Repeat("T", idBytes), Name: "Type", Kind: graph.KindType, FilePath: "types.go"})
		// One retained type ID per position crosses 16 MiB. Requests are
		// short and the per-node wire bound is well above one such ID.
		edge := &graph.Edge{From: "Source", To: "unresolved::Type", Kind: graph.EdgeTypedAs, FilePath: "caller.go"}
		page := make([]*graph.Edge, resolvePendingPageBytes/idBytes+1)
		for i := range page {
			page[i] = edge
		}
		err := runRebuildLinkFrontier(ctx, b, opts, nil, func(f *rebuildLinkFrontier, _ []*graph.Edge) error {
			_, err := resolveRebuildTypePage(ctx, f, page)
			return err
		})
		require.ErrorContains(t, err, "primary type summary bytes")
		require.ErrorIs(t, err, store_pebble.ErrRebuildLinkInputSize)
	})
}

func TestRebuildLinkInputSizeByteLimits(t *testing.T) {
	t.Run("direct-import-result", func(t *testing.T) {
		ctx, b, _ := frontierFixture(t, 0)
		const source = "src/main.ts"
		b.AddNode(rebuildImportFile(source, "typescript"))
		// Source directory (3 bytes) plus 1,023 directories of 1,024
		// bytes and one of 1,022 bytes = 1 MiB + 1. There are only
		// 1,025 result directories, well below the result row cap.
		for i := range 1024 {
			prefix := fmt.Sprintf("d%04d", i)
			n := 1024
			if i == 1023 {
				n = 1022
			}
			target := prefix + strings.Repeat("x", n-len(prefix)) + "/item.ts"
			b.AddNode(rebuildImportFile(target, "typescript"))
			b.AddEdge(&graph.Edge{From: source, To: target, Kind: graph.EdgeImports})
		}
		f := rebuildLinkFrontier{view: b.RebuildView()}
		_, err := f.directImportDirectories(ctx, source)
		require.ErrorContains(t, err, "direct import directory result")
		require.ErrorIs(t, err, store_pebble.ErrRebuildLinkInputSize)
	})

	t.Run("direct-import-bucket", func(t *testing.T) {
		ctx, b, opts := frontierFixture(t, 0)
		const source = "src/main.ts"
		b.AddNode(rebuildImportFile(source, "typescript"))
		// Each identity charges 4,091 bytes each for ID and path plus
		// 10 for language. 2,048 rows fit the row cap; the last ID has
		// one extra byte, so their total is 16 MiB + 1.
		for i := range 2048 {
			prefix := fmt.Sprintf("node%04d", i)
			id := prefix + strings.Repeat("x", 4091-len(prefix))
			if i == 2047 {
				id += "x"
			}
			prefix = fmt.Sprintf("lib/item%04d", i)
			file := prefix + strings.Repeat("x", 4091-len(prefix)-len(".ts")) + ".ts"
			b.AddNode(&graph.Node{ID: id, FilePath: file, Kind: graph.KindFile, Language: "typescript"})
		}
		b.AddEdge(rebuildImportEdge(source, "lib", graph.EdgeImports, 1))
		f := rebuildLinkFrontier{view: b.RebuildView(), opts: opts, imports: rebuildMainImportInputs{
			externalNpmDependency: func(_, _ string) (bool, error) { return false, nil },
		}}
		defer func() {
			if f.closeImportDirs != nil {
				require.NoError(t, f.closeImportDirs())
			}
		}()
		_, err := f.directImportDirectories(ctx, source)
		require.ErrorContains(t, err, "direct import directory bucket")
		require.ErrorIs(t, err, store_pebble.ErrRebuildLinkInputSize)
	})

	t.Run("direct-import-page", func(t *testing.T) {
		ctx, b, _ := frontierFixture(t, 0)
		// Each lookup costs 14 bytes (11 for the file, 3 for its
		// directory). The second takes the page one byte over.
		f := rebuildLinkFrontier{view: b.RebuildView(), pageReachBytes: 16<<20 - 27}
		_, err := f.reachableDirectories(ctx, "src/main.ts")
		require.NoError(t, err)
		_, err = f.reachableDirectories(ctx, "dst/main.ts")
		require.ErrorContains(t, err, "direct-import page directories")
		require.ErrorIs(t, err, store_pebble.ErrRebuildLinkInputSize)
	})
}
