// Disposable R53 SMALL FIXTURE. No D26/corpus or VM evidence credit.
package indexer

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

// These are real accepted source bytes, not prebuilt graph rows or fake receipts.
const r53SmallSource = `package small
import "os"
func RehearsalCaller() {
	RehearsalCallee()
	_ = os.Getenv("R53FIXTURETOKEN")
}
func RehearsalCallee() {}
`
const r53SmallCaller = "sample.go::RehearsalCaller"
const r53SmallCallee = "sample.go::RehearsalCallee"
const r53SmallContract = "env::R53FIXTURETOKEN"

func TestR53SmallFixtureWholeSequence(t *testing.T) { r53SmallFixture(t, false, "1048576") }

func TestW3BPlusMixedSmallProducer(t *testing.T) {
	for _, spill := range []string{"1048576", "1"} {
		t.Run(spill, func(t *testing.T) { r53SmallFixture(t, true, spill) })
	}
}

func r53SmallFixture(t *testing.T, mixed bool, spill string) {
	root, src := rebuildInputFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.org/r53fixture\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "sample.go"), []byte(r53SmallSource), 0600))
	if mixed {
		require.NoError(t, os.WriteFile(filepath.Join(root, "held.py"), []byte("class HeldOnly:\n    pass\n"), 0600))
	}
	cfg := config.Default().Index
	cfg.Workers = 2
	cfg.SkipUntrackedAssets = false
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	// Real native SQLite path, before enabling Product observer hooks.
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "1000000")
	t.Setenv("GORTEX_SHADOW_MAX_BYTES", "1073741824")
	t.Setenv("GORTEX_STREAMING_FLUSH", "0")
	native := newFTSStore(t)
	nativeIdx := New(native, reg, cfg, zap.NewNop())
	t.Cleanup(nativeIdx.Close)
	require.NoError(t, nativeIdx.checkRebuildProvidersOff())
	_, err := nativeIdx.IndexCtx(t.Context(), root)
	require.NoError(t, err)
	check := func(s interface {
		GetNode(string) *graph.Node
		GetOutEdges(string) []*graph.Edge
		GetInEdges(string) []*graph.Edge
	}) {
		t.Helper()
		require.NotNil(t, s.GetNode(r53SmallCaller))
		require.NotNil(t, s.GetNode(r53SmallCallee))
		require.True(t, slices.ContainsFunc(s.GetOutEdges(r53SmallCaller), func(e *graph.Edge) bool {
			return e.Kind == graph.EdgeCalls && e.To == r53SmallCallee
		}))
		require.False(t, slices.ContainsFunc(s.GetOutEdges(r53SmallCallee), func(e *graph.Edge) bool {
			return e.Kind == graph.EdgeCalls && e.To == r53SmallCaller
		}))
		n := s.GetNode(r53SmallContract)
		require.NotNil(t, n)
		require.Equal(t, graph.KindContract, n.Kind)
		require.Equal(t, "sample.go", n.FilePath)
		require.Equal(t, r53SmallCaller, n.Meta["symbol_id"])
		require.Nil(t, s.GetNode("env::R53ABSENTTOKEN"))
		owners := s.GetInEdges(r53SmallContract)
		require.Len(t, owners, 1)
		require.Equal(t, graph.EdgeConsumes, owners[0].Kind)
		require.Equal(t, r53SmallCaller, owners[0].From)
	}
	check(native)
	// Distinct fixture identity: never the supported D26 corpus or driver.
	out, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	out = filepath.Join(out, "PRODUCT")
	require.NoError(t, os.Mkdir(out, 0700))
	t.Setenv("W3_OUT", out)
	t.Setenv("W3_CORPUS", "r53-small-fixture")
	t.Setenv("W3_SCOPE", "supported")
	t.Setenv("W3_SPILL_BYTES", spill)
	if mixed {
		t.Setenv("W3_CORPUS", "bplus-small-fixture")
		t.Setenv("W3_SCOPE", "mixed")
		t.Setenv("W3_BPLUS_FLOOR", "1")
		t.Setenv("W3_R51_CL", "1")
	}
	t.Setenv("W3_PRODUCT_CHILD", "")
	t.Setenv("R53_SMALL_FIXTURE_CHILD", "1")
	idx := New(graph.New(), reg, cfg, zap.NewNop())
	t.Cleanup(idx.Close)
	require.NoError(t, idx.checkRebuildProvidersOff())
	req := rebuildBuildRequest{
		Root: root, ParseDir: t.TempDir(), ParseLimit: 1 << 20, Incarnation: rebuildTestIncarnation,
		Policy: freezeRebuildParsePolicy(root, cfg), Recipes: map[string]rebuildDigest{"go": {1}},
		Bounds: rebuildTransformBounds{CaptureBytes: 1024, FileBytes: 64 << 10},
		Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest{2}, Profile: store_pebble.FullProfile, Stage: store_pebble.StageManifest},
	}
	if mixed { req.Recipes["python"] = rebuildDigest{3} }
	headDir := filepath.Join(t.TempDir(), "head")
	h, err := store_pebble.OpenHead(headDir, req.Incarnation, req.Witness.Profile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.Close()) })
	exe, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	var stages []store_pebble.Stage
	var coverage []map[string]any
	var before []byte
	var pinned *store_pebble.Snapshot
	err = idx.runRebuildCheckout(ctx, src, req, nil, false, exe, []string{"-test.run=^TestR53SmallFixtureChild$", "--"}, t.TempDir(), headDir,
		func(ctx context.Context, offer store_pebble.StageTables) error {
			stages = append(stages, offer.Witness.Stage)
			if _, err := h.PublishStage(ctx, offer); err != nil {
				return err
			}
			s := h.OpenSnapshot()
			defer func() { require.NoError(t, s.Close()) }()
			w, err := s.Publication()
			if err != nil {
				return err
			}
			require.Equal(t, offer.Witness.Stage, w.Stage)
			if w.Stage == store_pebble.StageRelations {
				pinned = h.OpenSnapshot()
				if mixed { before, err = pinned.W3K3PinnedWitness(); require.NoError(t,err) }
				t.Cleanup(func() { require.NoError(t, pinned.Close()) })
				var pending *store_pebble.ErrStagePending
				require.ErrorAs(t, pinned.RequireStage(store_pebble.StageContracts), &pending)
				require.Nil(t, pinned.GetNode(r53SmallContract))
				require.NoError(t, s.RequireRelationCoverageContext(ctx, []string{"go"}, []string{"sample.go"}))
			}
			if w.Stage == store_pebble.StageContracts || w.Stage == store_pebble.StageDerived || w.Stage == store_pebble.StageSearch {
				require.Equal(t, &store_pebble.ContractCoverage{}, w.Contracts)
				check(s)
			}
			if w.Stage == store_pebble.StageRelations || w.Stage == store_pebble.StageContracts || w.Stage == store_pebble.StageSearch {
				if mixed {
					row, err := s.W3BPlusCoverage(ctx); if err != nil { return err }
					coverage = append(coverage,row)
					all := row["all"].(map[string]any)
					require.Equal(t, "ErrLinksNotAvailable", all["error_type"])
					require.Equal(t, []string{"python"}, all["languages"])
					require.Equal(t, true, row["selected"].(map[string]any)["complete"])
				}
				tag := "published-" + w.Stage.String()
				if w.Stage == store_pebble.StageSearch {
					tag = "publication"
				}
				if err := s.W3ProductPublished(ctx, tag); err != nil {
					return err
				}
				return store_pebble.W3ProductRows(tag+"-witness.ndjson", false, func(enc *json.Encoder) error { return enc.Encode(w) })
			}
			return s.ReadError()
		})
	require.NoError(t, err)
	all := store_pebble.CoreStages()
	require.Equal(t, all[:], stages)
	require.NotNil(t, pinned)
	var pending *store_pebble.ErrStagePending
	require.ErrorAs(t, pinned.RequireStage(store_pebble.StageContracts), &pending)
	require.Nil(t, pinned.GetNode(r53SmallContract))
	s := h.OpenSnapshot()
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	require.NoError(t, s.RequireStage(store_pebble.StageSearch))
	hits, err := s.SearchSymbols("r53fixturetoken r53fixturetoken", 20)
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(hits, func(hit graph.SymbolHit) bool { return hit.NodeID == r53SmallContract && hit.Score > 0 }))
	hits, err = s.SearchSymbols("r53absenttoken r53absenttoken", 20)
	require.NoError(t, err)
	require.Empty(t, hits)
	if mixed {
		require.Len(t,coverage,3)
		require.NoError(t,store_pebble.W3ProductRows("d72-coverage.ndjson",false,func(enc *json.Encoder) error {
			for _,row := range coverage { if err := enc.Encode(row); err != nil { return err } }; return nil
		}))
		require.NoError(t,store_pebble.W3K3WritePublication(ctx,pinned,s,before))
		require.NoError(t,r53CheckMixedRows(out))
		// Reject a real private stream replaced with the pre-isolation image.
		raw,err := os.ReadFile(filepath.Join(out,"raw-admission.ndjson")); require.NoError(t,err)
		require.NoError(t,os.WriteFile(filepath.Join(out,"post-external-calls.ndjson"),raw,0600))
		require.ErrorContains(t,r53CheckMixedRows(out),"post-external-calls held declaration")
		return
	}
	// The consumer must run on these exact producer streams, in the same job.
	// It is a second Go package, not a source/VM qualification or fake codec.
	cmd := exec.CommandContext(t.Context(), "go", "test", "-mod=readonly", "-p=2", "-count=1", "-timeout=5m", "-v", "-run=^TestR53SmallFixtureC3Handoff$", "./internal/graph/store_pebble")
	cmd.Dir = "../.."
	cmd.Env = append(os.Environ(), "R53_SMALL_FIXTURE_RECEIPTS="+out)
	output, err := cmd.CombinedOutput()
	t.Logf("%s", output)
	require.NoError(t, err)
	require.Contains(t, string(output), "R53_SMALL_FIXTURE_C3_HANDOFF PASS")
}

