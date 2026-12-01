package indexer

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
	"github.com/zzet/gortex/internal/semantic"
)

// goTypesOutputV2 is the go-types provider at output version 2.
var goTypesOutputV2 = semantic.ProviderOutputVersion{Provider: "go-types", Languages: []string{"go"}, Version: 2}

// withProviderOutputVersions installs versions for one test and restores the
// previous set afterwards.
func withProviderOutputVersions(t *testing.T, versions ...semantic.ProviderOutputVersion) {
	t.Helper()
	previous := providerOutputVersions.Load()
	SetProviderOutputVersions(versions)
	t.Cleanup(func() { providerOutputVersions.Store(previous) })
}

// Given go-types at output version 2, when a stored snapshot records the
// provider key behind, without it, or at 2, then only the first two make Go
// stale, no reserved key is ever returned as a language, and a stored key the
// process does not version is ignored.
func TestProviderOutputVersionStaleLangs(t *testing.T) {
	withProviderOutputVersions(t, goTypesOutputV2)
	current := extractorVersionsSnapshot()
	require.Equal(t, 2, current["_provider:go-types"])
	require.Equal(t, []string{"go"}, staleLangsBetween(mapWith(current, "_provider:go-types", 1), current))
	require.Equal(t, []string{"go"}, staleLangsBetween(mapWithout(current, "_provider:go-types"), current), "a snapshot from before the key is baseline 1")
	require.Empty(t, staleLangsBetween(current, current))
	policyBehind := staleLangsBetween(mapWith(current, postExtractionPolicySnapshotKey, postExtractionPolicyVersion-1), current)
	require.Contains(t, policyBehind, "go")
	for _, lang := range policyBehind {
		require.False(t, isReservedVersionKey(lang), lang)
	}

	SetProviderOutputVersions(nil)
	require.NotContains(t, extractorVersionsSnapshot(), "_provider:go-types")
	require.Empty(t, staleLangsBetween(mapWith(extractorVersionsSnapshot(), "_provider:go-types", 1), extractorVersionsSnapshot()))
}

// Given go-types at output version 2, when Merkle salts and the checkout layer
// identity are computed, then every Go file's salt names the provider version,
// other languages keep their salt, and the layer identity differs from one
// without the provider, so worktree layers rebuild with new provider output.
func TestProviderOutputVersionSaltAndLayerIdentity(t *testing.T) {
	SetProviderOutputVersions(nil)
	t.Cleanup(func() { SetProviderOutputVersions(nil) })
	goSalt, tsSalt, without := merkleSaltFor("pkg/model.go"), merkleSaltFor("web/app.ts"), extractorVersionsFingerprint()
	withProviderOutputVersions(t, goTypesOutputV2)
	require.Equal(t, goSalt+"|_provider:go-types@2", merkleSaltFor("pkg/model.go"))
	require.Equal(t, tsSalt, merkleSaltFor("web/app.ts"))
	require.NotEqual(t, without, extractorVersionsFingerprint())
	withProviderOutputVersions(t, semantic.ProviderOutputVersion{Provider: "go-types", Languages: []string{"go"}, Version: 1})
	require.Equal(t, goSalt, merkleSaltFor("pkg/model.go"), "version 1 is the baseline and carries no salt")
}

