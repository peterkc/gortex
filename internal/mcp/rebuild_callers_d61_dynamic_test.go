package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/query"
	"go.uber.org/zap"
)

func TestRebuildMVPCallersD61OutgoingCutoff(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	const site = "    return handlers[key](payload);\n"
	const cutoffLine = 61 // 50 Calls at lines 11–60 precede this line.
	text := strings.Replace(nativeCallersDynamicSource, site, strings.Repeat("    key(payload);\n", 50)+site, 1)
	for _, tc := range []struct {
		name                     string
		implementsLine, callLine int
	}{
		{"tied", cutoffLine, cutoffLine},
		{"distinct_implements_inside", cutoffLine, cutoffLine + 1},
		{"distinct_implements_outside", cutoffLine + 1, cutoffLine},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, nodes, impl := mvpCallersD61DynamicInput(t, text, 62)
			impl.Line = tc.implementsLine
			call := func(line int) *graph.Edge {
				return &graph.Edge{From: impl.From, To: nativeCallersCandidateID, Kind: graph.EdgeCalls, FilePath: impl.FilePath, Line: line, Origin: graph.OriginASTResolved, Confidence: 1}
			}
			var prefix []*graph.Edge
			for line := 11; line < cutoffLine; line++ {
				prefix = append(prefix, call(line))
			}
			lastCall := call(tc.callLine)
			// The independent Native graphs use insertion order. At line 61
			// the frozen D61 vectors (keys.go) are 1b088812476f0005… for
			// the Call and a8aeb63ec26137ed… for Implements. Only swap the
			// fixture's cutoff pair for the forced Native control.
			first, second := impl, lastCall
			if impl.Line > lastCall.Line {
				first, second = lastCall, impl
			}
			edges := append(prefix, first, second)
			original := mvpCallersD61DynamicWire(t, mvpCallersD61Native(t, root, nodes, edges))
			forced := original
			tied := impl.Line == lastCall.Line
			if tied {
				forced = mvpCallersD61DynamicWire(t, mvpCallersD61Native(t, root, nodes, append(slices.Clone(prefix), second, first)))
			}
			got := mvpCallersD61PinnedWire(t, root, text, nodes, edges)
			require.Equal(t, forced, got, "pinned outgoing cutoff must match the forced D61 Native bytes")

			var nativeFields, forcedFields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(original), &nativeFields))
			require.NoError(t, json.Unmarshal([]byte(forced), &forcedFields))
			for _, key := range []string{"boundaries", "lower_bound", "dynamic_boundaries"} {
				if tc.implementsLine <= tc.callLine {
					require.Contains(t, nativeFields, key)
				} else {
					require.NotContains(t, nativeFields, key)
				}
				if tied {
					require.NotContains(t, forcedFields, key)
					delete(nativeFields, key)
				}
			}
			// One D61 boundary-section difference, not three independent
			// differences. No other top-level member may change.
			require.Equal(t, nativeFields, forcedFields)
		})
	}
}

func TestRebuildMVPCallersSameNameDynamicCandidates(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	const second = nativeCallersDynamicFile + "::Other.key"
	text := nativeCallersDynamicSource + "class Other { key(payload: string) { return payload; } }\n"
	root, nodes, impl := mvpCallersD61DynamicInput(t, text, 12)
	nodes = append(nodes, &graph.Node{ID: second, Kind: graph.KindMethod, Name: "key", FilePath: impl.FilePath, Language: "typescript", StartLine: 17, EndLine: 17})
	edges := []*graph.Edge{impl}
	candidateIDs := func(body string) []string { return mvpCallersD61CandidateIDs(t, body) }
	native := candidateIDs(mvpCallersD61DynamicWire(t, mvpCallersD61Native(t, root, nodes, edges)))
	require.ElementsMatch(t, []string{second, nativeCallersCandidateID}, native)
	pinned := mvpCallersD61DynamicPin(t, root, text, nodes, edges)
	first := mvpCallersD61DynamicWire(t, pinned)
	again := mvpCallersD61DynamicWire(t, pinned)
	require.ElementsMatch(t, native, candidateIDs(first), "same-name candidates must have Native membership")
	require.Equal(t, candidateIDs(first), candidateIDs(again), "pinned candidate order must be stable across requests")
}

func TestRebuildMVPCallersD61DynamicCandidateCap(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	// In a single shard, real Native's exact-name lookup returns insertion
	// order. This makes the difference independent of the host's CPU count.
	t.Setenv("GORTEX_GRAPH_SHARDS", "1")
	var text strings.Builder
	text.WriteString(nativeCallersDynamicSource)
	var later []*graph.Node
	var ids []string
	for i := range 9 {
		name := fmt.Sprintf("Alt%d", i)
		fmt.Fprintf(&text, "class %s { key(payload: string) { return payload; } }\n", name)
		id := nativeCallersDynamicFile + "::" + name + ".key"
		ids = append(ids, id)
		later = append(later, &graph.Node{ID: id, Kind: graph.KindMethod, Name: "key", Language: "typescript", FilePath: nativeCallersDynamicFile, StartLine: 17 + i, EndLine: 17 + i})
	}
	root, nodes, impl := mvpCallersD61DynamicInput(t, text.String(), 12)
	// Native sees the original function first. D61 sees the nine methods
	// first in ID order; adding all ten definitions is essential at cap 8.
	firstCandidate := len(nodes) - 1
	nodes = append(nodes, later...)
	edges := []*graph.Edge{impl}
	original := mvpCallersD61DynamicWire(t, mvpCallersD61Native(t, root, nodes, edges))
	forcedNodes := slices.Clone(nodes)
	slices.SortFunc(forcedNodes[firstCandidate:], func(a, b *graph.Node) int { return strings.Compare(a.ID, b.ID) })
	forced := mvpCallersD61DynamicWire(t, mvpCallersD61Native(t, root, forcedNodes, edges))
	originalIDs, forcedIDs := mvpCallersD61CandidateIDs(t, original), mvpCallersD61CandidateIDs(t, forced)
	require.Equal(t, append([]string{nativeCallersCandidateID}, ids[:7]...), originalIDs)
	require.Equal(t, ids[:8], forcedIDs) // Alt7 replaces key; Alt8 is outside both shortlists.
	originalList, err := json.Marshal(originalIDs)
	require.NoError(t, err)
	forcedList, err := json.Marshal(forcedIDs)
	require.NoError(t, err)
	require.Equal(t, strings.Replace(original, string(originalList), string(forcedList), 1), forced, "only the capped candidate list may differ from original Native")
	got := mvpCallersD61PinnedWire(t, root, text.String(), nodes, edges)
	require.Equal(t, forced, got, "capped pinned candidates must match forced D61 Native bytes")
}

