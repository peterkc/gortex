package indexer

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestW3R51CloneProductCheckedProducer(t *testing.T) {
	t.Setenv("W3_PRODUCT_CHILD", "1")
	t.Setenv("W3_R51_CL", "1")
	dir := t.TempDir()
	t.Setenv("W3_OUT", dir)
	build, _ := openRebuildTestFileStore(t)
	facts := rebuildCloneRelationFixture(t) // 1 raw, 3 signed-only; 2 direct pairs, 1 diffusion pair.
	receipts := seedRebuildCloneInputReceipts(t, build, facts...)
	stats, err := applyRebuildCloneRelations(t.Context(), build, receipts, rebuildClonePredecessors{}, 0.82)
	require.NoError(t, err)
	require.Equal(t, uint64(2), stats.Direct.Pairs)
	require.Equal(t, 1, stats.Diffused)

	f, err := os.Open(filepath.Join(dir, "r51-cl-product-checked.ndjson.gz"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, f.Close()) })
	z, err := gzip.NewReader(f)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, z.Close()) })
	dec := json.NewDecoder(z)
	type observed struct {
		Record         string   `json:"record"`
		ID             string   `json:"id"`
		Ordinal        uint64   `json:"ordinal"`
		Tokens         int      `json:"tokens"`
		Shingles       []uint64 `json:"shingles"`
		InputSignature *string  `json:"input_signature"`
		Signature      *string  `json:"signature"`
		A              string   `json:"a"`
		B              string   `json:"b"`
		Similarity     uint64   `json:"similarity_bits"`
		Inputs         uint64   `json:"input_rows"`
		Pairs          uint64   `json:"pair_rows"`
	}
	read := func() observed {
		t.Helper()
		var row observed
		require.NoError(t, dec.Decode(&row))
		return row
	}
	require.Equal(t, "begin", read().Record)
	var next uint64
	for _, fact := range facts {
		for _, want := range fact.Nodes {
			next++
			row := read()
			require.Equal(t, "checked-input", row.Record)
			require.Equal(t, next, row.Ordinal)
			require.Equal(t, want.ID, row.ID)
			require.Equal(t, want.Meta[cloneTokensMetaKey], row.Tokens)
			require.Equal(t, fact.Shingles[want.ID], row.Shingles)
			require.NotNil(t, row.Signature)
			if wantSig, ok := want.Meta[cloneSigMetaKey].(string); ok {
				require.NotNil(t, row.InputSignature)
				require.Equal(t, wantSig, *row.InputSignature)
				require.Equal(t, wantSig, *row.Signature)
			} else {
				require.Nil(t, row.InputSignature)
				n, err := build.RebuildView().Node(t.Context(), want.ID)
				require.NoError(t, err)
				require.NotContains(t, n.Meta, cloneTokensMetaKey)
				require.Equal(t, *row.Signature, n.Meta[cloneSigMetaKey])
			}
		}
	}
	require.Equal(t, uint64(4), next)
	for _, want := range []observed{
		{Record: "direct-pair", Ordinal: 1, A: "b.go::F", B: "c.ts::F", Similarity: math.Float64bits(0.875)},
		{Record: "direct-pair", Ordinal: 2, A: "b.go::F", B: "d.rs::F", Similarity: math.Float64bits(0.875)},
	} {
		require.Equal(t, want, read())
	}
	require.Equal(t, observed{Record: "complete", Inputs: 4, Pairs: 2}, read())
	require.ErrorIs(t, dec.Decode(new(observed)), io.EOF)
}

func TestW3R51CloneProductDisarmedKeepsProducer(t *testing.T) {
	out := t.TempDir()
	t.Setenv("W3_OUT", out)
	t.Setenv("W3_PRODUCT_CHILD", "1")
	t.Setenv("W3_R51_CL", "")
	build, _ := openRebuildTestFileStore(t)
	receipts := seedRebuildCloneInputReceipts(t, build, rebuildCloneRelationFixture(t)...)
	stats, err := applyRebuildCloneRelations(t.Context(), build, receipts, rebuildClonePredecessors{}, 0.82)
	require.NoError(t, err)
	require.Equal(t, uint64(2), stats.Direct.Pairs)
	require.Equal(t, 1, stats.Diffused)
	entries, err := os.ReadDir(out)
	require.NoError(t, err)
	require.Empty(t, entries)
}
