package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildRelationClosureImportAlternate(t *testing.T) {
	selection, err := NewFrameworkSynthesizerSelection(nil)
	require.NoError(t, err)
	for _, tc := range []struct {
		name      string
		alternate *graph.Node
	}{
		{"directory", &graph.Node{ID: "lib/pkg/index.ts", Name: "index.ts", FilePath: "lib/pkg/index.ts", Kind: graph.KindFile, Language: "typescript"}},
		{"dependency", &graph.Node{ID: "dep::pkg", Name: "dependency", FilePath: "sdk.ts", Kind: graph.KindContract, Language: "typescript"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := &graph.Node{ID: "app/main.ts", Name: "main.ts", FilePath: "app/main.ts", Kind: graph.KindFile, Language: "typescript"}
			decoy := closureFrameworkNode("foreign/decoy.py", "decoy", "python", graph.KindPackage)
			decoy.QualName = "pkg"
			unrelated := closureFrameworkNode("other.ts", "Unrelated", "typescript", graph.KindFunction)
			e := &graph.Edge{From: caller.ID, To: "unresolved::import::pkg", FilePath: caller.FilePath, Kind: graph.EdgeImports, Line: 1}
			facts := []store_pebble.ParseFacts{closureFrameworkFacts(caller, e), closureFrameworkFacts(decoy),
				closureFrameworkFacts(tc.alternate), closureFrameworkFacts(unrelated)}
			rules := RebuildRelationClosureRules(selection, nil) // checked no variant in this fixture
			snap := sealFrameworkClosure(t, rules, facts...)
			requireFrameworkClosure(t, snap, caller, "python")
			requireFrameworkClosure(t, snap, tc.alternate, "python")
			requireFrameworkClosure(t, snap, unrelated, "")
		})
	}
}

func TestRebuildRelationClosureNpmPackageRetry(t *testing.T) {
	selection, err := NewFrameworkSynthesizerSelection(nil)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, want string
		rewrite    bool
	}{
		{name: "actual npm rewrite", want: "python", rewrite: true},
		{name: "same path in alias result without npm rewrite"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const spec, rewrite = "alias/sub/deep", "@scope/actual/sub/deep"
			caller := &graph.Node{ID: "app/main.ts", Name: "main.ts", FilePath: "app/main.ts", Kind: graph.KindFile, Language: "typescript"}
			decoy := closureFrameworkNode("foreign/decoy.py", "stub", "python", graph.KindPackage)
			decoy.QualName = "@scope/actual"
			e := &graph.Edge{From: caller.ID, To: "unresolved::import::" + spec, FilePath: caller.FilePath, Kind: graph.EdgeImports, Line: 1}
			rules := RebuildRelationClosureRules(selection, func(file, raw string) (RebuildRelationImportVariants, []string, bool, error) {
				require.Equal(t, caller.FilePath, file)
				require.Equal(t, spec, raw)
				variants := RebuildRelationImportVariants{Paths: []string{rewrite}}
				if tc.rewrite {
					variants.NpmRewrites = []string{rewrite}
				}
				return variants, nil, true, nil
			})
			snap := sealFrameworkClosure(t, rules, closureFrameworkFacts(caller, e), closureFrameworkFacts(decoy))
			requireFrameworkClosure(t, snap, caller, tc.want)
		})
	}
}