func TestRebuildMVPCallersUnscopedEmptyEdges(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	root, nodes, impl := mvpCallersD61DynamicInput(t, nativeCallersDynamicSource, 12)
	edges := []*graph.Edge{impl}
	args := map[string]any{"id": nativeCallersRouteID, "format": "json", "max_bytes": 0, "repo": "*", "exclude_tests": true}
	native := rebuildWireJSON(t, mvpCallersD61Native(t, root, nodes, edges), "get_callers", args, false)
	pinned := rebuildWireJSON(t, mvpCallersD61DynamicPin(t, root, nativeCallersDynamicSource, nodes, edges), "get_callers", args, false)
	require.Contains(t, pinned, "freshness")
	for _, body := range []map[string]any{native, pinned} {
		require.Contains(t, body, "edges")
		require.Nil(t, body["edges"], "the unscoped walk keeps the original null shape")
	}
}

func mvpCallersD61CandidateIDs(t *testing.T, body string) []string {
	t.Helper()
	var wire struct {
		Dynamic []struct {
			Site, Form, Key string
			Candidates      []string
		} `json:"dynamic_boundaries"`
	}
	require.NoError(t, json.Unmarshal([]byte(body), &wire))
	require.Len(t, wire.Dynamic, 1)
	d := wire.Dynamic[0]
	require.Equal(t, "dispatch.ts:11", d.Site)
	require.Equal(t, "computed_member", d.Form)
	require.Equal(t, "key", d.Key)
	return d.Candidates
}

func mvpCallersD61DynamicInput(t *testing.T, text string, end int) (string, []*graph.Node, *graph.Edge) {
	t.Helper()
	file := nativeCallersDynamicFile
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, file), []byte(text), 0o600))
	iface := file + "::Router.route"
	return root, []*graph.Node{
		{ID: nativeCallersRouteID, Kind: graph.KindMethod, Name: "route", FilePath: file, Language: "typescript", StartLine: 10, EndLine: end},
		{ID: iface, Kind: graph.KindMethod, Name: "route", FilePath: file, Language: "typescript", StartLine: 2, EndLine: 2},
		{ID: nativeCallersCandidateID, Kind: graph.KindFunction, Name: "key", FilePath: file, Language: "typescript", StartLine: 7, EndLine: 7},
	}, &graph.Edge{From: nativeCallersRouteID, To: iface, Kind: graph.EdgeImplements, FilePath: file, Line: 10}
}

func mvpCallersD61Native(t *testing.T, root string, nodes []*graph.Node, edges []*graph.Edge) *Server {
	t.Helper()
	g := graph.New()
	for _, n := range nodes {
		row := *n
		g.AddNode(&row)
	}
	for _, e := range edges {
		row := *e
		g.AddEdge(&row)
	}
	logger := zap.NewNop()
	idx := indexer.New(g, parser.NewRegistry(), config.IndexConfig{}, logger)
	idx.SetRootPath(root)
	return NewServer(query.NewEngine(g), g, idx, nil, logger, nil)
}

func mvpCallersD61DynamicPin(t *testing.T, root, text string, nodes []*graph.Node, edges []*graph.Edge) *Server {
	t.Helper()
	manifest := dynamicFixtureManifest(nativeCallersDynamicFile)
	manifest.Size, manifest.Content = int64(len(text)), blake3.Sum256([]byte(text))
	f := publishMVPCallerFixtureWithManifest(t, nodes, edges, 34, store_pebble.StageContracts, nil, []store_pebble.ManifestFile{manifest})
	// No Native graph contents are available for fall back.
	pinned := mvpCallersD61Native(t, root, nil, nil)
	pinMVPCallersDynamicFixture(pinned, f, root, "", nil)
	return pinned
}

func mvpCallersD61DynamicWire(t *testing.T, srv *Server) string {
	t.Helper()
	args := map[string]any{"id": nativeCallersRouteID, "format": "json", "max_bytes": 0}
	return rebuildWireText(t, callToolFrame(t, srv, t.Context(), "get_callers", args), false)
}

func mvpCallersD61PinnedWire(t *testing.T, root, text string, nodes []*graph.Node, edges []*graph.Edge) string {
	t.Helper()
	body := mvpCallersD61DynamicWire(t, mvpCallersD61DynamicPin(t, root, text, nodes, edges))
	// The uncapped renderer appends these two rider fields. Remove only
	// this suffix so field order and every non-rider byte stay under test.
	payload, suffix, ok := strings.Cut(body, `,"freshness":`)
	require.True(t, ok, body)
	var rider map[string]json.RawMessage
	require.NoError(t, json.Unmarshal([]byte(`{"freshness":`+suffix), &rider))
	require.Len(t, rider, 2)
	require.Contains(t, rider, "index")
	return payload + "}"
}
