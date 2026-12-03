package indexer

import (
	"context"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/excludes"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

//go:embed testdata/rebuild_p1_storage
var p1StorageInputs embed.FS

const (
	p1StorageFixtureRoot = "testdata/rebuild_p1_storage"
	p1Alpha              = "a.go::AlphaNeedleNeedle"
	p1Peer               = "a.go::BetaNeedle"
	p1Local              = "a.go::AlphaNeedleNeedle::localMarker"
	p1Gone               = "gone.go::DepartedQuill"
	p1HeldFile           = "testdata/held.py"
	p1Held               = p1HeldFile + "::partial"
)

type p1StorageRevision uint8

const (
	p1StorageV0 p1StorageRevision = iota
	p1StorageV1
)

var p1StorageStages = [...]store_pebble.Stage{
	store_pebble.StageManifest, store_pebble.StageFileGraph, store_pebble.StageRelations,
	store_pebble.StageContracts, store_pebble.StageDerived, store_pebble.StageSearch,
}

func p1StorageAdmitted(revision p1StorageRevision) []string {
	if revision == p1StorageV0 {
		return []string{"a.go", "control.ts", "gone.go", "handler.go", "observer.ts", "routes.go"}
	}
	return []string{"a.go", "control.ts", "handler.go", "observer.ts", "routes.go", p1HeldFile}
}

func p1StorageIncarnation(revision p1StorageRevision, profile store_pebble.Profile) string {
	n := 1 + 2*int(revision)
	if profile == store_pebble.DefaultProfile {
		n++
	}
	return fmt.Sprintf("0198abcd-0123-7abc-8def-%012d", n)
}

func p1StorageSource(t testing.TB, revision p1StorageRevision, path string) []byte {
	t.Helper()
	dir := "common"
	switch path {
	case "a.go", "gone.go", p1HeldFile:
		dir = fmt.Sprintf("v%d", revision)
	}
	embeddedPath := path
	if path == "go.mod" {
		// The embed walker skips directories containing a nested go.mod.
		embeddedPath = "go.mod.txt"
	}
	raw, err := p1StorageInputs.ReadFile(p1StorageFixtureRoot + "/" + dir + "/" + embeddedPath)
	require.NoError(t, err)
	return raw
}

// p1StorageSeed returns fresh producer inputs. It is not the expected-value
// source for either comparison. Keep the repeated offers in one checked file
// receipt: the worker refuses cross-receipt edge collisions before raw replay.
func p1StorageSeed(path string, raw []byte, revision p1StorageRevision) store_pebble.ParseFacts {
	file := &graph.Node{ID: path, Name: path, FilePath: path, Kind: graph.KindFile, Language: "go"}
	file.Meta = map[string]any{store_pebble.RebuildGoBuiltinScopeReceiptMeta: "p"}
	facts := store_pebble.ParseFacts{EffectiveLanguage: "go", Nodes: []*graph.Node{file}}
	ref := func(from, to string, line int) *graph.Edge {
		return &graph.Edge{From: from, To: to, Kind: graph.EdgeReferences, FilePath: path, Line: line}
	}
	if path == "a.go" {
		mark := 7
		if revision == p1StorageV1 {
			mark = 8
		}
		words := []uint64{1, 3, 5, 7, 11, 13, 17, 19}
		facts.Nodes = append(facts.Nodes,
			&graph.Node{ID: p1Alpha, Name: "AlphaNeedleNeedle", FilePath: path, Kind: graph.KindFunction, Language: "go", StartLine: 3, EndLine: 6,
				Meta: map[string]any{"revision_marker": mark, "clone_tokens": 80, "clone_shingles": words}},
			&graph.Node{ID: p1Peer, Name: "BetaNeedle", FilePath: path, Kind: graph.KindFunction, Language: "go", StartLine: 8, EndLine: 8},
			&graph.Node{ID: p1Local, Name: "localMarker", FilePath: path, Kind: graph.KindLocal, Language: "go", StartLine: 4, EndLine: 4},
		)
		facts.Shingles = map[string][]uint64{p1Alpha: words}
		first := ref(p1Alpha, p1Peer, 4)
		first.Confidence = math.Float64frombits(0x3fe0000000000001)
		first.Meta = map[string]any{"payload": map[string]any{
			"integer": int(7), "signed": int64(7), "unsigned": uint64(7), "float": float64(7),
			"text": "7", "bool": false, "null": nil, "list": []any{"start", map[string]any{"number": int(9)}},
		}}
		last := *first
		last.Confidence = math.Float64frombits(0x3fe0000000000002)
		last.Meta = map[string]any{"payload": map[string]any{"integer": "loser"}}
		contains := ref(path, p1Alpha, 3)
		contains.Kind = graph.EdgeContains
		facts.Edges = []*graph.Edge{first, &last, ref(p1Alpha, p1Peer, 5), ref(p1Alpha, p1Local, 4), contains}
		if revision == p1StorageV1 {
			facts.Edges = append(facts.Edges, ref(p1Alpha, p1Held, 5))
		}
	} else {
		facts.Nodes = append(facts.Nodes, &graph.Node{ID: p1Gone, Name: "DepartedQuill", FilePath: path,
			Kind: graph.KindFunction, Language: "go", StartLine: 3, EndLine: 3})
		facts.Edges = []*graph.Edge{ref(p1Gone, p1Alpha, 3)}
	}
	content := blake3.Sum256(raw)
	facts.File = graph.FileMetaRow{FilePath: path, ContentHash: hex.EncodeToString(content[:]), Size: len(raw), NodeCount: len(facts.Nodes)}
	return facts
}

// The callback runs just after ingest, before the worker receives its ACK.
// It may read the head or take a checkpoint. It owns any snapshot it opens.
type p1StorageCut func(context.Context, *store_pebble.Head, store_pebble.StageTables, store_pebble.HeadDigest) error

// buildP1StorageHead returns the open head and its test-owned path. The caller
// closes the head after closing any retained snapshots and may then reopen it.
func buildP1StorageHead(t *testing.T, revision p1StorageRevision, profile store_pebble.Profile, observe p1StorageCut) (*store_pebble.Head, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the staged worker refuses Windows publication before starting a build")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	root, src := rebuildInputFixture(t)
	admitted := p1StorageAdmitted(revision)
	for _, path := range append([]string{"go.mod"}, admitted...) {
		target := filepath.Join(root, filepath.FromSlash(path))
		require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o700))
		require.NoError(t, os.WriteFile(target, p1StorageSource(t, revision, path), 0o600))
	}

	cfg := config.Default().Index
	modules, clones := false, false
	// Only the seeded checked body belongs to the clone corpus.
	cfg.Coverage.Modules.Enabled = &modules
	cfg.Coverage.Clones.Enabled = &clones
	cfg.Coverage.Clones.Threshold = 0.95
	cfg.SkipUntrackedAssets = false
	require.True(t, cfg.Coverage.IsEnabled("fixtures"))
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	idx := New(graph.New(), reg, cfg, zap.NewNop())
	t.Cleanup(idx.Close)
	req := rebuildBuildRequest{
		Root: root, Incarnation: p1StorageIncarnation(revision, profile),
		ParseDir: t.TempDir(), ParseLimit: 1 << 20,
		Policy: freezeRebuildParsePolicy(root, cfg), Recipes: map[string]rebuildDigest{"go": {1}, "python": {2}, "typescript": {3}},
		Bounds:  rebuildTransformBounds{CaptureBytes: 1024, FileBytes: 64 << 10},
		Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{2}, Profile: profile, Stage: store_pebble.StageManifest},
	}
	idx.installRebuildParsePolicy(req.Policy)
	store := rebuildParseStore{dir: req.ParseDir, limit: req.ParseLimit}
	keys := make(map[string]rebuildDigest, len(admitted))
	for _, path := range admitted {
		lang := "go"
		switch path {
		case p1HeldFile:
			lang = "python"
		case "control.ts", "observer.ts":
			lang = "typescript"
		}
		in, raw, err := readRebuildInput(ctx, src, path, lang, int64(req.Bounds.FileBytes))
		require.NoError(t, err)
		key := in.parseKey(idx.rebuildExtractorRecipe(req.Recipes[lang], in))
		keys[path] = key
		switch path {
		case "a.go", "gone.go":
			payload := encodeRebuildTestParseFacts(t, p1StorageSeed(path, raw, revision))
			require.NoError(t, store.write(key, payload))
		case "control.ts", "observer.ts":
			// Only the callable enters the cross-language observer cohort.
			name, kind := "CoverageAnchor", graph.KindConstant
			if path == "observer.ts" {
				name, kind = "ObserverProbe", graph.KindFunction
			}
			facts := store_pebble.ParseFacts{EffectiveLanguage: "typescript",
				File: graph.FileMetaRow{FilePath: path, ContentHash: fmt.Sprintf("%x", blake3.Sum256(raw)), Size: len(raw), NodeCount: 2},
				Nodes: []*graph.Node{
					{ID: path, Name: path, Kind: graph.KindFile, FilePath: path, Language: "typescript"},
					{ID: path + "::" + name, Name: name, Kind: kind, FilePath: path, Language: "typescript", StartLine: 1, EndLine: 1},
				},
			}
			require.NoError(t, store.write(key, encodeRebuildTestParseFacts(t, facts)))
		default:
			_, err := store.read(key)
			require.ErrorIs(t, err, fs.ErrNotExist, "cold input %s", path)
		}
	}

	exe, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("GORTEX_TEST_REBUILD_BUILD_CHILD", "1")
	t.Setenv("GORTEX_SYNTH_EXTERNAL_CALLS", "0")
	t.Setenv("GORTEX_RESOLVE_FROM_RECONCILE", "")
	headDir := filepath.Join(t.TempDir(), "head")
	head, err := store_pebble.OpenHead(headDir, req.Incarnation, profile)
	require.NoError(t, err)
	ok := false
	// Snapshot cleanup registered by an observer must run before closing
	// a failed build's head. Successful builds transfer ownership to the caller.
	t.Cleanup(func() {
		if !ok {
			require.NoError(t, head.Close())
		}
	})
	var published []store_pebble.Stage
	err = idx.runRebuildCheckout(ctx, src, req, excludes.New(nil), false,
		exe, []string{"-test.run=^TestRebuildBuildChildEntry$", "--"}, t.TempDir(), headDir,
		func(ctx context.Context, offer store_pebble.StageTables) error {
			digest, err := head.PublishStage(ctx, offer)
			if err != nil {
				return err
			}
			published = append(published, offer.Witness.Stage)
			if observe != nil {
				return observe(ctx, head, offer, digest)
			}
			return nil
		})
	require.NoError(t, err, "real worker on v%d %s; published %v", revision, profile, published)
	require.Equal(t, p1StorageStages[:], published)
	for _, path := range admitted {
		_, err := store.read(keys[path])
		require.NoError(t, err, "checked receipt %s", path)
	}
	ok = true
	return head, headDir
}

// A captured cut stays pinned at the stage observed in the publish callback.
// Its assertions run only once the worker has exited and can no longer need an ACK.
type p1StorageSnapshot struct {
	stage store_pebble.Stage
	snap  *store_pebble.Snapshot
}

func (cut *p1StorageSnapshot) close() error {
	if cut.snap == nil {
		return nil
	}
	err := cut.snap.Close()
	cut.snap = nil
	return err
}

func captureP1StorageCuts(t *testing.T, cuts *[]*p1StorageSnapshot) p1StorageCut {
	t.Helper()
	return func(_ context.Context, head *store_pebble.Head, offer store_pebble.StageTables, _ store_pebble.HeadDigest) error {
		cut := &p1StorageSnapshot{stage: offer.Witness.Stage, snap: head.OpenSnapshot()}
		*cuts = append(*cuts, cut)
		t.Cleanup(func() { require.NoError(t, cut.close()) })
		return nil
	}
}
