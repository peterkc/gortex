package store_pebble

import (
	"encoding/json"
	"errors"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
)

var errTestReceiptBudget = errors.New("receipt test limit")

func TestContractParseFactsDecodedBudget(t *testing.T) {
	const path = "a.go"
	base := ParseFacts{File: graph.FileMetaRow{FilePath: path}, EffectiveLanguage: "go"}
	facts := &contracts.FileFacts{
		Records: []contracts.Contract{}, Shapes: map[string]*contracts.Shape{}, Handlers: map[string]contracts.HandlerFacts{},
	}
	raw, err := EncodeContractParseFacts(base, facts)
	require.NoError(t, err)
	// The two nonempty base strings each occupy the model's 16 B minimum.
	const baseBytes = 32
	reserve := func(limit int64) func(int64) error {
		return func(n int64) error {
			if n > limit {
				return errTestReceiptBudget
			}
			limit -= n
			return nil
		}
	}
	got, err := DecodeContractParseFactsBaseCharged(raw, reserve(baseBytes))
	require.NoError(t, err)
	require.Equal(t, base, got)
	got, err = DecodeContractParseFactsBaseCharged(raw, reserve(baseBytes-1))
	require.ErrorIs(t, err, errTestReceiptBudget, "one byte short must refuse base decode")
	require.Empty(t, got)
	_, _, _, err = DecodeContractParseFactsCharged(raw, reserve(baseBytes), func(int64) {})
	require.ErrorIs(t, err, errTestReceiptBudget, "full decode must also charge suffix allocations")
	got, decoded, factBytes, err := DecodeContractParseFactsCharged(raw, reserve(1<<20), func(int64) {})
	require.NoError(t, err)
	require.Positive(t, factBytes)
	require.Equal(t, base, got)
	require.Equal(t, facts, decoded)
	_, _, _, err = DecodeContractParseFactsCharged(raw[:len(raw)-1], reserve(1<<20), func(int64) {})
	require.ErrorIs(t, err, errInvalidRecord)
}

func TestContractParseFactsLegacyJSONBudget(t *testing.T) {
	const path = "data.go"
	base := ParseFacts{
		File: graph.FileMetaRow{FilePath: path, NodeCount: 2}, EffectiveLanguage: "go",
		Nodes: []*graph.Node{
			{ID: "file", Kind: graph.KindFile, FilePath: path, Meta: map[string]any{
				"methods": json.RawMessage(`["GET","POST"]`), "n": json.RawMessage(`123`),
			}},
			{ID: "child", Kind: graph.KindFunction, FilePath: path},
		},
		Edges: []*graph.Edge{{From: "file", To: "child", Kind: graph.EdgeDefines, FilePath: path, Meta: map[string]any{
			"shape": &contracts.Shape{Kind: "struct", Notes: []string{"legacy shape"}},
		}}},
	}
	facts := &contracts.FileFacts{
		Shapes: map[string]*contracts.Shape{},
		Handlers: map[string]contracts.HandlerFacts{"child": {
			Regex: map[string]any{"typed": []map[string]string{nil, {}, {"k": "v"}}},
		}},
	}
	raw, err := EncodeContractParseFacts(base, facts)
	require.NoError(t, err)
	control, err := DecodeContractParseFactsBase(raw)
	require.NoError(t, err)
	require.Equal(t, []string{"GET", "POST"}, control.Nodes[0].Meta["methods"])
	require.Equal(t, 123, control.Nodes[0].Meta["n"])
	require.Equal(t, base.Edges[0].Meta, control.Edges[0].Meta)
	got, err := DecodeContractParseFactsBaseCharged(raw, func(int64) error { return nil })
	require.NoError(t, err)
	require.Equal(t, control, got)
	_, full, _, err := DecodeContractParseFactsCharged(raw, func(int64) error { return nil }, func(int64) {})
	require.NoError(t, err)
	require.Equal(t, facts, full)
	_, err = DecodeContractParseFactsBaseCharged(raw, func(n int64) error {
		if n >= 4096 {
			return errTestReceiptBudget // the legacy JSON price includes decoder workspace
		}
		return nil
	})
	require.ErrorIs(t, err, errTestReceiptBudget, "legacy JSON must reserve before decode")
}