func mapWith(m map[string]int, key string, value int) map[string]int {
	out := make(map[string]int, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	out[key] = value
	return out
}

func mapWithout(m map[string]int, key string) map[string]int {
	out := mapWith(m, key, 0)
	delete(out, key)
	return out
}

const providerOutputFixtureA = "package fixture\n\nfunc A() int {\n\treturn B()\n}\n"

const providerOutputFixtureB = "package fixture\n\nfunc B() int { return 1 }\n"

// providerOutputFixture indexes a.go and b.go with go-types at output version
// 2, then resets the run flags, as a restart of the same binary would see them.
func providerOutputFixture(t *testing.T, files map[string]string) (*Indexer, *indexStateStore, string) {
	t.Helper()
	return providerOutputFixtureWith(t, files, false, goTypesOutputV2)
}

// providerOutputFixtureWith is providerOutputFixture with the change detection
// mode and the provider versions the index is built with.
func providerOutputFixtureWith(t *testing.T, files map[string]string, merkle bool, versions ...semantic.ProviderOutputVersion) (*Indexer, *indexStateStore, string) {
	t.Helper()
	withProviderOutputVersions(t, versions...)
	dir := t.TempDir()
	for name, content := range files {
		writeFile(t, filepath.Join(dir, name), content)
	}
	store := &indexStateStore{Store: graph.New()}
	reg := parser.NewRegistry()
	reg.Register(languages.NewGoExtractor())
	reg.Register(languages.NewCSharpExtractor())
	idx := New(store, reg, config.IndexConfig{Workers: 1, Merkle: merkle}, zap.NewNop())
	idx.search = search.NewNull()
	idx.SetRootPath(dir)
	_, err := idx.IndexCtx(testCtx(), dir)
	require.NoError(t, err)
	var stamped map[string]int
	require.NoError(t, json.Unmarshal([]byte(store.st.ExtractorVersions), &stamped))
	if len(versions) > 0 {
		require.Equal(t, versions[0].Version, stamped["_provider:go-types"], "a full index stamps the provider version")
	}
	idx.fullReindexed.Store(false)
	idx.reparsedThisRun.Store(false)
	return idx, store, dir
}

// Given a repository indexed by this binary, when the stored provider version
// is behind, missing (today's binary) or current, then the warm reconcile
// restages every Go file and forces the next pass only for the first two, and
// re-stamps the version so a second reconcile restages nothing.
func TestProviderOutputVersionRestagesGoOnce(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stored  map[string]int
		drop    []string
		restage int
	}{
		{name: "behind", stored: map[string]int{"_provider:go-types": 1}, restage: 2},
		{name: "missing", drop: []string{"_provider:go-types"}, restage: 2},
		{name: "current", restage: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx, store, dir := providerOutputFixture(t, map[string]string{"a.go": providerOutputFixtureA, "b.go": providerOutputFixtureB})
			store.st.ExtractorVersions = snapshotJSON(t, tc.stored, tc.drop...)
			res, err := idx.incrementalReindexPathsMode(dir, nil, incrementalPathMode{detectDeletions: true})
			require.NoError(t, err)
			require.Equal(t, tc.restage, res.StaleFileCount)
			require.Equal(t, tc.restage > 0, idx.reparsedThisRun.Load(), "a restage forces the next provider pass past its marker")
			var restamped map[string]int
			require.NoError(t, json.Unmarshal([]byte(store.st.ExtractorVersions), &restamped))
			require.Equal(t, 2, restamped["_provider:go-types"])
			res, err = idx.incrementalReindexPathsMode(dir, nil, incrementalPathMode{detectDeletions: true})
			require.NoError(t, err)
			require.Zero(t, res.StaleFileCount, "no second restage after the cleanup")
		})
	}
}

// Given a confirmed heuristic call, a stale edge go-types added and another
// provider's edge, when the provider version changes, then the restage brings
// the call back with its extractor origin and no confirmation, drops the stale
// provider edge, and drops the other provider's edge for the forced pass to
// make again.
func TestProviderOutputVersionCleanupRestoresHeuristicEdges(t *testing.T) {
	idx, store, dir := providerOutputFixture(t, map[string]string{"a.go": providerOutputFixtureA, "b.go": providerOutputFixtureB})
	call := providerOutputCall(t, store)
	origin, confidence, label := call.Origin, call.Confidence, call.ConfidenceLabel
	semantic.ConfirmEdge(call, "go-types")
	require.Equal(t, "go-types", call.Meta["semantic_source"])
	stale := semantic.NewSemanticEdge(call.From, "ext::go:example.com/old::B", graph.EdgeCalls, call.FilePath, call.Line, "go-types")
	other := semantic.NewSemanticEdge(call.From, call.To, graph.EdgeReferences, call.FilePath, call.Line, "scip-go")
	store.AddBatch(nil, []*graph.Edge{stale, other})
	store.st.ExtractorVersions = snapshotJSON(t, map[string]int{"_provider:go-types": 1})
	otherEdges := func() int {
		n := 0
		for _, e := range store.GetOutEdges(call.From) {
			if e.Meta["semantic_source"] == "scip-go" {
				n++
			}
		}
		return n
	}
	// The other provider's pass records whether its edge was dropped before
	// it makes the edge again.
	evicted := false
	provider := &deferredLanguageProvider{language: "go", hook: func() {
		evicted = otherEdges() == 0
		store.AddEdge(other)
	}}
	mgr := semantic.NewManager(semantic.Config{Enabled: true, EnrichOnWatch: true}, zap.NewNop())
	t.Cleanup(func() { _ = mgr.Close() })
	mgr.RegisterProvider(provider)
	idx.SetSemanticManager(mgr)

	res, err := idx.incrementalReindexPathsMode(dir, nil, incrementalPathMode{detectDeletions: true})
	require.NoError(t, err)
	require.Equal(t, 2, res.StaleFileCount)
	require.True(t, idx.reparsedThisRun.Load())
	restored := providerOutputCall(t, store)
	require.Equal(t, []any{origin, confidence, label}, []any{restored.Origin, restored.Confidence, restored.ConfidenceLabel})
	require.NotContains(t, restored.Meta, "semantic_source")
	require.NotContains(t, restored.Meta, "confirmed_from_origin")
	for _, e := range store.GetOutEdges(call.From) {
		require.NotEqual(t, stale.To, e.To, "the stale provider edge is gone")
	}
	if provider.calls == 0 {
		require.True(t, idx.pendingEnrich.Load(), "the restage armed the deferred pass")
		idx.runDeferredEnrich()
	}
	require.Positive(t, provider.calls)
	require.True(t, evicted, "the other provider's edge was dropped by the restage")
	require.Equal(t, 1, otherEdges(), "and made again by its pass")
}

