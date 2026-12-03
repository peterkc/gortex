package resolver

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

// Held (deferred-language) C# receipts leave the pending graph when link
// isolation opens, before the exact-checkout tail runs external-call
// synthesis (#99), and only their declarations come back after it. The C#
// receiver demotion callback needs a live C# caller and target, so it cannot
// see them; a supported caller still reaches the synthesis reducer. The worker
// order (isolate in the file stages, #99 only in the private tail, restore
// after the tail) is pinned in the indexer package.
func TestRebuildExternalCallSynthesisNeverSeesHeldCSharp(t *testing.T) {
	ctx := t.Context()
	const terminal = "external::acme.tools"
	// The C# shape of TestRebuildExternalCallCSharpReceiverProof with an
	// unrelated receiver and owner: a live callback would demote this call.
	caller := rebuildEventNode("a.cs", "run", "csharp", "")
	method := rebuildEventNode("a.cs", "fetch", "csharp", "")
	method.ID, method.Kind = terminal, graph.KindMethod
	method.Meta = map[string]any{"receiver": "Owner"}
	receiver := rebuildEventNode("a.cs", "Receiver", "csharp", "")
	owner := rebuildEventNode("a.cs", "Owner", "csharp", "")
	receiver.Kind, owner.Kind = graph.KindType, graph.KindType
	cs := &graph.Edge{From: caller.ID, To: terminal, Kind: graph.EdgeCalls, FilePath: caller.FilePath,
		Origin: graph.OriginASTInferred, Meta: map[string]any{"receiver_type": receiver.Name}}
	csFacts := rebuildEventFacts(caller.FilePath, caller.Language, []*graph.Node{caller, method, receiver, owner}, cs)
	// A supported Go caller of a third-party package.
	goCaller := rebuildEventNode("z.go", "Run", "go", "")
	goEdge := &graph.Edge{From: goCaller.ID, To: "dep::acme.net::Send", Kind: graph.EdgeCalls, FilePath: goCaller.FilePath, Line: 3}
	goFacts := rebuildEventFacts(goCaller.FilePath, goCaller.Language, []*graph.Node{goCaller}, goEdge)

	b, err := store_pebble.OpenBuild(filepath.Join(t.TempDir(), "build"), store_pebble.FullProfile)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, b.Close()) })
	keep := func(string) (bool, error) { return true, nil }
	require.NoError(t, b.AddRebuildDeferredFile("", csFacts, keep))
	require.NoError(t, b.AddParsedFileSelected("", goFacts, keep, true))

	// Live, the C# rows reach the demotion branch: the fixture is not vacuous.
	demote, err := rebuildExternalCSharpDemotion(ctx, b.RebuildView(), cs, caller)
	require.NoError(t, err)
	require.True(t, demote, "the fixture must reach the C# demotion branch while it is live")

	require.NoError(t, b.IsolateRebuildLinks(ctx))
	view := b.RebuildView()
	for _, id := range []string{caller.ID, terminal, receiver.ID, owner.ID} {
		n, err := view.ExternalCallNode(ctx, id)
		require.NoError(t, err)
		require.Nil(t, n, "held C# node %s is visible to external-call synthesis", id)
	}
	var live []string
	require.NoError(t, view.VisitExternalCallNodes(ctx, func(n *graph.Node) bool {
		return n.Language == "csharp"
	}, func(n *graph.Node) error {
		live = append(live, n.ID)
		return nil
	}))
	require.Empty(t, live, "no C# node is live while #99 runs")
	require.NoError(t, view.VisitGuardOutgoing(ctx, caller.ID, graph.EdgeCalls, func(e *graph.Edge) error {
		return fmt.Errorf("held C# call %s -> %s is live while #99 runs", e.From, e.To)
	}))
	demote, err = rebuildExternalCSharpDemotion(ctx, view, cs, caller)
	require.NoError(t, err)
	require.False(t, demote, "the C# demotion callback finds no live C# target")

	count, err := runRebuildExternalCallSynthesisTest(ctx, b, rebuildGRPCReceipts(goFacts), true, nil)
	require.NoError(t, err)
	require.EqualValues(t, 1, count, "the supported caller still reaches the synthesis reducer")
	var goTargets []string
	for _, e := range rebuildEventSavedRows(t, b).edges {
		if e.From == goCaller.ID && e.Kind == graph.EdgeCalls {
			goTargets = append(goTargets, e.To)
		}
	}
	require.Equal(t, []string{"external-call::dep::acme.net"}, goTargets)

	require.NoError(t, b.RestoreRebuildDeclarations(ctx))
	view = b.RebuildView()
	restored, err := view.ExternalCallNode(ctx, caller.ID)
	require.NoError(t, err)
	require.NotNil(t, restored, "the held C# caller declaration comes back after the tail")
	target, err := view.ExternalCallTarget(ctx, terminal)
	require.NoError(t, err)
	require.NotNil(t, target, "the held C# target declaration comes back after the tail")
	require.Equal(t, "Owner", target.Meta["receiver"])
}
