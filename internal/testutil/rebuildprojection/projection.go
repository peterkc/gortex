// Package rebuildprojection compares projection identities in the isolated read fixture.
package rebuildprojection

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

type tuple [5]string

func identity(row *graph.Node) tuple {
	return tuple{row.ID, row.FilePath, row.RepoPrefix, row.WorkspaceID, row.ProjectID}
}

// The async composition masks these exact core producer rows; the legacy
// comparison must first find all three on both backends. No other category or
// path is covered by this fixture's named Native difference.
var asyncOnlyFull = map[tuple]graph.NodeKind{
	{"a/route::goframe::GET::/projection-parity", "a/route.go", "a", "a", "a"}: graph.KindContract,
	{"dep::example.invalid/b4fixturelib", "a/go.mod", "a", "a", "a"}:           graph.KindContract,
	{"a/cfg::env::PROJECTION_DOCKER_KEY", "a/Dockerfile", "a", "a", "a"}:       graph.KindConfigKey,
}

func Assert(t *testing.T, native graph.Reader, snap *store_pebble.Snapshot, project func(*graph.Node), asyncCore graph.Reader) {
	t.Helper()
	nodes := native.AllNodes()
	require.NotEmpty(t, nodes)
	full := snap.AllNodes()
	require.NoError(t, snap.ReadError())
	require.NotEmpty(t, full)

	want := make(map[tuple]int, len(nodes))
	visible := make(map[tuple]int, len(nodes))
	primary := graph.NodeScope{WorkspaceID: "a"}
	for _, row := range nodes {
		key := identity(row)
		want[key]++
		if primary.Allows(row) {
			visible[key]++
		}
	}
	for key, count := range want {
		if count != 1 {
			t.Errorf("duplicate Native tuple %q: count %d", key, count)
		}
	}
	actual := make(map[tuple]int, len(full))
	kinds := make(map[tuple]graph.NodeKind, len(full))
	for _, row := range full {
		project(row)
		key := identity(row)
		actual[key]++
		kinds[key] = row.Kind
	}
	for key, kind := range asyncOnlyFull {
		require.Equal(t, 1, actual[key], "full producer %q", key)
		require.Equal(t, kind, kinds[key], "full producer %q", key)
		if asyncCore == nil {
			require.Equal(t, 1, want[key], "legacy Native producer %q", key)
			continue
		}
		row := asyncCore.GetNode(key[0])
		require.NotNil(t, row, "async Native core producer %q", key)
		require.Equal(t, key, identity(row), "async Native core producer %q", key)
		require.Equal(t, kind, row.Kind, "async Native core producer %q", key)
		require.Zero(t, want[key], "named difference %q must still be necessary", key)
	}
	for key, count := range actual {
		if kind, approved := asyncOnlyFull[key]; asyncCore != nil && approved && count == 1 && kinds[key] == kind && want[key] == 0 {
			continue
		}
		if count != 1 || want[key] != count {
			t.Errorf("Full tuple %q: count %d, Native count %d", key, count, want[key])
		}
	}
	var matched, sentinels int
	for _, n := range nodes {
		if !primary.Allows(n) {
			continue
		}
		key := identity(n)
		if actual[key] == 0 && visible[key] == 1 && nativeOnlyGoTypeSentinel(n) {
			assertRetargetedSentinelEdges(t, native.GetInEdges(n.ID), snap)
			sentinels++
			continue
		}
		if visible[key] != 1 || actual[key] != visible[key] {
			t.Errorf("visible Native tuple %q: count %d, Full count %d", key, visible[key], actual[key])
		} else {
			matched++
		}
	}
	require.Positive(t, sentinels, "fixture must exercise the named sentinel difference")
	require.Equal(t, len(visible), matched+sentinels)
	require.NoError(t, snap.ReadError())
	fmt.Printf("Native census: %d; visible: %d; Full: %d\n", len(nodes), len(visible), len(full))
	requireProducers(t, "Native", nodes, asyncCore != nil)
	requireProducers(t, "Full", full, false)
}

// Native creates pathless builtin type sentinels for typed edges. Full keeps
// the same retargeted edge and deliberately does not store the sentinel node.
func nativeOnlyGoTypeSentinel(n *graph.Node) bool {
	name, ok := strings.CutPrefix(n.ID, n.RepoPrefix+"::builtin::go::type::")
	if !ok || name == "" || strings.Contains(name, "::") || n.RepoPrefix == "" {
		return false
	}
	if n.FilePath != "" {
		return false
	}
	return n.Kind == graph.KindBuiltin && n.Language == "go" && n.StartLine == 0 && n.EndLine == 0 &&
		n.Meta["builtin"] == true && n.Meta["builtin_kind"] == "type"
}

func assertRetargetedSentinelEdges(t *testing.T, incoming []*graph.Edge, snap *store_pebble.Snapshot) {
	t.Helper()
	require.NotEmpty(t, incoming, "a type sentinel must have a Native edge")
	for _, edge := range incoming {
		from, file := strings.TrimPrefix(edge.From, "a/"), strings.TrimPrefix(edge.FilePath, "a/")
		to := strings.TrimPrefix(edge.To, "a::")
		if !slices.ContainsFunc(snap.GetOutEdges(from), func(e *graph.Edge) bool {
			return e.From == from && e.To == to && e.Kind == edge.Kind && e.FilePath == file && e.Line == edge.Line
		}) {
			t.Errorf("missing retargeted edge for Native %s %s → %s at %s:%d", edge.Kind, edge.From, edge.To, edge.FilePath, edge.Line)
		}
	}
}

func requireProducers(t *testing.T, backend string, nodes []*graph.Node, async bool) {
	t.Helper()
	found := make(map[string]bool)
	for _, n := range nodes {
		switch {
		case strings.HasSuffix(n.ID, "probe.ts::ParityCaller"):
			found["TypeScript"] = true
		case strings.Contains(n.ID, "stdlib::") && n.Language == "go":
			found["Go stdlib"] = true
		case strings.HasPrefix(n.ID, "external-call::") && strings.Contains(n.ID, "b4fixturelib"):
			found["external call"] = true
		case n.Kind == graph.KindString && n.Meta["context"] == "process":
			found["process capability"] = true
		case n.Kind == graph.KindContract && (strings.Contains(n.ID, "projection-parity") || async && n.ID == "env::PROJECTION_FIXTURE"):
			found["contract"] = true
		case n.Kind == graph.KindConfigKey && n.Name == "PROJECTION_DOCKER_KEY":
			found["config key"] = true
		}
	}
	for _, want := range []string{"TypeScript", "Go stdlib", "external call", "process capability", "contract", "config key"} {
		if want == "config key" && async {
			continue // Checked separately against the unsuppressed Native core.
		}
		if !found[want] {
			t.Errorf("%s missing the %s producer control", backend, want)
		}
	}
}
