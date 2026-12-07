package store_pebble

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
)

func TestContractsDecodeCapacityBeforeAllocation(t *testing.T) {
	const elements = contractsSealWorkspaceBytes/16 + 1
	n := testContractRow()
	n.Meta["contract_meta"].(map[string]any)["decode_pressure"] = []any{}
	framed, err := appendContractRowMetadata(nil, n.Meta)
	require.NoError(t, err)
	d := recordCursor{buf: framed}
	require.True(t, d.boolean())
	meta := d.bytes()
	require.NoError(t, d.finish())
	marker := append(appendMetaString(nil, "decode_pressure"), metaTagAnySlice, 0)
	i := bytes.Index(meta, marker)
	require.NotEqual(t, -1, i)
	countAt := i + len(marker) - 1
	raw, err := encodeNodeRecord(n, func(buf []byte, _ map[string]any) ([]byte, error) {
		buf = slices.Grow(buf, len(meta)+elements+8)
		buf = appendBool(buf, true)
		count := binary.AppendVarint(nil, elements)
		buf = binary.AppendUvarint(buf, uint64(len(meta)-1+len(count)+elements))
		buf = append(buf, meta[:countAt]...)
		buf = append(buf, count...)
		for range elements {
			buf = append(buf, metaTagNil)
		}
		return append(buf, meta[countAt+1:]...), nil
	})
	require.NoError(t, err)
	r := row{pendingNodeKey(n.ID), raw}
	require.Equal(t, 33554714, len(r.key)+len(r.value)+sealRowSlotBytes)
	budget := &contractsSealBudget{limit: contractsSealWorkspaceBytes, rowLimit: contractsSealRowBytes}
	_, _, err = borrowSealValue(budget, "collect-node", r, func([]byte) (*graph.Node, error) {
		t.Fatal("full decoder entered for a valid over-cap record")
		return nil, nil
	})
	require.ErrorAs(t, err, new(*contractsDecodeCapacityError))
	require.Zero(t, budget.used)

	b, head, base := contractsSealFixture(t)
	before := relationsSavedRows(t, stageRead(t, head))
	// The exact typed node bytes, not a 512 MiB Go object or an altered limit.
	require.NoError(t, b.writeNodeRecord(n, nil, raw))
	stage, err := b.PrepareContracts(t.Context(), t.TempDir(), base, contractBatches(), ContractCoverage{})
	require.ErrorIs(t, err, ErrContractsSeal)
	require.ErrorAs(t, err, new(*contractsDecodeCapacityError))
	require.Empty(t, stage.Files)
	require.ErrorIs(t, b.first, ErrContractsSeal)
	require.Equal(t, before, relationsSavedRows(t, stageRead(t, head)))
}

func TestContractsDecodeExactFitAndUnwind(t *testing.T) {
	n := testContractRow()
	v, err := encodeNodeRecord(n, appendContractRowMetadata)
	require.NoError(t, err)
	r := row{pendingNodeKey(n.ID), v}
	shape, err := sealDecodePrice(r.value)
	require.NoError(t, err)
	require.Positive(t, shape.ChargedBytes)
	decodeFailure := errors.New("decode failed")
	for _, tc := range []struct {
		name  string
		extra uint64
		err   error
	}{{name: "exact"}, {name: "one byte short", extra: 1}, {name: "decoder error", err: decodeFailure}} {
		t.Run(tc.name, func(t *testing.T) {
			b := &contractsSealBudget{limit: contractsSealWorkspaceBytes, rowLimit: contractsSealRowBytes}
			initial := b.limit - shape.ChargedBytes + tc.extra
			require.NoError(t, b.reserve("test overlap", initial))
			got, release, err := borrowSealValue(b, "collect-node", r, func(raw []byte) (*graph.Node, error) {
				require.Zero(t, tc.extra, "decoder entered before credit was available")
				require.Equal(t, b.limit, b.used, "reservation must precede decoding")
				if tc.err != nil {
					return nil, tc.err
				}
				return decodeNode(raw)
			})
			switch {
			case tc.extra != 0:
				require.ErrorAs(t, err, new(*contractsDecodeCapacityError))
			case tc.err != nil:
				require.ErrorIs(t, err, tc.err)
			default:
				require.NoError(t, err)
				require.Equal(t, n, got)
				require.Equal(t, b.limit, b.used)
				release()
			}
			require.Equal(t, initial, b.used)
			require.Zero(t, b.decode.ChargedBytes)
		})
	}
}

func TestContractsDecodeLegacyMetadata(t *testing.T) {
	type jsonOnly []any
	n := testContractRow()
	n.Meta = map[string]any{
		"extension": jsonOnly{map[string]any{"nested": []any{1, "x"}}},
		"shape":     &contracts.Shape{Kind: "struct", Fields: []contracts.ShapeField{{Name: "X", Type: "int"}}},
	}
	raw, err := encodeNode(n)
	require.NoError(t, err)
	shape, err := sealDecodePrice(raw)
	require.NoError(t, err)
	require.Positive(t, shape.JSONBytes)
	require.GreaterOrEqual(t, shape.Maps, uint64(2))
	require.GreaterOrEqual(t, shape.Arrays, uint64(3))
	b := &contractsSealBudget{limit: contractsSealWorkspaceBytes, rowLimit: contractsSealRowBytes}
	got, release, err := borrowSealValue(b, "collect-node", row{pendingNodeKey(n.ID), raw}, decodeNode)
	require.NoError(t, err)
	require.Equal(t, n.Meta["shape"], got.Meta["shape"])
	require.Equal(t, []any{map[string]any{"nested": []any{1, "x"}}}, got.Meta["extension"])
	release()
	require.Zero(t, b.used)
}