// providerOutputCall returns the heuristic call edge from A to B.
func providerOutputCall(t *testing.T, store graph.Store) *graph.Edge {
	t.Helper()
	nodes := store.FindNodesByName("A")
	require.Len(t, nodes, 1)
	var calls []*graph.Edge
	for _, e := range store.GetOutEdges(nodes[0].ID) {
		if e.Kind == graph.EdgeCalls && strings.HasSuffix(e.To, "::B") {
			calls = append(calls, e)
		}
	}
	require.Len(t, calls, 1)
	return calls[0]
}

// Given a repository with no Go file, or a store without durable index state,
// when the provider version changes, then nothing restages.
func TestProviderOutputVersionLeavesOtherReposAlone(t *testing.T) {
	t.Run("no_go", func(t *testing.T) {
		idx, store, dir := providerOutputFixture(t, map[string]string{"W.cs": csVisCrate})
		store.st.ExtractorVersions = snapshotJSON(t, map[string]int{"_provider:go-types": 1})
		res, err := idx.incrementalReindexPathsMode(dir, nil, incrementalPathMode{detectDeletions: true})
		require.NoError(t, err)
		require.Zero(t, res.StaleFileCount)
		require.False(t, idx.reparsedThisRun.Load())
	})
	t.Run("in_memory", func(t *testing.T) {
		withProviderOutputVersions(t, goTypesOutputV2)
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "a.go"), providerOutputFixtureA)
		reg := parser.NewRegistry()
		reg.Register(languages.NewGoExtractor())
		idx := New(graph.New(), reg, config.IndexConfig{Workers: 1}, zap.NewNop())
		idx.search = search.NewNull()
		idx.SetRootPath(dir)
		_, err := idx.IndexCtx(testCtx(), dir)
		require.NoError(t, err)
		require.Nil(t, idx.extractorVersionStaleLangSet())
		res, err := idx.incrementalReindexPathsMode(dir, nil, incrementalPathMode{detectDeletions: true})
		require.NoError(t, err)
		require.Zero(t, res.StaleFileCount)
	})
}

// Given a restage whose deferred pass comes back partial, when the repository
// reconciles again, then it restages nothing and the pass stays armed for the
// files it did not finish.
func TestProviderOutputVersionPartialPassRearmsWithoutRestage(t *testing.T) {
	idx, store, dir := providerOutputFixture(t, map[string]string{"a.go": providerOutputFixtureA, "b.go": providerOutputFixtureB})
	provider := &deferredLanguageProvider{language: "go", partial: true}
	mgr := semantic.NewManager(semantic.Config{Enabled: true, EnrichOnWatch: true}, zap.NewNop())
	t.Cleanup(func() { _ = mgr.Close() })
	mgr.RegisterProvider(provider)
	idx.SetSemanticManager(mgr)
	store.st.ExtractorVersions = snapshotJSON(t, map[string]int{"_provider:go-types": 1})
	res, err := idx.incrementalReindexPathsMode(dir, nil, incrementalPathMode{detectDeletions: true})
	require.NoError(t, err)
	require.Equal(t, 2, res.StaleFileCount)
	idx.runDeferredEnrich()
	require.Positive(t, provider.calls)
	require.True(t, idx.pendingEnrich.Load(), "a partial pass leaves its files pending")
	res, err = idx.incrementalReindexPathsMode(dir, nil, incrementalPathMode{detectDeletions: true})
	require.NoError(t, err)
	require.Zero(t, res.StaleFileCount, "the version was re-stamped: no second restage")
	require.True(t, idx.MaybeSeedPendingEnrich())
}

// Given a Merkle-mode repository indexed by a binary without the provider
// version, when the new binary reconciles, then the salt change and the missing
// key restage every Go file once with its provider output dropped, and a
// second reconcile restages nothing.
func TestProviderOutputVersionMerkleRestagesGoOnce(t *testing.T) {
	idx, store, dir := providerOutputFixtureWith(t, map[string]string{"a.go": providerOutputFixtureA, "b.go": providerOutputFixtureB}, true)
	call := providerOutputCall(t, store)
	semantic.ConfirmEdge(call, "go-types")
	SetProviderOutputVersions([]semantic.ProviderOutputVersion{goTypesOutputV2})
	res, err := idx.incrementalReindexPathsMode(dir, nil, incrementalPathMode{detectDeletions: true})
	require.NoError(t, err)
	require.Equal(t, 2, res.StaleFileCount)
	require.True(t, idx.reparsedThisRun.Load())
	require.NotContains(t, providerOutputCall(t, store).Meta, "semantic_source", "the restage dropped the provider's confirmation")
	var restamped map[string]int
	require.NoError(t, json.Unmarshal([]byte(store.st.ExtractorVersions), &restamped))
	require.Equal(t, 2, restamped["_provider:go-types"])
	res, err = idx.incrementalReindexPathsMode(dir, nil, incrementalPathMode{detectDeletions: true})
	require.NoError(t, err)
	require.Zero(t, res.StaleFileCount, "no second restage after the cleanup")
}
