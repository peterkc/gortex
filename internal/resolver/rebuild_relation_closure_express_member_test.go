package resolver

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildRelationClosureExpressHeldMember(t *testing.T) {
	class := closureFrameworkNode("lib/controllers/user.ts", "UsersController", "typescript", graph.KindType)
	live := closureFrameworkNode("lib/controllers/list.ts", "list", "typescript", graph.KindMethod)
	held := closureFrameworkNode("legacy/Users.java", "list", "java", graph.KindFunction)
	memberOf := func(method *graph.Node) *graph.Edge {
		return &graph.Edge{From: method.ID, To: class.ID, Kind: graph.EdgeMemberOf, FilePath: method.FilePath}
	}
	// Both MemberOf edges use the same class name. There is intentionally
	// no held class declaration: that would independently seed the site.
	// Express indexes functions with MemberOf too. Use that kind for the
	// held member so the independent interface method-set key cannot mark list.
	facts := []store_pebble.ParseFacts{
		closureFrameworkFacts(class), closureFrameworkFacts(live, memberOf(live)), closureFrameworkFacts(held, memberOf(held)),
	}
	t.Run("with site", func(t *testing.T) {
		caller := closureFrameworkNode("app/routes.ts", "Register", "typescript", graph.KindFunction)
		call := &graph.Edge{From: caller.ID, To: "unresolved::list", Kind: graph.EdgeCalls, FilePath: caller.FilePath,
			Meta: map[string]any{"express_handler_ref": true, "express_ref_class": "UsersController", "express_ref_method": "list"}}
		withSite := append(facts, closureFrameworkFacts(caller, call))
		full := crossPassNative(withSite, true)
		require.Zero(t, ResolveExpressHandlers(full))
		require.Len(t, full.GetOutEdges(caller.ID), 1)
		require.Equal(t, call.To, full.GetOutEdges(caller.ID)[0].To)
		isolated := crossPassNative(withSite, false)
		require.Equal(t, 1, ResolveExpressHandlers(isolated))
		require.Len(t, isolated.GetOutEdges(caller.ID), 1)
		require.Equal(t, live.ID, isolated.GetOutEdges(caller.ID)[0].To)
		snap := sealFrameworkClosure(t, frameworkClosureRulesFor(t, SynthExpressResolve), withSite...)
		requireFrameworkClosure(t, snap, live, "java")
	})
	t.Run("without site", func(t *testing.T) {
		snap := sealFrameworkClosure(t, frameworkClosureRulesFor(t, SynthExpressResolve), facts...)
		requireFrameworkClosure(t, snap, live, "")
	})
}
