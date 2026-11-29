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
		name, qual, want string
	}{
		{"directory", "pkg", "python"},
		{"unrelated held qualifier", "other", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caller := &graph.Node{ID: "app/main.ts", Name: "main.ts", FilePath: "app/main.ts", Kind: graph.KindFile, Language: "typescript"}
			decoy := closureFrameworkNode("foreign/decoy.py", "decoy", "python", graph.KindPackage)
			decoy.QualName = tc.qual
			alternate := &graph.Node{ID: "lib/pkg/index.ts", Name: "index.ts", FilePath: "lib/pkg/index.ts", Kind: graph.KindFile, Language: "typescript"}
			unrelated := closureFrameworkNode("other.ts", "Unrelated", "typescript", graph.KindFunction)
			e := &graph.Edge{From: caller.ID, To: "unresolved::import::pkg", FilePath: caller.FilePath, Kind: graph.EdgeImports, Line: 1}
			facts := []store_pebble.ParseFacts{closureFrameworkFacts(caller, e), closureFrameworkFacts(decoy),
				closureFrameworkFacts(alternate), closureFrameworkFacts(unrelated)}
			rules := RebuildRelationClosureRules(selection, nil) // checked no variant in this fixture
			snap := sealFrameworkClosure(t, rules, facts...)
			requireFrameworkClosure(t, snap, caller, tc.want)
			requireFrameworkClosure(t, snap, alternate, tc.want)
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

func TestRebuildRelationClosureNpmAlternate(t *testing.T) {
	selection, err := NewFrameworkSynthesizerSelection(nil)
	require.NoError(t, err)
	caller := guardClosureNode("", "app/main.ts", "main", "typescript", graph.KindFunction)
	decoy := closureFrameworkNode("foreign/decoy.py", "stub", "python", graph.KindPackage)
	decoy.QualName = "@scope/actual/sub/deep"
	prefix := closureFrameworkNode("package.ts", "package", "typescript", graph.KindPackage)
	prefix.QualName = "@scope/actual"
	unrelated := closureFrameworkNode("other.ts", "Other", "typescript", graph.KindFunction)
	const spec = "alias/sub/deep"
	e := &graph.Edge{From: caller.ID, To: "unresolved::import::" + spec, Kind: graph.EdgeImports, FilePath: caller.FilePath, Line: 1}
	rules := RebuildRelationClosureRules(selection, func(file, raw string) (RebuildRelationImportVariants, []string, bool, error) {
		require.Equal(t, caller.FilePath, file)
		require.Equal(t, spec, raw)
		return RebuildRelationImportVariants{Paths: []string{decoy.QualName}, NpmRewrites: []string{decoy.QualName}}, nil, true, nil
	})
	snap := sealFrameworkClosure(t, rules, closureFrameworkFacts(caller, e), closureFrameworkFacts(decoy), closureFrameworkFacts(prefix), closureFrameworkFacts(unrelated))
	requireFrameworkClosure(t, snap, caller, "python")
	requireFrameworkClosure(t, snap, prefix, "python")
	requireFrameworkClosure(t, snap, unrelated, "")
}

func TestRebuildRelationClosureUnprovedImportScope(t *testing.T) {
	selection, err := NewFrameworkSynthesizerSelection(nil)
	require.NoError(t, err)
	for _, tc := range []struct {
		file, goScope string
	}{
		{"held.vue", ""},
		{"held.ts", "vue"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			held := &graph.Node{ID: tc.file, Name: tc.file, FilePath: tc.file, Kind: graph.KindFile, Language: "vue"}
			a := &graph.Node{ID: "a.ts", Name: "a.ts", FilePath: "a.ts", Kind: graph.KindFile, Language: "typescript"}
			b := &graph.Node{ID: "b.go", Name: "b.go", FilePath: "b.go", Kind: graph.KindFile, Language: "go"}
			e := &graph.Edge{From: held.ID, To: "unresolved::import::pkg", Kind: graph.EdgeImports, FilePath: held.FilePath, Line: 1}
			rules := RebuildRelationClosureRules(selection, func(file, spec string) (RebuildRelationImportVariants, []string, bool, error) {
				require.Equal(t, tc.file, file)
				return RebuildRelationImportVariants{}, []string{"vue"}, false, nil
			})
			snap := sealFrameworkClosure(t, rules, closureFrameworkFacts(held, e), closureFrameworkFacts(a), closureFrameworkFacts(b))
			requireFrameworkClosure(t, snap, a, "vue")
			requireFrameworkClosure(t, snap, b, tc.goScope)
		})
	}
}

func TestRebuildRelationClosureMethodSet(t *testing.T) {
	selection, err := NewFrameworkSynthesizerSelection(nil)
	require.NoError(t, err)
	iface := closureFrameworkNode("contract.py", "Contract", "python", graph.KindInterface)
	iface.Meta = map[string]any{"methods": []string{"Run"}}
	method := closureFrameworkNode("method.go", "Run", "go", graph.KindMethod)
	typ := closureFrameworkNode("type.go", "Implementation", "go", graph.KindType)
	noRole := closureFrameworkNode("other.go", "Run", "go", graph.KindFunction)
	member := &graph.Edge{From: method.ID, To: typ.ID, Kind: graph.EdgeMemberOf, FilePath: method.FilePath, Line: 1}
	snap := sealFrameworkClosure(t, RebuildRelationClosureRules(selection, nil), closureFrameworkFacts(iface),
		closureFrameworkFacts(method, member), closureFrameworkFacts(typ), closureFrameworkFacts(noRole))
	requireFrameworkClosure(t, snap, method, "python")
	requireFrameworkClosure(t, snap, typ, "python")
	requireFrameworkClosure(t, snap, noRole, "")
}
