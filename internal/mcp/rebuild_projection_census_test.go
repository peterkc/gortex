package mcp

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/graphview"
	"github.com/zzet/gortex/internal/testutil/rebuildprojection"
)

// Invoked by TestRebuildB4WholeGraphProjectionParity/async_contracts with its
// settled fixture, so this does not re-create either side of the comparison.
func TestRebuildB4ComposedProjectionCensus(t *testing.T) {
	var anyInput bool
	inputs := make(map[string]string)
	for _, key := range []string{"ROOT", "HEAD", "INCARNATION", "PUBLICATION", "ATTACHMENT"} {
		value, present := os.LookupEnv("GORTEX_TEST_PROJECTION_" + key)
		inputs[key] = value
		anyInput = anyInput || present
	}
	if !anyInput {
		t.Skip("requires the settled daemon projection fixture")
	}
	for key, value := range inputs {
		require.NotEmpty(t, value, "missing census input %s", key)
	}
	root := inputs["ROOT"]
	require.True(t, filepath.IsAbs(root) && filepath.IsAbs(inputs["HEAD"]), "census paths must be absolute")
	require.FileExists(t, filepath.Join(root, "store.sqlite"))
	expectedAttachment, err := strconv.ParseInt(inputs["ATTACHMENT"], 10, 64)
	require.NoError(t, err)
	require.Positive(t, expectedAttachment)
	native, err := store_sqlite.Open(filepath.Join(root, "store.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, native.Close()) })
	mat := &graphview.Materializer{Store: native, Catalog: native.Catalog(), Leases: graphview.NewLeaseManager()}
	view, err := mat.OpenSelectedContractAnalysis(t.Context(), nil, "a", "")
	require.NoError(t, err)
	require.Equal(t, expectedAttachment, view.Attachment.PayloadGeneration)
	inventory, err := native.FileMetasForRepoContext(t.Context(), "a")
	require.NoError(t, err)
	var indexedPaths []string
	for _, file := range inventory {
		indexedPaths = append(indexedPaths, file.FilePath)
	}
	require.FileExists(t, filepath.Join(root, "a", "go.mod"))
	require.ElementsMatch(t, []string{"a/Dockerfile", "a/probe.go", "a/probe.ts", "a/producers.go", "a/route.go"}, indexedPaths,
		"Native async starts from indexed file metadata, which omits the committed go.mod")
	payload, err := view.NodesContext(t.Context(), graph.ContractProjectionRowLimit)
	require.NoError(t, err)
	require.Len(t, payload, 1)
	require.Equal(t, "env::PROJECTION_FIXTURE", payload[0].ID)
	binding := &contractAnalysisContext{views: map[string]*graphview.ContractAnalysisView{"a": view}}
	defer binding.close()
	served, err := binding.composedReader(t.Context(), view.Core)
	require.NoError(t, err)

	head, err := store_pebble.OpenHead(inputs["HEAD"], inputs["INCARNATION"], store_pebble.FullProfile)
	require.NoError(t, err)
	defer func() { require.NoError(t, head.Close()) }()
	snap := head.OpenSnapshotWithPublicationID()
	defer func() { require.NoError(t, snap.Close()) }()
	witness, id, err := snap.PublicationWithID()
	require.NoError(t, err)
	require.Equal(t, inputs["PUBLICATION"], fmt.Sprintf("%x", id))
	require.Equal(t, store_pebble.FullProfile, witness.Profile)
	require.Equal(t, store_pebble.StageSearch, witness.Stage)
	rebuildprojection.Assert(t, served, snap, func(n *graph.Node) { ProjectRebuildRowIdentity(n, "", "a", "a", "a") }, view.Core)
	require.NoError(t, view.Validate(t.Context()))
	fmt.Printf("settled Native attachment %d vs Full publication %x\n", expectedAttachment, id)
	t.Run("duplicate_tuple", func(t *testing.T) {
		const id = "env::PROJECTION_FIXTURE"
		row := served.GetNode(id)
		require.NotNil(t, row)
		require.Nil(t, view.Core.GetNode(id), "fixture starts with an async-only row")
		// The retired daemon no longer writes. Add the exact owned tuple to the
		// core only for this overlap control; the pinned attachment stays fixed.
		require.NoError(t, native.AddBatchChecked([]*graph.Node{row}, nil))
		require.NotNil(t, view.Core.GetNode(id))
		overlap := &contractAnalysisContext{views: binding.views}
		composed, err := overlap.composedReader(t.Context(), view.Core)
		require.NoError(t, err)
		count := 0
		for _, n := range composed.AllNodes() {
			if n.ID == id {
				count++
			}
		}
		require.Equal(t, 1, count)
		require.NoError(t, view.Validate(t.Context()))
	})
}