func TestRebuildLinkFactsChargesDistinctMemo(t *testing.T) {
	ctx := t.Context()
	b := newBuild(t, FullProfile)
	key := rebuildHoldoutKey('n', pendingNodeKey("held"))
	require.NoError(t, b.pending.Set(key, []byte{1}, pebble.NoSync))
	input := func() ParseFacts {
		return ParseFacts{
			Nodes: []*graph.Node{{ID: "held"}, {ID: "keep"}},
			Edges: []*graph.Edge{{From: "held", To: "keep"}, {From: "keep", To: "keep"}},
		}
	}
	run := func(limit int64) (ParseFacts, error) {
		var used int64
		out, err := b.SelectRebuildLinkFactsCharged(ctx, input(), func(n int64) error {
			if n > limit-used {
				return errTestReceiptBudget
			}
			used += n
			return nil
		}, func(n int64) { used -= n })
		require.Zero(t, used, "filter scratch must return even on refusal")
		return out, err
	}
	// One map header (48), eight aligned 24-byte slots plus the control
	// word (200 rounded to 208), and a transient key (10 rounded to 16).
	const exact = 48 + 208 + 16
	got, err := run(exact)
	require.NoError(t, err)
	require.Len(t, got.Nodes, 1)
	require.Equal(t, "keep", got.Nodes[0].ID)
	require.Len(t, got.Edges, 1)
	_, err = run(exact - 1)
	require.ErrorIs(t, err, errTestReceiptBudget, "one byte short must refuse distinct memo growth")
}

func TestRebuildLinkFactsChargesMemoGrowth(t *testing.T) {
	ctx := t.Context()
	b := newBuild(t, FullProfile)
	require.NoError(t, b.pending.Set(rebuildHoldoutKey('n', pendingNodeKey("held")), []byte{1}, pebble.NoSync))
	// Many occurrences of the same eight IDs still fit the small map. A
	// ninth grows to a two-group table while the old small map coexists.
	input := func(n int) ParseFacts {
		var f ParseFacts
		for i := range n {
			id := strconv.Itoa(i)
			f.Nodes = append(f.Nodes, &graph.Node{ID: id})
			f.Edges = append(f.Edges, &graph.Edge{From: id, To: id}, &graph.Edge{From: id, To: id})
		}
		return f
	}
	const small = 48 + 208 + 16
	const grown = small + 32 + 516 // two 200-byte groups: 400 + 400/4 + 16
	run := func(n int, limit int64) error {
		var used int64
		f, err := b.SelectRebuildLinkFactsCharged(ctx, input(n), func(n int64) error {
			if n > limit-used {
				return errTestReceiptBudget
			}
			used += n
			return nil
		}, func(n int64) { used -= n })
		require.Zero(t, used)
		if err == nil {
			require.Len(t, f.Nodes, n)
			require.Len(t, f.Edges, n*2)
		}
		return err
	}
	require.NoError(t, run(8, small))
	require.NoError(t, run(9, grown))
	require.ErrorIs(t, run(9, grown-1), errTestReceiptBudget, "the ninth distinct key needs the new table and its probe")
	require.ErrorIs(t, run(9, small), errTestReceiptBudget, "memo growth must refuse before the ninth insert")
}

func TestParseReceiptRowRefusesBeforeDecodeAllocation(t *testing.T) {
	const size = 64 << 20
	row, err := encodeNode(&graph.Node{ID: "file", Kind: graph.KindFile, Name: strings.Repeat("x", size), FilePath: "a.go"})
	require.NoError(t, err)
	d := recordCursor{buf: appendBytes(nil, row), reserve: func(n int64) error {
		if n > size-1 {
			return errTestReceiptBudget
		}
		return nil
	}}

	// The input already exists. Only a decode can allocate its detached name.
	// Do not run in parallel: TotalAlloc is a process-wide counter.
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	node, err := decodeParseReceiptRow(&d, decodeNode)
	runtime.ReadMemStats(&after)

	require.ErrorIs(t, err, errTestReceiptBudget)
	require.Nil(t, node)
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated >= size/2 {
		t.Fatalf("decode refusal allocated %d bytes; want less than %d", allocated, size/2)
	}
}

func TestParseReceiptRowLegacyJSONArrayCharge(t *testing.T) {
	row, err := encodeNode(&graph.Node{ID: "file", Kind: graph.KindFile, FilePath: "a.go", Meta: map[string]any{
		"methods": json.RawMessage(`["GET","POST"]`),
	}})
	require.NoError(t, err)

	// Go 1.27.3 64-bit, using the logical allocator model. This oracle
	// does not call sealDecodePrice or any of its pricing helpers.
	const nodeBytes = 256 + 3*16                     // node and its three strings
	const metadataBytes = 48 + 346 + 16              // map header, group and key
	const decoderBytes = 16 + 1306 + 5146 + 192 + 96 // text, decoder, cache, buffer and depth stacks
	const arrayBytes = 32 + 96 + 32 + 64 + 32        // box, backing/growth, normalized backing, two strings/boxes, replacement box
	const want = int64(nodeBytes + metadataBytes + decoderBytes + arrayBytes)
	var charged int64
	d := recordCursor{buf: appendBytes(nil, row), reserve: func(n int64) error {
		charged += n
		return nil
	}}
	node, err := decodeParseReceiptRow(&d, decodeNode)
	require.NoError(t, err)
	require.Equal(t, []string{"GET", "POST"}, node.Meta["methods"])
	require.Equal(t, want, charged, "legacy JSON row charge includes the replacement slice box")
}
