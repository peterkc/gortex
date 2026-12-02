package store_pebble

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestW3BPlusMixedCoverage(t *testing.T) {
	ctx := t.Context()
	owner := ownerTestInit(t)
	scope := RebuildIsolationAffectedScope{FilePath:"b.ts",SupportedLanguage:"typescript",DeferredLanguage:"python",Cause:"clone-corpus"}
	stages := ownerIsolationStages(t,routeTestSource,[]RebuildIsolationAffectedScope{scope},[]string{"python"})
	build,err := owner.begin(ctx,routeTestOldLease,nil,stages[0].Witness); require.NoError(t,err)
	t.Cleanup(func(){require.NoError(t,build.head.Close())})
	ownerTestPublish(t,build,stages[:2]); _,err=stageRead(t,build.head).W3BPlusCoverage(ctx); require.ErrorContains(t,err,"missing checked Relations")
	ownerTestPublish(t,build,stages[2:])
	snap := stageRead(t,build.head)
	row,err := snap.W3BPlusCoverage(ctx); require.NoError(t,err)
	for _,name := range []string{"all","selected"} {
		answer := row[name].(map[string]any); require.Equal(t,false,answer["complete"]); require.Equal(t,"ErrLinksNotAvailable",answer["error_type"])
		require.Equal(t,[]string{"python"},answer["languages"]); affected := answer["affected"].([]RebuildIsolationAffectedScope)
		require.Len(t,affected,1); require.Equal(t,"b.ts",affected[0].FilePath)
	}
	require.Equal(t,true,row["selected_file"].(map[string]any)["complete"])
	canceled,cancel := context.WithCancel(ctx); cancel()
	_,err=snap.W3BPlusCoverage(canceled); require.ErrorIs(t,err,context.Canceled)
}
