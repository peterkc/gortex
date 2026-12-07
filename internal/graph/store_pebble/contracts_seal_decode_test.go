package store_pebble

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"strconv"
	"testing"
	"time"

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

func TestContractsDecodeTypedSliceGrowthCharge(t *testing.T) {
	const count = 2048
	n := &graph.Node{Meta: map[string]any{"values": make([]any, count)}}
	raw, err := encodeNodeRecord(n, appendContractRowMetadata)
	require.NoError(t, err)
	shape, err := sealDecodePrice(raw)
	require.NoError(t, err)
	// Old and new backing may overlap: count old + 2*count new,
	// at 16 B per interface slot, before allocator rounding.
	require.GreaterOrEqual(t, shape.ChargedBytes, uint64(48*count))
}

func TestContractsDecodeTypedMapSplitCharge(t *testing.T) {
	values := make(map[string]any, 897)
	for i := range 897 {
		values[strconv.Itoa(i)] = nil
	}
	n := &graph.Node{Meta: map[string]any{"values": values}}
	raw, err := encodeNodeRecord(n, appendContractRowMetadata)
	require.NoError(t, err)
	shape, err := sealDecodePrice(raw)
	require.NoError(t, err)
	// At 897 entries, price 64 potential split levels with two new
	// tables each. Each has a 32 B header and 128*264 B in groups,
	// rounded to five 8 KiB pages for the group allocation.
	const splitBytes = 64 * 2 * (32 + 5*8192)
	require.GreaterOrEqual(t, shape.ChargedBytes, uint64(splitBytes))
	require.Equal(t, uint64(1), shape.SplitMaps)
}

func TestContractsDecodeTimestampCharge(t *testing.T) {
	n := &graph.Node{ID: "timestamp"}
	raw, err := encodeNode(n)
	require.NoError(t, err)
	without, err := sealDecodePrice(raw)
	require.NoError(t, err)

	for _, tc := range []struct {
		name   string
		offset int
	}{
		{name: "whole-minute", offset: 5*3600 + 30*60},
		{name: "sub-minute", offset: 28*60 + 17},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n.FetchedAt = time.Date(2026, time.January, 1, 0, 0, 0, 0, time.FixedZone("test", tc.offset))
			raw, err := encodeNode(n)
			require.NoError(t, err)
			budget := &contractsSealBudget{limit: contractsSealWorkspaceBytes, rowLimit: contractsSealRowBytes}
			got, release, err := borrowSealValue(budget, "collect-node", row{pendingNodeKey(n.ID), raw}, func(raw []byte) (*graph.Node, error) {
				// 112 B Location, 32 B zone and 16 B transition, after rounding.
				require.Equal(t, without.ChargedBytes+160, budget.used, "charge the decoded location before UnmarshalBinary")
				return decodeNode(raw)
			})
			require.NoError(t, err)
			defer release()
			_, zoneOffset := got.FetchedAt.Zone()
			require.Equal(t, tc.offset, zoneOffset)
		})
	}
}

type sealDecodeTestReader struct {
	raw    []byte
	closer io.Closer
}

func (r sealDecodeTestReader) Get([]byte) ([]byte, io.Closer, error) {
	return r.raw, r.closer, nil
}

type sealDecodeTestCloser func() error

func (c sealDecodeTestCloser) Close() error { return c() }

func TestContractsDecodePendingCloserFailure(t *testing.T) {
	n := &graph.Node{ID: "close-error"}
	raw, err := encodeNode(n)
	require.NoError(t, err)
	budget := &contractsSealBudget{limit: contractsSealWorkspaceBytes, rowLimit: contractsSealRowBytes}
	const held = uint64(64)
	require.NoError(t, budget.reserve("existing scope", held))
	closeErr := errors.New("pending closer failed")
	reader := sealDecodeTestReader{raw: raw, closer: sealDecodeTestCloser(func() error {
		require.Greater(t, budget.used, held, "decode credit is still held at Close")
		require.Equal(t, uint64(1), budget.decode.Scopes)
		return closeErr
	})}
	_, _, err = pendingSealValue(reader, budget, "batch-node", pendingNodeKey(n.ID), decodeNode)
	require.ErrorIs(t, err, closeErr)
	// Callers return immediately on error, without calling release.
	require.Equal(t, held, budget.used, "Close error must unwind the decode debit")
	require.Zero(t, budget.decode.Scopes)
}
