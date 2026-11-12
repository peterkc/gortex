package mcp

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

type symbolCountingReader struct {
	io.ReaderAt
	reads int
}

func (r *symbolCountingReader) ReadAt(b []byte, offset int64) (int, error) {
	r.reads++
	return r.ReaderAt.ReadAt(b, offset)
}

func TestNativeSymbolRunMergeJoinBoundsReads(t *testing.T) {
	spool, err := openSymbolPageArtifact(t.Context(), t.TempDir())
	require.NoError(t, err)
	for batch := 0; batch < 7; batch++ {
		var rows []symbolRunRecord
		for i := 0; i < 128; i++ {
			key := fmt.Sprintf("k%03d", i)
			rows = append(rows, symbolRunRecord{key, []byte(fmt.Sprint(batch))})
		}
		require.NoError(t, spool.appendRun(t.Context(), rows, 0, 0, 0))
	}
	measure := func(step int) int {
		runs, err := spool.readers(t.Context())
		require.NoError(t, err)
		defer runs.close()
		require.Len(t, runs, 3)
		var counters []*symbolCountingReader
		for _, run := range runs {
			counter := &symbolCountingReader{ReaderAt: run.file}
			run.reader = counter
			counters = append(counters, counter)
			// Exactly one index pread and one complete metadata pread.
			require.NoError(t, run.at(0))
			require.Equal(t, 2, counter.reads)
			counter.reads = 0
		}
		var ranges []symbolRunRange
		var want []string
		for i := 0; i < 128; i += step {
			key := fmt.Sprintf("k%03d", i)
			ranges = append(ranges, symbolRunRange{key, key + "\x00"})
			want = append(want, key)
		}
		var got []string
		require.NoError(t, runs.join(t.Context(), ranges, func(_ int, row *symbolRun) (bool, error) {
			got = append(got, row.key)
			return false, nil
		}))
		require.Equal(t, want, got)
		total := 0
		for _, counter := range counters {
			total += counter.reads
		}
		return total
	}
	sparse, dense := measure(16), measure(1)
	// Dense probes traverse linearly; sparse probes skip the gaps.
	require.LessOrEqual(t, sparse, 3*8*24)
	require.LessOrEqual(t, dense, 3*(2*128+20))
	runs, err := spool.readers(t.Context())
	require.NoError(t, err)
	defer runs.close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, runs.join(ctx, []symbolRunRange{{"k000", "l"}}, func(_ int, _ *symbolRun) (bool, error) { t.Fatal("cancelled lookup visited a row"); return false, nil }), context.Canceled)
	failure := fmt.Errorf("visit refused")
	require.ErrorIs(t, runs.join(t.Context(), []symbolRunRange{{"k000", "k001"}}, func(_ int, _ *symbolRun) (bool, error) { return false, failure }), failure)
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	require.ErrorIs(t, runs.join(ctx, []symbolRunRange{{"k000", "k001"}, {"k127", "l"}}, func(_ int, _ *symbolRun) (bool, error) { cancel(); return false, nil }), context.Canceled)

}

func TestNativeSymbolRunRejectsMetadataLengths(t *testing.T) {
	for _, mode := range []string{"short", "past-end", "key", "metadata-read", "index-read"} {
		t.Run(mode, func(t *testing.T) {
			spool, err := openSymbolPageArtifact(t.Context(), t.TempDir())
			require.NoError(t, err)
			rows := []symbolRunRecord{{"key", []byte(fmt.Sprint(1))}}
			require.NoError(t, spool.appendRun(t.Context(), rows, 0, 0, 0))
			name := spool.levels[0]
			path := filepath.Join(spool.path, name)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			switch mode {
			case "short":
				binary.BigEndian.PutUint64(data[24:32], 0)
			case "past-end":
				binary.BigEndian.PutUint64(data[24:32], math.MaxUint64)
			case "key":
				offset := binary.BigEndian.Uint64(data[16:24])
				binary.BigEndian.PutUint32(data[offset:], math.MaxUint32)
			}
			require.NoError(t, os.WriteFile(path, data, 0o600))
			run, err := openSymbolRun(path)
			require.NoError(t, err)
			defer run.file.Close()
			if mode == "metadata-read" {
				run.reader = symbolFailingReader{ReaderAt: run.file, offset: int64(binary.BigEndian.Uint64(data[16:24]))}
			}
			if mode == "index-read" {
				run.reader = symbolFailingReader{ReaderAt: run.file, offset: 16}
			}
			require.Error(t, run.at(0))
		})
	}
}

type symbolFailingReader struct {
	io.ReaderAt
	offset int64
}

func (r symbolFailingReader) ReadAt(b []byte, offset int64) (int, error) {
	if offset == r.offset {
		return 0, io.ErrUnexpectedEOF
	}
	return r.ReaderAt.ReadAt(b, offset)
}

func TestNativeSymbolRunCompactionDropsOnlyObsoleteTombstones(t *testing.T) {
	spool, err := openSymbolPageDisk(t.TempDir())
	require.NoError(t, err)
	appendRows := func(rows ...symbolRunRecord) {
		require.NoError(t, spool.appendRun(t.Context(), rows, 0, 0, 0))
	}
	readRows := func() map[string]string {
		runs, err := spool.readers(t.Context())
		require.NoError(t, err)
		defer runs.close()
		rows := map[string]string{}
		require.NoError(t, runs.walk(t.Context(), "", "z", func(row *symbolRun) (bool, error) {
			payload, err := row.bytes()
			rows[row.key] = string(payload)
			return false, err
		}))
		return rows
	}
	appendRows(symbolRunRecord{"qgone", []byte("old")}, symbolRunRecord{"qkeep", []byte("kept")})
	for _, key := range []string{"qa", "qb", "qc"} {
		appendRows(symbolRunRecord{key, []byte(key)})
	}
	appendRows(symbolRunRecord{"qgone", nil})
	appendRows(symbolRunRecord{"qd", []byte("qd")})
	// The older level still contains qgone; dropping this marker resurrects it.
	require.Equal(t, map[string]string{"qa": "qa", "qb": "qb", "qc": "qc", "qd": "qd", "qkeep": "kept", "qgone": ""}, readRows())
	appendRows(symbolRunRecord{"qe", []byte("qe")})
	appendRows(symbolRunRecord{"qf", []byte("qf")})
	require.Equal(t, map[string]string{"qa": "qa", "qb": "qb", "qc": "qc", "qd": "qd", "qe": "qe", "qf": "qf", "qkeep": "kept"}, readRows())
	// A physical oldest-level merge must remove the marker, not just hide it.
	runs, err := spool.readers(t.Context())
	require.NoError(t, err)
	require.Len(t, runs, 1)
	require.Equal(t, int64(7), runs[0].count)
	runs.close()
	appendRows(symbolRunRecord{"qgone", []byte("new")})
	spool, err = openSymbolPageDisk(spool.path)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"qa": "qa", "qb": "qb", "qc": "qc", "qd": "qd", "qe": "qe", "qf": "qf", "qkeep": "kept", "qgone": "new"}, readRows())
}
