package indexer

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

// Perturb only the selected emissions of a real extractor. Force two orders
// without relying on the Go runtime to choose a different map seed.
type rebuildOrderProbe struct {
	parser.Extractor
	selectEdge func(*graph.Edge) bool
	permute    bool
	reverse    bool
	selected   int
}

func (p *rebuildOrderProbe) Extract(path string, src []byte) (*parser.ExtractionResult, error) {
	return p.ExtractWithOptions(path, src, parser.ExtractionOptions{})
}

func (p *rebuildOrderProbe) ExtractWithOptions(path string, src []byte, opts parser.ExtractionOptions) (*parser.ExtractionResult, error) {
	result, err := parser.Extract(p.Extractor, path, src, opts)
	if err != nil || result == nil {
		return result, err
	}
	var slots []int
	var selected []*graph.Edge
	for i, edge := range result.Edges {
		if edge != nil && p.selectEdge(edge) {
			slots = append(slots, i)
			selected = append(selected, edge)
		}
	}
	p.selected = len(selected)
	if !p.permute {
		return result, nil
	}
	slices.SortStableFunc(selected, func(a, b *graph.Edge) int {
		return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To), cmp.Compare(a.Line, b.Line))
	})
	if p.reverse {
		slices.Reverse(selected)
	}
	for i, slot := range slots {
		result.Edges[slot] = selected[i]
	}
	return result, nil
}

func TestRebuildExtractionOrderFingerprintAndStreams(t *testing.T) {
	for _, tc := range []struct {
		name       string
		path       string
		src        string
		extractor  parser.Extractor
		selectEdge func(*graph.Edge) bool
		selected   int
		permute    bool
	}{
		{"Phoenix", "lib/my_app_web/controllers/user_controller.ex", `defmodule MyAppWeb.UserController do
  use MyAppWeb, :controller
  plug :authenticate
  plug :load_user when action in [:show, :update]

  def index(conn, _params), do: conn
  def show(conn, _params), do: conn
  def update(conn, _params), do: conn
  def authenticate(conn, _opts), do: conn
  def load_user(conn, _opts), do: conn
end
`, languages.NewElixirExtractor(), func(e *graph.Edge) bool { return e.Meta["phoenix_plug"] == "authenticate" }, 3, true},
		{"HEEx", "lib/page_live.ex", `defmodule MyApp.PageLive do
  use Phoenix.LiveView
  def render(assigns) do
    ~H"""
    <div><.button /><MyApp.UI.Card /></div>
    """
  end
end
`, languages.NewElixirExtractor(), func(e *graph.Edge) bool { return e.Meta["flavor"] == "heex" }, 2, true},
		{"Go", "sample.go", `package sample
func work() {
    beta()
    alpha()
}
func alpha() {}
func beta() {}
`, languages.NewGoExtractor(), func(e *graph.Edge) bool { return e.Kind == graph.EdgeCalls }, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			t.Setenv("GORTEX_PARSER_ISOLATION", "0")
			reg := parser.NewRegistry()
			reg.Register(tc.extractor)
			idx := New(graph.New(), reg, config.Default().Index, zap.NewNop())
			t.Cleanup(idx.Close)
			idx.SetRootPath(t.TempDir())
			input := []byte(tc.src)
			extract := func(reverse bool) (string, []byte, []byte) {
				t.Setenv("W3_PRODUCT_CHILD", "0")
				probe := &rebuildOrderProbe{Extractor: tc.extractor, selectEdge: tc.selectEdge, permute: tc.permute, reverse: reverse}
				base, facts, err := idx.extractPreparedRebuildFileWithContractFacts(ctx, tc.path, probe, input, input)
				require.NoError(t, err)
				require.Equal(t, tc.selected, probe.selected)
				fingerprint := storedExtractionGraphFingerprints(base.Nodes).rawEdges
				require.NotEmpty(t, fingerprint)
				receipt, err := store_pebble.EncodeContractParseFacts(base, facts)
				require.NoError(t, err)
				replay, _, _, err := store_pebble.DecodeContractParseFacts(receipt)
				require.NoError(t, err)
				return fingerprint, receipt, rebuildOrderHeldStream(t, replay)
			}
			a, receiptA, heldA := extract(false)
			b, receiptB, heldB := extract(true)
			assert.Equal(t, a, b, "raw edge fingerprint depends on emission order")
			assert.True(t, bytes.Equal(receiptA, receiptB), "parse receipt stream depends on emission order")
			if heldA != nil || heldB != nil {
				assert.True(t, bytes.Equal(heldA, heldB), "raw-admission held stream depends on emission order")
			}
		})
	}
}

