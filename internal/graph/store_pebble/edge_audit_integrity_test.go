package store_pebble

import (
	"fmt"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestPebbleEdgeAuditGraphIntegrity(t *testing.T) {
	ctx := t.Context()
	worker, head, base, owner, _, _, _ := relationsStageFixture(t, FullProfile)
	other := &graph.Node{ID: "other.go::Foreign", Name: "Foreign", Kind: graph.KindFunction, RepoPrefix: "peer", Language: "go", FilePath: "other.go"}
	worker.AddNode(other)
	relations, err := worker.PrepareRelations(ctx, t.TempDir(), base, nil)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, relations)
	require.NoError(t, err)
	clean := stageRead(t, head)
	wantClean := graph.StructuralIntegrityExactAudit{Status: graph.StructuralAuditSupported}
	audit, err := clean.AuditRebuildStructuralIntegrity(ctx, "old", 2)
	require.NoError(t, err)
	// The legal node-free unresolved Call is not a diagnostic.
	require.Equal(t, wantClean, audit)

	// The normal writer rejects these structural targets. Inject decodable
	// diagnostic rows only in this scratch head, and pin a new snapshot.
	first := graph.Edge{From: owner.ID, To: "A#local:x", Kind: graph.EdgeImplements, FilePath: owner.FilePath, Line: 90, Origin: "AST_RESOLVED"}
	second := first
	second.To, second.Line = "B#local:y", 1
	third := first
	third.To, third.Line = "C#param:z", 2
	foreign := third
	foreign.From = other.ID
	cross := third
	cross.Line, cross.CrossRepo = 3, true
	for _, edge := range []*graph.Edge{&second, &third, &first, &foreign, &cross} {
		raw, err := encodeEdge(edge)
		require.NoError(t, err)
		require.NoError(t, head.db.Set(outEdgeKey(edge, edgeIdentity(edge)), raw, pebble.Sync))
	}
	current := stageRead(t, head)
	audit, err = current.AuditRebuildStructuralIntegrity(ctx, "old", 2)
	require.NoError(t, err)
	require.Equal(t, graph.StructuralIntegrityExactAudit{
		Status:    graph.StructuralAuditSupported,
		TotalRows: 3,
		Groups: []graph.StructuralIntegrityExactGroup{
			{Repo: "old", Kind: graph.EdgeImplements, Reason: graph.StructuralReasonLocalTarget, Origin: "ast_resolved", Count: 2},
			{Repo: "old", Kind: graph.EdgeImplements, Reason: graph.StructuralReasonParameterTarget, Origin: "ast_resolved", Count: 1},
		},
		Samples: []graph.StructuralIntegrityExactSample{
			{Repo: "old", Kind: graph.EdgeImplements, Reason: graph.StructuralReasonLocalTarget, Origin: "ast_resolved", From: owner.ID, To: first.To, FilePath: owner.FilePath, Line: 90},
			{Repo: "old", Kind: graph.EdgeImplements, Reason: graph.StructuralReasonLocalTarget, Origin: "ast_resolved", From: owner.ID, To: second.To, FilePath: owner.FilePath, Line: 1},
		},
		Truncated: true,
	}, audit)
	stillClean, err := clean.AuditRebuildStructuralIntegrity(ctx, "old", 2)
	require.NoError(t, err)
	require.Equal(t, wantClean, stillClean)

	// A damaged row must not be mistaken for zero diagnostics, even if
	// the cursor previously saw valid rows.
	require.NoError(t, head.db.Set(outEdgeKey(&first, edgeIdentity(&first)), []byte("damaged"), pebble.Sync))
	damaged := stageRead(t, head)
	got, err := damaged.AuditRebuildStructuralIntegrity(ctx, "old", 2)
	require.Error(t, err)
	require.Zero(t, got)

	raw, err := encodeEdge(&second)
	require.NoError(t, err)
	require.NoError(t, head.db.Set(outEdgeKey(&first, edgeIdentity(&first)), raw, pebble.Sync))
	mismatched := stageRead(t, head)
	got, err = mismatched.AuditRebuildStructuralIntegrity(ctx, "old", 2)
	require.ErrorContains(t, err, "structural audit edge differs from its key")
	require.Zero(t, got)
}

func TestPebbleEdgeAuditIntegritySampleCap(t *testing.T) {
	ctx := t.Context()
	worker, head, base, owner, _, _, _ := relationsStageFixture(t, FullProfile)
	relations, err := worker.PrepareRelations(ctx, t.TempDir(), base, nil)
	require.NoError(t, err)
	_, err = head.PublishStage(ctx, relations)
	require.NoError(t, err)

	const rows = 102
	// Insert in reverse target order. The shared file/from keys and reversed
	// line numbers make the raw scan order differ from the native sample order.
	want := make([]graph.StructuralIntegrityExactSample, 100)
	for i := rows - 1; i >= 0; i-- {
		e := graph.Edge{From: owner.ID, To: fmt.Sprintf("D%03d#local:x", i), Kind: graph.EdgeImplements,
			FilePath: owner.FilePath, Line: rows - i, Origin: graph.OriginASTResolved}
		raw, err := encodeEdge(&e)
		require.NoError(t, err)
		require.NoError(t, head.db.Set(outEdgeKey(&e, edgeIdentity(&e)), raw, pebble.Sync))
		if i < len(want) {
			want[i] = graph.StructuralIntegrityExactSample{Repo: "old", Kind: e.Kind, Reason: graph.StructuralReasonLocalTarget,
				Origin: e.Origin, From: e.From, To: e.To, FilePath: e.FilePath, Line: e.Line}
		}
	}
	snap := stageRead(t, head)
	got, err := snap.AuditRebuildStructuralIntegrity(ctx, "old", rows)
	require.NoError(t, err)
	require.Equal(t, uint64(rows), got.TotalRows)
	require.Len(t, got.Samples, 100) // cap-off and cap-101 mutants
	require.Equal(t, want, got.Samples)
	require.True(t, got.Truncated)
}