// Check actual emitted rows, not filenames. The Python declaration must
// survive restoration with exactly its raw payload and stay absent at each
// intervening private cut. A retained Go contract must keep its typed row.
func r53CheckMixedRows(out string) error {
	var raw json.RawMessage
	for _,cut := range []string{"raw-admission","post-isolation","after-main","pre-framework-1","post-frameworks","post-external-calls","before-restore","post-restore","publication"} {
		data,err := os.ReadFile(filepath.Join(out,cut+".ndjson")); if err != nil { return err }
		dec := json.NewDecoder(bytes.NewReader(data)); count := 0
		for {
			var row [3]json.RawMessage
			if err := dec.Decode(&row); errors.Is(err,io.EOF) { break } else if err != nil { return err }
			if string(row[0]) != `"N"` || string(row[1]) != `"held.py::HeldOnly"` { continue }
			count++
			if cut == "raw-admission" { raw=row[2] } else if !bytes.Equal(raw,row[2]) { return fmt.Errorf("%s held declaration changed",cut) }
		}
		want := 0; if cut == "raw-admission" || cut == "post-restore" || cut == "publication" { want=1 }
		if count != want { return fmt.Errorf("%s held declaration count %d != %d",cut,count,want) }
	}
	pre,err := os.ReadFile(filepath.Join(out,"contract-batches.ndjson")); if err!=nil { return err }
	preDecoder := json.NewDecoder(bytes.NewReader(pre)); found := false
	for {
		var row [3]json.RawMessage
		if err:=preDecoder.Decode(&row); errors.Is(err,io.EOF) { break } else if err!=nil { return err }
		if string(row[0])!=`"N"` || string(row[1])!=`"env::R53FIXTURETOKEN"` { continue }
		var payload struct { Types []json.RawMessage `json:"meta_types"` }
		if err:=json.Unmarshal(row[2],&payload); err!=nil { return err }
		if len(payload.Types)!=3 || string(payload.Types[0])!=`"map[string]interface {}"` || string(payload.Types[1])!="false" { return fmt.Errorf("wrong prewrite contract type") }
		found=true
	}
	if !found { return fmt.Errorf("missing typed prewrite contract") }
	f,err := os.Open(filepath.Join(out,"publication-families.ndjson.gz")); if err != nil { return err }; defer f.Close()
	z,err := gzip.NewReader(f); if err != nil { return err }; defer z.Close()
	dec := json.NewDecoder(z); contract := 0
	for {
		var row []json.RawMessage
		if err := dec.Decode(&row); errors.Is(err,io.EOF) { break } else if err != nil { return err }
		if len(row)==3 && string(row[0])==`"typed-N-meta"` && string(row[1])==`"env::R53FIXTURETOKEN"` {
			var tag []json.RawMessage
			if err:=json.Unmarshal(row[2],&tag); err!=nil { return err }
			if len(tag)!=3 || string(tag[0])!=`"map[string]interface {}"` || string(tag[1])!="false" { return fmt.Errorf("wrong typed terminal contract") }
			contract++
		}
	}
	if contract!=1 { return fmt.Errorf("missing or duplicate typed terminal contract: %d",contract) }
	return nil
}

func TestR53SmallFixtureChild(t *testing.T) {
	if os.Getenv("R53_SMALL_FIXTURE_CHILD") != "1" {
		t.Skip("isolated small fixture worker only")
	}
	t.Setenv("W3_PRODUCT_CHILD", "1")
	TestW3ProductProjectionChild(t)
}
