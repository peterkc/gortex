package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

type emptyCallerSelectedReader struct {
	*graph.Graph
}

func (emptyCallerSelectedReader) BFSAdmissionContext(context.Context, graph.BFSAdmissionRequest) (graph.BFSAdmissionSnapshot, bool, error) {
	return graph.BFSAdmissionSnapshot{}, false, nil
}

func TestRebuildMVPCallersEmptyEdgeShape(t *testing.T) {
	t.Setenv("GORTEX_TOOLS", "full")
	t.Setenv("GORTEX_LAZY_TOOLS", "0")
	root, nodes, impl := mvpCallersD61DynamicInput(t, nativeCallersDynamicSource, 12)
	const workspace = "callers-empty"
	for _, n := range nodes {
		n.WorkspaceID = workspace
	}
	edges := []*graph.Edge{impl}
	file := nativeCallersDynamicFile
	f := publishMVPCallerFixtureWithManifest(t, nodes, edges, 35, store_pebble.StageContracts, nil, []store_pebble.ManifestFile{dynamicFixtureManifest(file)})
	for _, tc := range []struct {
		name                 string
		wrap                 func(graph.Reader) graph.Reader
		excludeTests, scoped bool
		want                 string
	}{
		{name: "hop_set", want: "[]"},
		{name: "exclude_tests", excludeTests: true, want: "null"},
		{name: "scope_filter", excludeTests: true, scoped: true, want: "[]"},
		{name: "no_capability", wrap: func(r graph.Reader) graph.Reader { return struct{ graph.Reader }{r} }, want: "null"},
		{name: "selected_admission", wrap: func(r graph.Reader) graph.Reader { return emptyCallerSelectedReader{r.(*graph.Graph)} }, want: "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			native := mvpCallersD61Native(t, root, nodes, edges)
			pinned := mvpCallersD61Native(t, root, nil, nil)
			pinned.pinRebuildAllowsPilot = true
			pinned.pinRebuildSnapshot = func(context.Context) (RebuildSnapshotPin, error) {
				return (RebuildSnapshotPin{Snapshot: f.head.OpenSnapshotWithPublicationID(), CheckoutRoot: root, WorkspaceID: workspace}).WithPilotAdmission(), nil
			}
			if tc.wrap != nil {
				for _, srv := range []*Server{native, pinned} {
					srv.engine = srv.engine.WithReader(tc.wrap(srv.engine.Reader()))
				}
			}
			args := map[string]any{"id": nativeCallersRouteID, "format": "json", "repo": "*", "max_bytes": 0, "exclude_tests": tc.excludeTests}
			if tc.scoped {
				args["workspace"] = workspace
			}
			read := func(srv *Server) map[string]json.RawMessage {
				t.Helper()
				text := rebuildWireText(t, callToolFrame(t, srv, t.Context(), "get_callers", args), false)
				var body map[string]json.RawMessage
				require.NoError(t, json.Unmarshal([]byte(text), &body), text)
				return body
			}
			want, got := read(native), read(pinned)
			require.Contains(t, got, "freshness")
			require.Equal(t, tc.want, string(want["edges"]), "Native empty-edge bytes")
			require.Equal(t, want["edges"], got["edges"], "pinned empty-edge bytes must match Native")
		})
	}
}
