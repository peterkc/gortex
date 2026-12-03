//go:build linux

package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

const p2SourceManifestSHA = "86c6a108ce088b3be915cad80d2a5be63c168258bea2461decf8fdfcc30701ce"
const p2ProductSelector = "^TestP2ProductCapture$"
const p2ChildSelector = "^TestRebuildBuildChildEntry$"

type p2SourceFile struct {
	Bytes  int    `json:"bytes"`
	SHA256 string `json:"sha256"`
}

type p2Variant struct {
	Files     map[string]p2SourceFile `json:"files"`
	Manifest  string                  `json:"manifest_sha256"`
	Recording []string                `json:"expected_recording_files"`
	Slice     string                  `json:"slice"`
}

type p2Edge struct {
	*graph.Edge
	Meta           map[string]any    `json:"meta"`
	MetaTypes      map[string]string `json:"meta_types"`
	ConfidenceBits string            `json:"confidence_bits"`
}

type p2Stage struct {
	Stage       string                                        `json:"stage"`
	Publication store_pebble.LocalPublicationRecord           `json:"publication"`
	Witness     store_pebble.Witness                          `json:"witness"`
	Files       []store_pebble.ManifestFile                   `json:"files"`
	SourceSHA   map[string]string                             `json:"source_sha256"`
	Coverage    map[string]*store_pebble.ErrLinksNotAvailable `json:"coverage"`
	Edges       []p2Edge                                      `json:"edges"`
	Nodes       map[string]*graph.Node                        `json:"nodes"`
}

