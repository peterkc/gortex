package store_pebble

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRouteCompletenessAndIsolationAreIndependent(t *testing.T) {
	legacy := Witness{Profile: FullProfile, Stage: StageSearch, Relations: &RelationCoverage{}, Contracts: &ContractCoverage{}}
	require.True(t, completeRoute(legacy), "legacy search has both declarations")
	require.True(t, reusableRoute(legacy), "legacy search with no deferred languages can be reused")
	for _, tc := range []struct {
		name string
		edit func(*Witness)
	}{
		{"missing relations", func(w *Witness) { w.Relations = nil }},
		{"missing contracts", func(w *Witness) { w.Contracts = nil }},
		{"not yet search", func(w *Witness) { w.Stage = StageDerived }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := legacy
			tc.edit(&w)
			require.False(t, completeRoute(w), "all completeness checks are required")
		})
	}
	partial := legacy
	partial.Stage = StageDerived
	require.False(t, reusableRoute(partial), "reusability first requires complete search")
	mixed := legacy
	mixed.Relations = &RelationCoverage{DeferredLanguages: []string{"python"}}
	require.False(t, reusableRoute(mixed), "legacy mixed coverage does not prove isolation")
	mixed.Relations.IsolationChecked = true
	require.True(t, reusableRoute(mixed), "checked isolation allows declared deferred languages")
}
