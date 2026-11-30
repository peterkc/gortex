package goanalysis

import (
	"fmt"
	"go/types"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/packages"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/semantic"
)

// enrichOffline runs EnrichRepo on a module fixture offline: no proxy, an
// empty module cache, and -mod=mod, so a module no requirement provides is a
// load error rather than a vendor or read-only refusal.
func enrichOffline(t *testing.T, root string, nodes []*graph.Node, edges []*graph.Edge) *semantic.EnrichResult {
	t.Helper()
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOFLAGS", "-mod=mod")
	t.Setenv("GOMODCACHE", t.TempDir())
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	store.AddBatch(nodes, edges)
	provider := newTestProvider(t)
	t.Cleanup(func() { require.NoError(t, provider.Close()) })
	res, err := provider.EnrichRepo(store, "", root)
	require.NoError(t, err)
	return res
}

// A package whose import no required module provides fails to load. The
// pass still enriches the package that loaded, but it reports itself
// degraded, naming the failed package and the counts.
func TestEnrichDegradedOnPackageLoadErrors(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/broken")
	writeFile(t, root, "a/a.go", "package a\n\nimport \"example.com/missing/pkg\"\n\nfunc A() { pkg.Do() }\n")
	writeFile(t, root, "b/b.go", "package b\n\nfunc B() {\n\tC()\n}\n\nfunc C() {}\n")

	res := enrichOffline(t, root, []*graph.Node{
		{ID: "b/b.go::B", Kind: graph.KindFunction, Name: "B", FilePath: "b/b.go", StartLine: 3, EndLine: 5, Language: "go"},
		{ID: "b/b.go::C", Kind: graph.KindFunction, Name: "C", FilePath: "b/b.go", StartLine: 7, EndLine: 7, Language: "go"},
		{ID: "b/b.go", Kind: graph.KindFile, Name: "b.go", FilePath: "b/b.go", Language: "go"},
	}, []*graph.Edge{{
		From: "b/b.go::B", To: "unresolved::C", Kind: graph.EdgeCalls,
		FilePath: "b/b.go", Line: 4, Confidence: 0.25, ConfidenceLabel: "HEURISTIC",
	}})

	require.True(t, res.Degraded, "a pass with packages that failed to load must report degraded")
	require.Contains(t, res.DegradedReason, "go/packages: 1 of 2 packages failed to load (example.com/broken/a): ")
	require.Contains(t, res.DegradedReason, "example.com/missing/pkg")
	require.Contains(t, res.DegradedReason, "): a/a.go:3:8: ", "the first error's position is relative to the repository root")
	require.NotContains(t, res.DegradedReason, root)
	require.Positive(t, res.EdgesConfirmed+res.EdgesAdded, "the loadable package's call must still land")
}

// Soft type errors (an unused import) leave a load whole; a hard type error
// in user code (an undefined name) does not.
func TestEnrichDegradedOnlyOnHardTypeErrors(t *testing.T) {
	for _, tc := range []struct {
		name, src string
		degraded  bool
	}{
		{"unused import", "package soft\n\nimport \"fmt\"\n\nfunc F() {}\n", false},
		{"undefined name", "package soft\n\nfunc F() { undefinedName() }\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := resolvedTempDir(t)
			writeGoMod(t, root, "example.com/soft")
			writeFile(t, root, "f.go", tc.src)
			res := enrichOffline(t, root, nil, nil)
			require.Equal(t, tc.degraded, res.Degraded, res.DegradedReason)
			if tc.degraded {
				require.Contains(t, res.DegradedReason, "1 of 1 packages failed to load (example.com/soft): ")
				require.Contains(t, res.DegradedReason, "undefinedName")
			}
		})
	}
}

// The reason names at most five failed packages, sorted, and says more
// failed.
func TestEnrichDegradedReasonCapsFailedPackages(t *testing.T) {
	root := resolvedTempDir(t)
	writeGoMod(t, root, "example.com/many")
	writeFile(t, root, "main.go", "package many\n")
	store, err := store_sqlite.Open(filepath.Join(t.TempDir(), "graph.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	provider := newTestProvider(t)
	t.Cleanup(func() { require.NoError(t, provider.Close()) })
	provider.packagesLoad = func(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
		var pkgs []*packages.Package
		for _, n := range []int{7, 3, 6, 1, 5, 2, 4} {
			path := fmt.Sprintf("example.com/many/p%d", n)
			pkgs = append(pkgs, &packages.Package{ID: path, PkgPath: path, TypesInfo: &types.Info{}, Errors: []packages.Error{{Pos: path + ".go:1:1", Msg: "canned", Kind: packages.ListError}}})
		}
		return append(pkgs, &packages.Package{ID: "example.com/many", PkgPath: "example.com/many", TypesInfo: &types.Info{}}), nil
	}

	res, err := provider.EnrichRepo(store, "", root)
	require.NoError(t, err)
	require.True(t, res.Degraded)
	require.Equal(t, "go/packages: 7 of 8 packages failed to load (example.com/many/p1, example.com/many/p2, example.com/many/p3, example.com/many/p4, example.com/many/p5, ...): example.com/many/p7.go:1:1: canned; compiler links in their files may be missing", res.DegradedReason)
}