func TestP2ProductCapture(t *testing.T) {
	roster, out := os.Getenv("P2_ROSTER"), os.Getenv("P2_PRODUCT_DIR")
	fixtures := os.Getenv("P2_FIXTURES")
	if roster == "" && out == "" {
		t.Skip("reviewed fork evidence invocation only")
	}
	require.NotEmpty(t, roster)
	require.NotEmpty(t, out)
	require.NotEmpty(t, fixtures)
	slice := os.Getenv("P2_SLICE")
	require.Contains(t, []string{"core", "all"}, slice)
	identity := map[string]string{}
	for _, name := range []string{"P2_REPOSITORY", "P2_RUN", "P2_ATTEMPT", "P2_JOB", "P2_H", "P2_TREE", "P2_EXECUTION", "P2_RECIPE_SHA"} {
		identity[name] = os.Getenv(name)
		require.NotEmpty(t, identity[name], name)
	}
	manifest, err := os.ReadFile(filepath.Join(roster, "manifest.json"))
	require.NoError(t, err)
	require.Equal(t, p2SourceManifestSHA, fmt.Sprintf("%x", sha256.Sum256(manifest)))
	var spec struct {
		Variants map[string]p2Variant `json:"variants"`
	}
	require.NoError(t, json.Unmarshal(manifest, &spec))
	exe, err := os.Executable()
	require.NoError(t, err)
	binary := p2ExecutableSHA(t, exe)
	t.Setenv("GORTEX_TEST_REBUILD_BUILD_CHILD", "1")
	variants := make([]string, 0, len(spec.Variants))
	for name := range spec.Variants {
		variants = append(variants, name)
	}
	slices.Sort(variants)
	for _, variant := range variants {
		v := spec.Variants[variant]
		if slice == "core" && v.Slice != "core" {
			continue
		}
		t.Run(variant, func(t *testing.T) {
			stages, cuts, raw, refusal := p2CaptureCheckout(t, filepath.Join(fixtures, variant), exe, variant, v)
			b, err := json.Marshal(struct {
				Schema          string            `json:"schema"`
				Variant         string            `json:"variant"`
				Manifest        string            `json:"manifest"`
				Identity        map[string]string `json:"identity"`
				Platform        string            `json:"platform"`
				Compiler        string            `json:"compiler"`
				Binary          string            `json:"binary_sha256"`
				ProductSelector string            `json:"product_selector"`
				ChildSelector   string            `json:"child_selector"`
				Passes          []string          `json:"stages"`
				Cuts            []p2Stage         `json:"cuts"`
				Raw             *p2Raw            `json:"raw_first_offer"`
				Refusal         *p2WorkerRefusal  `json:"worker_refusal,omitempty"`
			}{"p2-product/v1", variant, v.Manifest, identity, runtime.GOOS + "/" + runtime.GOARCH, runtime.Version(), binary, p2ProductSelector, p2ChildSelector, stages, cuts, raw, refusal})
			require.NoError(t, err)
			require.LessOrEqual(t, len(b)+1, 10<<20, "P2 evidence member too large")
			file, err := os.OpenFile(filepath.Join(out, variant+".json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			require.NoError(t, err)
			_, writeErr := file.Write(append(b, '\n'))
			closeErr := file.Close()
			require.NoError(t, writeErr)
			require.NoError(t, closeErr)
		})
	}
}

func p2ExecutableSHA(t *testing.T, exe string) string {
	t.Helper()
	file, err := os.Open(exe)
	require.NoError(t, err)
	defer func() { require.NoError(t, file.Close()) }()
	h := sha256.New()
	_, err = io.Copy(h, file)
	require.NoError(t, err)
	return fmt.Sprintf("%x", h.Sum(nil))
}

type p2WorkerRefusal struct {
	Code   string `json:"code"`
	Detail string `json:"detail"`
}

func p2CaptureCheckout(t *testing.T, sourceRoot, exe, variant string, v p2Variant) ([]string, []p2Stage, *p2Raw, *p2WorkerRefusal) {
	t.Helper()
	root, src := rebuildInputFixture(t)
	files := map[string][]byte{}
	require.NoError(t, fs.WalkDir(os.DirFS(sourceRoot), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		want, ok := v.Files[p]
		if !d.Type().IsRegular() || !ok {
			return fmt.Errorf("unexpected source path %q", p)
		}
		b, err := os.ReadFile(filepath.Join(sourceRoot, filepath.FromSlash(p)))
		if err != nil {
			return err
		}
		if want.Bytes != len(b) || want.SHA256 != fmt.Sprintf("%x", sha256.Sum256(b)) {
			return fmt.Errorf("source custody mismatch %q", p)
		}
		files[p] = b
		writeRebuildTSAliasFixtureFile(t, root, p, string(b))
		return nil
	}))
	require.Len(t, files, len(v.Files))
	cfg := config.Default().Index
	cfg.Workers = 2
	cfg.SkipUntrackedAssets = false
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	idx := New(graph.New(), reg, cfg, zap.NewNop())
	t.Cleanup(idx.Close)
	require.NoError(t, idx.checkRebuildProvidersOff())
	req := rebuildBuildRequest{
		Root:        root,
		ParseDir:    t.TempDir(),
		ParseLimit:  32 << 20,
		Incarnation: rebuildTestIncarnation,
		Policy:      freezeRebuildParsePolicy(root, cfg),
		Recipes:     map[string]rebuildDigest{"go": {1}, "typescript": {2}, "javascript": {3}, "json": {4}, "csharp": {5}, "protobuf": {6}},
		Bounds:      rebuildTransformBounds{CaptureBytes: 1024, FileBytes: 64 << 10},
		Witness:     store_pebble.Witness{Recipe: store_pebble.HeadDigest{2}, Profile: store_pebble.FullProfile, Stage: store_pebble.StageManifest},
	}
	deadline := 60 * time.Second
	if variant == "lane-d26" {
		deadline = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(t.Context(), deadline)
	defer cancel()
	headDir := filepath.Join(t.TempDir(), "head")
	var stages []store_pebble.Stage
	var stageNames []string
	var cuts []p2Stage
	var raw *p2Raw
	var refusal *p2WorkerRefusal
	var searchWitnessDigest store_pebble.HeadDigest
	func() {
		h, err := store_pebble.OpenHead(headDir, req.Incarnation, req.Witness.Profile)
		require.NoError(t, err)
		defer func() { require.NoError(t, h.Close()) }()
		type pinnedCut struct {
			snapshot      *store_pebble.Snapshot
			stage         store_pebble.Stage
			witnessDigest store_pebble.HeadDigest
			witness       store_pebble.Witness
			publication   store_pebble.LocalPublicationRecord
		}
		var pending []pinnedCut
		var first *store_pebble.Snapshot
		defer func() {
			for _, cut := range pending {
				if err := cut.snapshot.Close(); err != nil {
					t.Error(err)
				}
			}
			if first != nil {
				if err := first.Close(); err != nil {
					t.Error(err)
				}
			}
		}()
		err = idx.runRebuildCheckout(ctx, src, req, nil, false, exe,
			[]string{"-test.run=" + p2ChildSelector, "--"}, t.TempDir(), headDir,
			func(ctx context.Context, offer store_pebble.StageTables) error {
				stage := offer.Witness.Stage
				stages = append(stages, stage)
				stageNames = append(stageNames, stage.String())
				witnessDigest, err := h.PublishStage(ctx, offer)
				if err != nil {
					return err
				}
				if variant == "gp" && stage == store_pebble.StageFileGraph {
					if first != nil {
						return fmt.Errorf("repeated FileGraph offer")
					}
					first = h.OpenSnapshot()
				}
				if stage == store_pebble.StageRelations ||
					(variant == "contract-match" && stage == store_pebble.StageContracts) {
					w, publication, err := h.ReconcilePublication(nil)
					if err != nil {
						return err
					}
					pending = append(pending, pinnedCut{h.OpenSnapshot(), stage, witnessDigest, w, publication})
				}
				if stage == store_pebble.StageSearch {
					searchWitnessDigest = witnessDigest
				}
				return nil
			})
		// Record only the known typed worker refusal. A transport error, a
		// refusal after Relations, or an unexpected variant still fails the test.
		if (variant == "mixed-clear" || variant == "mixed-held") &&
			errors.Is(err, ErrRebuildWorker) && ctx.Err() == nil &&
			slices.Equal(stages, []store_pebble.Stage{store_pebble.StageManifest, store_pebble.StageFileGraph}) &&
			strings.Contains(err.Error(), `rebuild main resolution rule not implemented: JS/TS import closure for "neutral" in "unrelated.ts"`) {
			refusal = &p2WorkerRefusal{Code: "jsts-import-closure", Detail: err.Error()}
			return
		}
		require.NoError(t, err)
		order := store_pebble.CoreStages()
		require.Equal(t, order[:], stages)
		for _, cut := range pending {
			cuts = append(cuts, p2ReadCut(t, ctx, cut.snapshot, cut.stage, cut.witnessDigest,
				cut.witness, cut.publication, files, v.Recording))
		}
		if variant == "gp" {
			require.NotNil(t, first)
			raw = p2ReadFirstOffer(t, first, rebuildParseStore{dir: req.ParseDir, limit: req.ParseLimit})
		}
	}()
	if refusal != nil {
		return stageNames, nil, nil, refusal
	}
	func() {
		h, err := store_pebble.OpenHead(headDir, req.Incarnation, req.Witness.Profile)
		require.NoError(t, err)
		defer func() { require.NoError(t, h.Close()) }()
		w, publication, err := h.ReconcilePublication(nil)
		require.NoError(t, err)
		s := h.OpenSnapshot()
		defer func() { require.NoError(t, s.Close()) }()
		cuts = append(cuts, p2ReadCut(t, ctx, s, store_pebble.StageSearch, searchWitnessDigest,
			w, publication, files, v.Recording))
	}()
	return stageNames, cuts, raw, nil
}

func p2ReadCut(t *testing.T, ctx context.Context, s *store_pebble.Snapshot,
	stage store_pebble.Stage, witnessDigest store_pebble.HeadDigest, w store_pebble.Witness,
	publication store_pebble.LocalPublicationRecord, files map[string][]byte, recording []string,
) p2Stage {
	t.Helper()
	pinned, err := s.Publication()
	require.NoError(t, err)
	require.Equal(t, w, pinned)
	require.Equal(t, stage, w.Stage)
	require.Equal(t, witnessDigest, publication.WitnessDigest)
	cut := p2Stage{
		Stage:       stage.String(),
		Publication: publication,
		Witness:     w,
		SourceSHA:   map[string]string{},
		Coverage:    map[string]*store_pebble.ErrLinksNotAvailable{},
		Nodes:       map[string]*graph.Node{},
		Edges:       []p2Edge{},
	}
	admitted := map[string]string{}
	require.NoError(t, s.ManifestFiles(ctx, func(f store_pebble.ManifestFile) error {
		b, ok := files[f.Path]
		require.True(t, ok, f.Path)
		require.NotContains(t, admitted, f.Path)
		require.NotEmpty(t, f.Language)
		require.Equal(t, byte('f'), f.Kind, f.Path)
		require.Equal(t, int64(len(b)), f.Size, f.Path)
		require.Equal(t, store_pebble.HeadDigest(blake3.Sum256(b)), f.Content, f.Path)
		admitted[f.Path] = f.Language
		cut.Files = append(cut.Files, f)
		cut.SourceSHA[f.Path] = fmt.Sprintf("%x", sha256.Sum256(b))
		return nil
	}))
	for _, p := range recording {
		require.Contains(t, admitted, p)
		var partial *store_pebble.ErrLinksNotAvailable
		if err := s.RequireRelationCoverageContext(ctx, []string{admitted[p]}, []string{p}); err != nil {
			require.ErrorAs(t, err, &partial)
		}
		cut.Coverage[p] = partial
	}
	// Full persisted rows, not AllEdgesLight or a synthetic graph. There is
	// no edge-filter by target: wrong or unlabelled endpoints must survive.
	edges := s.AllEdges()
	require.LessOrEqual(t, len(edges), 25_000)
	for _, e := range edges {
		cut.Edges = append(cut.Edges, p2FullEdge(e))
		for _, id := range []string{e.From, e.To} {
			if _, ok := cut.Nodes[id]; !ok {
				cut.Nodes[id] = s.GetNode(id)
			}
		}
	}
	require.NoError(t, s.ReadError())
	return cut
}

func p2FullEdge(e *graph.Edge) p2Edge {
	types := make(map[string]string, len(e.Meta))
	for k, v := range e.Meta {
		types[k] = fmt.Sprintf("%T", v)
	}
	return p2Edge{e, e.Meta, types, fmt.Sprintf("%016x", math.Float64bits(e.Confidence))}
}

type p2Raw struct {
	Stage           string   `json:"stage"`
	ParseReceiptSHA string   `json:"parse_receipt_sha256"`
	Offers          []p2Edge `json:"offers"`
	Published       []p2Edge `json:"published"`
}

// After the child exits, read its immutable parse receipt in parser order
// and the first persisted row from the pinned FileGraph snapshot. The
// test-owned parse directory outlives the worker lease.
func p2ReadFirstOffer(t *testing.T, snap *store_pebble.Snapshot, store rebuildParseStore) *p2Raw {
	t.Helper()
	w, err := snap.Publication()
	require.NoError(t, err)
	require.Equal(t, store_pebble.StageFileGraph, w.Stage)
	members, err := os.ReadDir(store.dir)
	require.NoError(t, err)
	require.LessOrEqual(t, len(members), 16)
	out := &p2Raw{Stage: w.Stage.String(), Offers: []p2Edge{}, Published: []p2Edge{}}
	selected := func(e *graph.Edge) bool {
		return e.FilePath == "flow.go" && e.Line == 10 && e.Kind == graph.EdgeArgOf
	}
	for _, m := range members {
		require.True(t, m.Type().IsRegular())
		key, err := hex.DecodeString(m.Name())
		require.NoError(t, err)
		require.Len(t, key, 32)
		payload, err := store.read(rebuildDigest(key))
		require.NoError(t, err)
		f, err := store_pebble.DecodeContractParseFactsBase(payload)
		require.NoError(t, err)
		if f.File.FilePath != "flow.go" {
			continue
		}
		require.Empty(t, out.ParseReceiptSHA, "duplicate same-source parse receipt")
		out.ParseReceiptSHA = fmt.Sprintf("%x", sha256.Sum256(payload))
		for _, e := range f.Edges {
			if selected(e) {
				out.Offers = append(out.Offers, p2FullEdge(e))
			}
		}
	}
	require.NotEmpty(t, out.ParseReceiptSHA)
	for _, e := range snap.AllEdges() {
		if selected(e) {
			out.Published = append(out.Published, p2FullEdge(e))
		}
	}
	require.NoError(t, snap.ReadError())
	return out
}
