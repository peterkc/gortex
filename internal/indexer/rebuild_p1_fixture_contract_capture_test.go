package indexer

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/excludes"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

// Check the detached capture predicate independently of publication, including
// the question path which a literal-only Python route would not exercise.
func TestRebuildFixtureContractAnchor(t *testing.T) {
	for _, tc := range []struct {
		name, path                  string
		kind                        graph.NodeKind
		marker                      any
		wrongID, wrongPath, skipped bool
		want                        bool
	}{
		{name: "ordinary file", path: "route.go", kind: graph.KindFile, want: true},
		{name: "canonical fixture", path: "testdata/route.go", kind: graph.KindFixture, marker: true, want: true},
		{name: "missing marker", path: "testdata/route.go", kind: graph.KindFixture},
		{name: "false marker", path: "testdata/route.go", kind: graph.KindFixture, marker: false},
		{name: "string marker", path: "testdata/route.go", kind: graph.KindFixture, marker: "true"},
		{name: "nonfixture path", path: "route.go", kind: graph.KindFixture, marker: true},
		{name: "wrong ID", path: "testdata/route.go", kind: graph.KindFixture, marker: true, wrongID: true},
		{name: "wrong owner path", path: "testdata/route.go", kind: graph.KindFixture, marker: true, wrongPath: true},
		{name: "skipped fixture", path: "testdata/route.go", kind: graph.KindFixture, marker: true, skipped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx := newTestIndexer(graph.New())
			t.Cleanup(idx.Close)
			src := []byte("package app\nfunc Register(r Router) { r.GET(Route, Handle) }\n")
			result, err := languages.NewGoExtractor().Extract(tc.path, src)
			require.NoError(t, err)
			defer result.ReleaseTree()
			require.NotEmpty(t, result.Nodes)
			anchor := result.Nodes[0]
			require.Equal(t, graph.KindFile, anchor.Kind)
			require.Equal(t, tc.path, anchor.ID)
			anchor.Kind = tc.kind
			if tc.marker != nil {
				anchor.Meta = map[string]any{"fixture": tc.marker}
			}
			if tc.wrongID {
				anchor.ID += "::decl"
			}
			if tc.wrongPath {
				anchor.FilePath = "testdata/other.go"
			}
			facts, err := idx.captureRebuildContractFacts(t.Context(), tc.path, "go", src, src, result, tc.skipped)
			require.NoError(t, err)
			require.Empty(t, facts.Records)
			if tc.want {
				require.Len(t, facts.Questions, 1, "canonical owner must capture the deferred route question")
				require.Equal(t, []contracts.EndpointTerm{{Name: "Route"}}, facts.Questions[0].Expression.Terms)
				require.Equal(t, tc.path, facts.Questions[0].Record.FilePath)
			} else {
				require.Empty(t, facts.Questions)
			}
		})
	}
}

// The real staged worker consumes the sealed P1 fixture. Check the complete
// actual O family after close/reopen; there is no Product encoder in the want.
func TestRebuildP1HeldFixtureOmissions(t *testing.T) {
	for _, profile := range []store_pebble.Profile{store_pebble.FullProfile, store_pebble.DefaultProfile} {
		t.Run(string(profile), func(t *testing.T) {
			head, dir := buildP1StorageHead(t, p1StorageV1, profile, nil)
			require.NoError(t, head.Close())
			reopened, err := store_pebble.OpenHead(dir, p1StorageIncarnation(p1StorageV1, profile), profile)
			require.NoError(t, err)
			func() {
				defer func() { require.NoError(t, reopened.Close()) }()
				s := reopened.OpenSnapshot()
				defer func() { require.NoError(t, s.Close()) }()
				w, err := s.Publication()
				require.NoError(t, err)
				require.Equal(t, store_pebble.StageSearch, w.Stage)
				require.NotNil(t, w.Contracts)
				require.EqualValues(t, 2, w.Contracts.OmittedRecords, "held literal route and its one omitted shape")
				require.Nil(t, s.GetNode("http::POST::/partial"))
				shapes, err := s.ContractShapesContext(t.Context(), []string{"testdata/held.py::Payload"})
				require.NoError(t, err)
				require.Empty(t, shapes)
				affected := contracts.ReadScope{FilePaths: []string{"testdata/held.py"}, Types: []contracts.ContractType{contracts.ContractHTTP}, ContractIDs: []string{"http::POST::/partial"}}
				partial, err := s.ContractCoverageContext(t.Context(), affected, false)
				require.NoError(t, err)
				require.True(t, partial)
				partial, err = s.ContractCoverageContext(t.Context(), affected, true)
				require.ErrorIs(t, err, contracts.ErrContractCoverageIncomplete)
				require.True(t, partial)
				for _, scope := range []contracts.ReadScope{
					{FilePaths: []string{"handler.go"}},
					{FilePaths: []string{"testdata/held.py"}, Types: []contracts.ContractType{contracts.ContractGRPC}},
					{RepoPrefixes: []string{"other"}, FilePaths: []string{"testdata/held.py"}},
				} {
					partial, err := s.ContractCoverageContext(t.Context(), scope, true)
					require.NoError(t, err)
					require.False(t, partial)
				}
				require.NoError(t, s.ReadError())
			}()

			db, err := pebble.Open(dir, &pebble.Options{ReadOnly: true})
			require.NoError(t, err)
			defer func() { require.NoError(t, db.Close()) }()
			it, err := db.NewIterWithContext(t.Context(), &pebble.IterOptions{LowerBound: []byte{'O'}, UpperBound: []byte{'P'}})
			require.NoError(t, err)
			defer func() { require.NoError(t, it.Close()) }()
			var rows []string
			for ok := it.First(); ok; ok = it.Next() {
				value, err := it.ValueAndErr()
				require.NoError(t, err)
				rows = append(rows, hex.EncodeToString(it.Key())+":"+hex.EncodeToString(value))
			}
			require.NoError(t, it.Error())
			// Empty repo, held file, http, empty final-ID wildcard, then the
			// primary and derived digests. The format byte is 01 in both.
			require.Equal(t, []string{
				"4f000074657374646174612f68656c642e707900006874747000000000871f7283c2d59cf3699168e60aeee3286c7a8fef58eacdee710d4eb8f5387ad5:01",
				"4f000074657374646174612f68656c642e707900006874747000000000ce862ba27a8905b5f510b9488e2158449c455b61f29ec228087844d16dde6864:01",
			}, rows, "entire published omission family, ordered")
		})
	}
}

