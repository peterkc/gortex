package store_pebble

import (
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestW3R51CloneProductPhysicalJoin(t *testing.T) {
	const id = "a.go::F"
	key := shingleKey("", id)
	// Version 1, 87 tokens, one shingle (0x8877665544332211).
	value := []byte{1, 87, 0, 0, 0, 0, 0, 0, 0, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88}
	n := &graph.Node{ID: id, FilePath: "a.go", Kind: graph.KindFunction, Meta: map[string]any{"clone_sig": "stamp"}}
	row, err := w3R51ProductCloneDecode(key, value, n, true)
	require.NoError(t, err)
	require.NotNil(t, row.Signature)
	require.Equal(t, "stamp", *row.Signature)
	require.Equal(t, w3R51ProductCloneRow{
		ID: id, File: "a.go", Kind: graph.KindFunction, Count: 87, Words: 1,
		KeyHex: hex.EncodeToString(key), Bytes: value, Signature: row.Signature,
	}, row)

	n.Meta["clone_tokens"] = 87
	_, err = w3R51ProductCloneDecode(key, value, n, true)
	require.ErrorContains(t, err, "raw clone metadata on finalized owner")
	require.Equal(t, map[string]any{"clone_sig": "stamp", "clone_tokens": 87}, n.Meta)
	raw, err := w3R51ProductCloneDecode(key, value, n, false)
	require.NoError(t, err, "raw FileGraph metadata is legal")
	require.Equal(t, row, raw)
	_, err = w3R51ProductCloneDecode(key, value, nil, false)
	require.ErrorContains(t, err, "missing exact callable owner")
	_, err = w3R51ProductCloneDecode(shingleKey("foreign", id), value, n, false)
	require.ErrorContains(t, err, "outside the exact empty repo")
	_, err = w3R51ProductCloneDecode(key, value[9:], n, false)
	require.ErrorContains(t, err, "unversioned clone shingle row")
}