// The W1 overlay adds the held stream writer. Keep the same tests and Product
// patch on both bases; the uninstrumented Product still checks receipt bytes.
func rebuildOrderHeldStream(t *testing.T, replay store_pebble.ParseFacts) []byte {
	t.Helper()
	out := t.TempDir()
	build, err := store_pebble.OpenBuild(filepath.Join(out, "head"), store_pebble.FullProfile)
	require.NoError(t, err)
	defer func() { require.NoError(t, build.Close()) }()
	observer, ok := any(build).(interface {
		W3ProductHeld(context.Context, string) error
	})
	if !ok {
		return nil
	}
	// Hold the control receipt too, to compare the same writer on both cases.
	require.NoError(t, build.AddRebuildDeferredFile("", replay, nil))
	t.Setenv("W3_PRODUCT_CHILD", "1")
	t.Setenv("W3_OUT", out)
	require.NoError(t, observer.W3ProductHeld(t.Context(), "raw-admission"))
	raw, err := os.ReadFile(filepath.Join(out, "raw-admission-held.ndjson.gz"))
	require.NoError(t, err)
	reader, err := gzip.NewReader(bytes.NewReader(raw))
	require.NoError(t, err)
	plain, err := io.ReadAll(reader)
	require.NoError(t, err)
	require.NoError(t, reader.Close())
	quoted, err := json.Marshal(replay.File.FilePath)
	require.NoError(t, err)
	require.True(t, bytes.Contains(plain, append([]byte(`["N",`), quoted...)),
		"held stream has no file-node row for %s", replay.File.FilePath)
	return raw
}

// D98's exact Rails callback order must survive the rebuild seam and codec.
// Source-first sorting would interleave the two plug declarations.
func TestRebuildExtractionOrderKeepsRailsCallbacks(t *testing.T) {
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	const path = "users_controller.rb"
	src := []byte(`class UsersController
  before_action :authenticate
  before_action :load_user, only: [:update, :show]

  def show; @user end
  def index; end
  def update; @user end

  private

  def authenticate; end
  def load_user; end
end
`)
	ext := languages.NewRubyExtractor()
	reg := parser.NewRegistry()
	reg.Register(ext)
	idx := New(graph.New(), reg, config.Default().Index, zap.NewNop())
	t.Cleanup(idx.Close)
	idx.SetRootPath(t.TempDir())
	f, c, err := idx.extractPreparedRebuildFileWithContractFacts(t.Context(), path, ext, src, src)
	require.NoError(t, err)
	raw, err := store_pebble.EncodeContractParseFacts(f, c)
	require.NoError(t, err)
	replay, _, _, err := store_pebble.DecodeContractParseFacts(raw)
	require.NoError(t, err)
	var callbacks []string
	for _, edge := range replay.Edges {
		if cb, _ := edge.Meta["rails_callback"].(string); cb != "" {
			callbacks = append(callbacks, cb+" "+edge.From)
		}
	}
	const q = "users_controller.rb::UsersController."
	require.Equal(t, []string{
		"authenticate " + q + "index", "authenticate " + q + "show", "authenticate " + q + "update",
		"load_user " + q + "show", "load_user " + q + "update",
	}, callbacks)
}

func TestRebuildExtractionOrderPreservesFirstWinnerAndGroupBoundaries(t *testing.T) {
	const file = "user_controller.ex"
	plug := func(from, payload string, line int) *graph.Edge {
		return &graph.Edge{From: from, To: "plug", Kind: graph.EdgeCalls, FilePath: file, Line: line,
			Meta: map[string]any{"dispatch_macro": "plug", "phoenix_plug": "plug", "payload": payload}}
	}
	first, loser := plug("z", "first", 3), plug("z", "loser", 3)
	other := plug("a", "other", 3)
	earlier := plug("b", "earlier declaration slot", 2)
	sentinel := &graph.Edge{From: "file", To: "module", Kind: graph.EdgeDefines, FilePath: file}
	last := plug("a", "non-adjacent plug slot", 3)
	edges := []*graph.Edge{earlier, first, other, loser, sentinel, last}
	canonicalizeRebuildExtractionEdges(file, "elixir", edges)
	require.Equal(t, []*graph.Edge{earlier, other, first, loser, sentinel, last}, edges)
	require.Equal(t, graph.EdgeIdentityFor(first), graph.EdgeIdentityFor(loser))
	build, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "head"), store_pebble.FullProfile)
	require.NoError(t, err)
	defer func() { require.NoError(t, build.Close()) }()
	require.NoError(t, build.AddRebuildDeferredFile("", store_pebble.ParseFacts{
		File: graph.FileMetaRow{FilePath: file}, Edges: edges, EffectiveLanguage: "elixir",
	}, nil))
	winner, err := build.RebuildView().Edge(t.Context(), graph.EdgeIdentityFor(first))
	require.NoError(t, err)
	require.NotNil(t, winner)
	require.Equal(t, "first", winner.Meta["payload"])
}