// The managed native fixture-owner test publishes this same route from a
// KindFixture file. Check the staged supported path without any held input.
func TestRebuildSupportedFixtureContractPublication(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the staged worker refuses Windows publication before starting a build")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	root, src := rebuildInputFixture(t)
	const path = "testdata/endpoint.go"
	const route = "http::GET::/fixture-owner"
	const owner = "testdata/endpoint.go::serve"
	writeFile(t, filepath.Join(root, "go.mod"), "module example.org/fixture\n")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "testdata"), 0o700))
	writeFile(t, filepath.Join(root, path), "package fixture\nfunc register(router *Router) { router.GET(\"/fixture-owner\", serve) }\nfunc serve() {}\n")
	cfg := config.Default().Index
	modules, clones := false, false
	cfg.Coverage.Modules.Enabled = &modules
	cfg.Coverage.Clones.Enabled = &clones
	cfg.SkipUntrackedAssets = false
	require.True(t, cfg.Coverage.IsEnabled("fixtures"))
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	idx := New(graph.New(), reg, cfg, zap.NewNop())
	t.Cleanup(idx.Close)
	const profile = store_pebble.FullProfile
	const incarnation = "0198abcd-0123-7abc-8def-000000000006"
	req := rebuildBuildRequest{
		Root: root, Incarnation: incarnation,
		ParseDir: t.TempDir(), ParseLimit: 1 << 20,
		Policy: freezeRebuildParsePolicy(root, cfg), Recipes: map[string]rebuildDigest{"go": {1}},
		Bounds:  rebuildTransformBounds{CaptureBytes: 1024, FileBytes: 64 << 10},
		Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{2}, Profile: profile, Stage: store_pebble.StageManifest},
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("GORTEX_TEST_REBUILD_BUILD_CHILD", "1")
	t.Setenv("GORTEX_SYNTH_EXTERNAL_CALLS", "0")
	t.Setenv("GORTEX_RESOLVE_FROM_RECONCILE", "")
	dir := filepath.Join(t.TempDir(), "head")
	head, err := store_pebble.OpenHead(dir, incarnation, profile)
	require.NoError(t, err)
	var cut *store_pebble.Snapshot
	defer func() {
		if cut != nil {
			require.NoError(t, cut.Close())
		}
		if head != nil {
			require.NoError(t, head.Close())
		}
	}()
	err = idx.runRebuildCheckout(ctx, src, req, excludes.New(nil), false,
		exe, []string{"-test.run=^TestRebuildBuildChildEntry$", "--"}, t.TempDir(), dir,
		func(ctx context.Context, offer store_pebble.StageTables) error {
			if _, err := head.PublishStage(ctx, offer); err != nil {
				return err
			}
			if offer.Witness.Stage == store_pebble.StageContracts {
				cut = head.OpenSnapshot()
			}
			return nil
		})
	require.NoError(t, err)
	require.NotNil(t, cut, "worker offered Contracts")
	check := func(t *testing.T, snap *store_pebble.Snapshot, stage store_pebble.Stage) {
		t.Helper()
		w, err := snap.Publication()
		require.NoError(t, err)
		require.Equal(t, stage, w.Stage)
		require.NotNil(t, w.Relations)
		require.Empty(t, w.Relations.DeferredLanguages, "supported Go input is not held")
		fixture := snap.GetNode(path)
		require.NotNil(t, fixture)
		require.Equal(t, graph.KindFixture, fixture.Kind)
		require.Equal(t, path, fixture.FilePath)
		require.Equal(t, true, fixture.Meta["fixture"])
		require.NotNil(t, snap.GetNode(owner))
		n := snap.GetNode(route)
		require.NotNil(t, n, "supported fixture route must be published")
		require.Equal(t, graph.KindContract, n.Kind)
		require.Equal(t, path, n.FilePath)
		require.Equal(t, owner, n.Meta["symbol_id"])
		var providers []graph.EdgeIdentity
		for _, edge := range snap.GetInEdges(route) {
			if edge.Kind == graph.EdgeProvides {
				providers = append(providers, graph.EdgeIdentityFor(edge))
			}
		}
		require.Equal(t, []graph.EdgeIdentity{{From: owner, To: route, Kind: graph.EdgeProvides, FilePath: path, Line: 2}}, providers)
		require.NoError(t, snap.ReadError())
	}
	t.Run("contracts", func(t *testing.T) { check(t, cut, store_pebble.StageContracts) })
	require.NoError(t, cut.Close())
	cut = nil
	require.NoError(t, head.Close())
	head = nil
	reopened, err := store_pebble.OpenHead(dir, incarnation, profile)
	require.NoError(t, err)
	defer func() { require.NoError(t, reopened.Close()) }()
	snap := reopened.OpenSnapshot()
	defer func() { require.NoError(t, snap.Close()) }()
	t.Run("reopened", func(t *testing.T) { check(t, snap, store_pebble.StageSearch) })
}
