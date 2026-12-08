package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/query"
)

const (
	nativeCallersDynamicFile   = "dispatch.ts"
	nativeCallersRouteID       = nativeCallersDynamicFile + "::LocalRouter.route"
	nativeCallersDirectID      = nativeCallersDynamicFile + "::LocalRouter.direct"
	nativeCallersCandidateID   = nativeCallersDynamicFile + "::key"
	nativeCallersDynamicSource = `interface Router {
  route(key: string, payload: string): string;
  direct(payload: string): string;
}

const handlers: Record<string, (payload: string) => string> = { key };
function key(payload: string): string { return payload; }

class LocalRouter implements Router {
  route(key: string, payload: string): string {
    return handlers[key](payload);
  }
  direct(payload: string): string {
    return key(payload);
  }
}
`
)

func newNativeCallersDynamicFixture(t *testing.T) (*Server, string) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, nativeCallersDynamicFile), []byte(nativeCallersDynamicSource), 0o600); err != nil {
		t.Fatalf("write dispatch source: %v", err)
	}

	g := graph.New()
	g.AddNode(&graph.Node{ID: nativeCallersCandidateID, Kind: graph.KindFunction, Name: "key", FilePath: nativeCallersDynamicFile, StartLine: 7, EndLine: 7})
	// Both methods have the graph trigger. Only route has a computed call in its body.
	for _, method := range []struct {
		id, name         string
		decl, start, end int
	}{
		{nativeCallersRouteID, "route", 2, 10, 12},
		{nativeCallersDirectID, "direct", 3, 13, 15},
	} {
		iface := nativeCallersDynamicFile + "::Router." + method.name
		g.AddNode(&graph.Node{ID: iface, Kind: graph.KindMethod, Name: method.name, FilePath: nativeCallersDynamicFile, StartLine: method.decl, EndLine: method.decl})
		g.AddNode(&graph.Node{ID: method.id, Kind: graph.KindMethod, Name: method.name, FilePath: nativeCallersDynamicFile, StartLine: method.start, EndLine: method.end})
		g.AddEdge(&graph.Edge{From: method.id, To: iface, Kind: graph.EdgeImplements, FilePath: nativeCallersDynamicFile, Line: method.start})
	}

	logger := zap.NewNop()
	idx := indexer.New(g, parser.NewRegistry(), config.IndexConfig{}, logger)
	idx.SetRootPath(root)
	return NewServer(query.NewEngine(g), g, idx, nil, logger, nil), root
}

func TestGetCallersNativeDynamicBoundaries(t *testing.T) {
	srv, _ := newNativeCallersDynamicFixture(t)
	for _, tc := range []struct {
		name, id, target string
		wantDynamic      []any
	}{
		{
			name: "route", id: nativeCallersRouteID, target: "dispatch.ts::Router.route",
			wantDynamic: []any{map[string]any{
				"site": "dispatch.ts:11", "form": "computed_member", "key": "key",
				"candidates": []any{"dispatch.ts::key"},
			}},
		},
		{name: "direct", id: nativeCallersDirectID, target: "dispatch.ts::Router.direct"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := callToolFrame(t, srv, t.Context(), "get_callers", map[string]any{"id": tc.id, "format": "json"})
			var reply struct {
				Result *struct {
					IsError bool `json:"isError"`
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"result"`
			}
			require.NoError(t, json.Unmarshal([]byte(frame), &reply), frame)
			require.NotNil(t, reply.Result, frame)
			require.False(t, reply.Result.IsError, frame)
			require.NotEmpty(t, reply.Result.Content, frame)
			var payload map[string]any
			require.NoError(t, json.Unmarshal([]byte(reply.Result.Content[0].Text), &payload), frame)
			require.Equal(t, true, payload["lower_bound"])
			require.Equal(t, []any{map[string]any{
				"seed_id": tc.id, "seed_name": tc.name, "target": tc.target,
				"edge_kind": "implements", "reason": "interface_dispatch", "direction": "callers",
			}}, payload["boundaries"])
			if tc.wantDynamic == nil {
				require.NotContains(t, payload, "dynamic_boundaries")
				return
			}
			require.Equal(t, tc.wantDynamic, payload["dynamic_boundaries"])
		})
	}
}
