package store_sqlite

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestW3R51CloneSQLitePhysicalCustody(t *testing.T) {
	ctx := t.Context()
	s, err := Open(filepath.Join(t.TempDir(), "fixture.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	const id = "a.go::F"
	const foreignID = "other.go::F"
	s.AddBatch([]*graph.Node{
		{ID: id, FilePath: "a.go", Name: "F", Kind: graph.KindFunction, Meta: map[string]any{
			"clone_shingles": []uint64{0x8877665544332211}, "clone_tokens": 87,
		}},
		{ID: foreignID, RepoPrefix: "other", FilePath: "other.go", Name: "F", Kind: graph.KindFunction, Meta: map[string]any{
			"clone_shingles": []uint64{9}, "clone_tokens": 91,
		}},
	}, nil)
	observe := func(wantInitialized bool) []W3R51CloneSQLiteRow {
		t.Helper()
		var got []W3R51CloneSQLiteRow
		gen, initialized, err := s.W3R51VisitCloneCorpus(ctx, "", func(row W3R51CloneSQLiteRow) error {
			got = append(got, row)
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, wantInitialized, initialized)
		require.Len(t, got, 1)
		require.Equal(t, []W3R51CloneSQLiteRow{{
			ViewGen: gen, ID: id, NodeFile: "a.go", NodeKind: graph.KindFunction, TokenCount: 87,
			Shingles: []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88},
			Signature: got[0].Signature, NodeSignature: got[0].NodeSignature,
		}}, got)
		return got
	}
	row := observe(false)[0]
	require.Nil(t, row.Signature, "pending is SQL NULL")
	require.Nil(t, row.NodeSignature)
	require.NoError(t, s.BulkSetCloneSignatures("", []graph.CloneCorpusSignatureUpdate{{NodeID: id}}))
	row = observe(true)[0]
	require.NotNil(t, row.Signature)
	require.Empty(t, *row.Signature, "a drop is present-empty in the sidecar")
	require.Nil(t, row.NodeSignature, "a drop has no promoted stamp")

	require.NoError(t, s.BulkSetCloneSignatures("", []graph.CloneCorpusSignatureUpdate{{NodeID: id, Signature: "stamp"}}))
	row = observe(true)[0]
	require.NotNil(t, row.Signature)
	require.NotNil(t, row.NodeSignature)
	require.Equal(t, "stamp", *row.Signature)
	require.Equal(t, "stamp", *row.NodeSignature)
	before, err := s.CloneCorpusPage("", "", 10)
	require.NoError(t, err)
	require.Equal(t, row, observe(true)[0])
	after, err := s.CloneCorpusPage("", "", 10)
	require.NoError(t, err)
	require.Equal(t, before, after, "observation must not change the sidecar")

	// Inject one bad sidecar through the writer; the observer stays read-only.
	moved, err := s.writerDB.ExecContext(ctx, `UPDATE clone_shingles SET repo_prefix = '' WHERE view_gen = ? AND repo_prefix = 'other' AND node_id = ?`, s.viewGen, foreignID)
	require.NoError(t, err)
	count, err := moved.RowsAffected()
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	var ids []string
	_, _, err = s.W3R51VisitCloneCorpus(ctx, "", func(row W3R51CloneSQLiteRow) error {
		ids = append(ids, row.ID)
		return nil
	})
	require.ErrorContains(t, err, "wrong callable owner")
	require.Equal(t, []string{id}, ids, "a foreign-owner row is never yielded")
}
