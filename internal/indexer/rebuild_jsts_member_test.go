package indexer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildJSTSMemberCheckoutCuts(t *testing.T) {
	rebuildJSTSCheckoutCuts(t, false, map[string]string{
		"app/use.js": `export function member(obj) { return obj.work(); }
export function collision(obj) { return obj.map(); }`,
		"app/decoy.js": `export function work() {} export function map() {}`,
	}, func(s *store_pebble.Snapshot, stage store_pebble.Stage) {
		assert.Equal(t, []string{"unresolved::*.work"}, rebuildJSTSCheckoutTargets(s.GetOutEdges("app/use.js::member"), graph.EdgeCalls), "%v member target", stage)
		assert.Equal(t, []string{"unresolved::*.map"}, rebuildJSTSCheckoutTargets(s.GetOutEdges("app/use.js::collision"), graph.EdgeCalls), "%v builtin collision target", stage)
	})
}
