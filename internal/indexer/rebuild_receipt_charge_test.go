package indexer

import (
	"context"
	"os"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildParseStoreChargedRead(t *testing.T) {
	const size = 8
	payload := []byte("receipt!")
	key := rebuildDigest{1}
	store := rebuildParseStore{dir: t.TempDir(), limit: size}
	require.NoError(t, store.write(key, payload))
	read, err := store.readCharged(key, func(n int64) error {
		require.EqualValues(t, size, n)
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, payload, read)

	read, err = store.readCharged(key, func(n int64) error {
		if n > size-1 {
			return errParseEntryTooLarge
		}
		return nil
	})
	require.ErrorIs(t, err, errParseEntryTooLarge, "one byte short must refuse raw reload")
	require.Nil(t, read)

	store.limit--
	_, err = store.readCharged(key, func(int64) error {
		t.Fatal("encoded guard must run first")
		return nil
	})
	require.ErrorIs(t, err, errParseEntryTooLarge)
	store.limit++
	bad := makeRebuildParseEntryHeader(key, []byte("different"))
	require.NoError(t, os.WriteFile(store.entry(key), append(bad[:], payload...), 0o600))
	_, err = store.readCharged(key, func(int64) error { return nil })
	require.ErrorIs(t, err, errParseEntryCorrupt)
}

func TestRebuildReceiptLocalBudgetContracts(t *testing.T) {
	ctx := t.Context()
	idx := newTestIndexer(graph.New())
	t.Cleanup(idx.Close)
	input := rebuildInput{Path: "a.go", Language: "go"}
	base := store_pebble.ParseFacts{File: graph.FileMetaRow{FilePath: input.Path}, EffectiveLanguage: "go"}
	payload := encodeRebuildTestParseFacts(t, base)
	job := rebuildFileStages{recipes: map[string]rebuildDigest{"go": {1}}}
	recipe := idx.rebuildExtractorRecipe(job.recipes[input.Language], input)
	key := input.parseKey(recipe)
	store := rebuildParseStore{dir: t.TempDir(), limit: len(payload)}
	require.NoError(t, store.write(key, payload))
	reader := rebuildContractReceiptReader{idx: idx, job: job, store: store,
		census: &rebuildExtractorCensus{byPath: map[string]string{input.Path: "go"}}}

	// Logical bytes on the pinned 64-bit build: the two short base strings
	// (32), FileFacts (112), two empty suffix maps (96), and two temporary
	// validation map headers (96). The old receipt is still borrowed (32).
	const baseBytes, decodedBytes, validationBytes, oldBytes = 32, 32 + 112 + 96, 96, 32
	b := newRebuildReceiptBudget()
	require.EqualValues(t, 256<<20, b.limit)
	b.limit = int64(len(payload)) + decodedBytes + validationBytes + oldBytes
	old := &rebuildReceiptLease{budget: b}
	prior, err := store.loadBaseReceipt(ctx, input, recipe, old)
	require.NoError(t, err)
	require.EqualValues(t, oldBytes, b.used)
	t.Cleanup(old.release)
	lease := &rebuildReceiptLease{budget: b}
	t.Cleanup(lease.release)
	got, facts, err := reader.loadRawCharged(ctx, input, lease)
	require.NoError(t, err)
	require.Equal(t, base, got)
	require.Equal(t, base, prior, "old detached data remains readable across replacement")
	require.NotNil(t, facts.Shapes)
	require.NotNil(t, facts.Handlers)
	require.Equal(t, b.limit, b.peak, "the live old receipt and raw bytes overlap the full decode")
	require.EqualValues(t, oldBytes+decodedBytes, b.used, "raw and validation scratch must not escape")
	lease.release()
	require.EqualValues(t, oldBytes, b.used, "new lease must not refund the old borrower")

	b.limit--
	_, _, err = reader.loadRawCharged(ctx, input, lease)
	require.ErrorIs(t, err, errParseEntryTooLarge, "one byte short must refuse at full overlap")
	require.NotErrorIs(t, err, errParseEntryCorrupt)
	require.EqualValues(t, oldBytes+decodedBytes, b.used, "refusal retains only already charged decoded bytes and the old lease")
	lease.release()
	old.release()
	require.Zero(t, b.used)

	b.limit = int64(len(payload)) + baseBytes
	got, err = store.loadBaseReceipt(ctx, input, recipe, lease)
	require.NoError(t, err)
	require.Equal(t, base, got)
	require.EqualValues(t, baseBytes, b.used, "base load must skip the suffix")
	lease.release()
	b.limit--
	_, err = store.loadBaseReceipt(ctx, input, recipe, lease)
	require.ErrorIs(t, err, errParseEntryTooLarge, "one byte short must refuse at base overlap")
	require.NotErrorIs(t, err, errParseEntryCorrupt)
	lease.release()
	require.Zero(t, b.used)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, _, err = reader.loadRawCharged(canceled, input, lease)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, b.used)

	// With adequate space a changed digest is still corruption, not refusal.
	header := makeRebuildParseEntryHeader(key, []byte("different"))
	require.NoError(t, os.WriteFile(store.entry(key), append(header[:], payload...), 0o600))
	_, _, err = reader.loadRawCharged(ctx, input, lease)
	require.ErrorIs(t, err, errParseEntryCorrupt)
	require.NotErrorIs(t, err, errParseEntryTooLarge)
	require.Zero(t, b.used)
}

func TestRebuildParseStoreRefusesBeforePayloadAllocation(t *testing.T) {
	const size = 64 << 20
	key := rebuildDigest{1}
	store := rebuildParseStore{dir: t.TempDir(), limit: size}
	require.NoError(t, store.write(key, make([]byte, size)))

	// Do not run in parallel: TotalAlloc is a process-wide counter.
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	payload, err := store.readCharged(key, func(n int64) error {
		if n > size-1 {
			return errParseEntryTooLarge
		}
		return nil
	})
	runtime.ReadMemStats(&after)

	require.ErrorIs(t, err, errParseEntryTooLarge)
	require.Nil(t, payload)
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated >= size/2 {
		t.Fatalf("raw refusal allocated %d bytes; want less than %d", allocated, size/2)
	}
}
