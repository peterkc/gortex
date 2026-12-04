package store_pebble

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
)

// The actual writer must not attribute a stationary byte-identical incumbent
// to the candidate. Check the admitted writer's physical key and raw bytes.
func TestFallbackAuditV7AcceptedContractWriter(t *testing.T) {
	b, err := OpenBuild(t.TempDir(), FullProfile)
	require.NoError(t, err)
	defer func() { require.NoError(t, b.Close()) }()
	n := testContractRow()
	n.Meta["contract_meta"] = map[string]any{"response_type": "types.go::Item"}
	owner := &graph.Edge{From: "handler.go::Serve", To: n.ID, Kind: graph.EdgeProvides, FilePath: "routes.go", Line: 9,
		Meta: map[string]any{"contract_owner_meta": n.Meta["contract_meta"]}}
	incumbent := *owner
	incumbent.Line++
	old, err := encodeEdgeRecord(&incumbent, appendContractRowMetadata)
	require.NoError(t, err)
	require.NoError(t, b.writeEdgeRecord(&incumbent, pendingEdgeKey(&incumbent), old, rebuildEdgeCustody{}, false))
	route := *owner
	route.Kind = graph.EdgeHandlesRoute

	o := rebuildfallbackaudit.StartExact(nil)
	defer o.Stop()
	batch := RebuildContractBatch{Nodes: []*graph.Node{n}, Edges: []*graph.Edge{owner, &incumbent, &route}}
	decision := rebuildfallbackaudit.FieldSite{FilePath: "routes.go", SymbolID: owner.From, Name: "item", ContractID: n.ID, Field: "response_type", TypeID: "types.go::Item"}
	batch.TagV7Fields([]rebuildfallbackaudit.FieldSite{decision})
	require.NoError(t, b.writeContractBatch(t.Context(), batch, nil))
	gotOld, err := pendingGet(b.pending, pendingEdgeKey(&incumbent), copyValue)
	require.NoError(t, err)
	require.Equal(t, old, gotOld)
	for _, tier := range []rebuildfallbackaudit.Tier{rebuildfallbackaudit.V1, rebuildfallbackaudit.V2, rebuildfallbackaudit.V3, rebuildfallbackaudit.V4, rebuildfallbackaudit.V5, rebuildfallbackaudit.V6, rebuildfallbackaudit.V7, rebuildfallbackaudit.V8, rebuildfallbackaudit.V10} {
		rebuildfallbackaudit.Complete(tier)
	}
	rebuildfallbackaudit.Finish()
	rows, ok := o.ExactRows()
	require.True(t, ok)
	want := make(map[string]string)
	for _, key := range [][]byte{pendingNodeKey(n.ID), pendingEdgeKey(owner)} {
		raw, err := pendingGet(b.pending, key, copyValue)
		require.NoError(t, err)
		require.NotEmpty(t, raw)
		digest := sha256.Sum256(raw)
		physical := key
		if key[0] == familyEdge {
			physical = outEdgeKey(owner, edgeIdentity(owner))
		}
		want[hex.EncodeToString(physical)] = hex.EncodeToString(digest[:])
	}
	require.Len(t, rows, 2)
	for _, row := range rows {
		require.Equal(t, want[row.Key], row.SHA256)
		require.Equal(t, []rebuildfallbackaudit.FieldSite{decision}, row.Fields)
		delete(want, row.Key)
	}
	require.Empty(t, want)
}

func TestFallbackAuditV7FieldRowCapsInvalidate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		used  int
		slots int
	}{
		{"slots", 0, RebuildV7FieldSlotCap + 1},
		{"bytes", rebuildV7FieldByteCap - 129, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := rebuildfallbackaudit.StartExact(nil)
			defer o.Stop()
			r := RebuildContractRecords{v7Bytes: tc.used}
			r.saveV7Fields([]byte("x"), make([]rebuildfallbackaudit.FieldSite, tc.slots))
			require.Empty(t, r.v7Fields)
			require.Equal(t, tc.used, r.v7Bytes)
			require.True(t, o.Stop().Invalid[rebuildfallbackaudit.V7])
		})
	}
}
