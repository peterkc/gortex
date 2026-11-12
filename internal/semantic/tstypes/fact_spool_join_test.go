package tstypes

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

type factCountingReader struct {
	io.ReaderAt
	reads int
}

func (r *factCountingReader) ReadAt(b []byte, offset int64) (int, error) {
	r.reads++
	return r.ReaderAt.ReadAt(b, offset)
}

func TestNativeFactRunMergeJoinBoundsReads(t *testing.T) {
	spool, err := newFactSpool()
	require.NoError(t, err)
	t.Cleanup(spool.close)
	for batch := 0; batch < 7; batch++ {
		var rows []factRunRecord
		for i := 0; i < 128; i++ {
			key := fmt.Sprintf("k%03d", i)
			rows = append(rows, factRunRecord{key, fmt.Sprint(batch), []byte(fmt.Sprint(batch))})
		}
		require.NoError(t, spool.appendRun(rows, 0))
	}
	measure := func(step int) int {
		runs, err := spool.readers(t.Context())
		require.NoError(t, err)
		defer runs.close()
		require.Len(t, runs, 3)
		var counters []*factCountingReader
		for _, run := range runs {
			counter := &factCountingReader{ReaderAt: run.file}
			run.reader = counter
			counters = append(counters, counter)
			// Exactly one index pread and one complete metadata pread.
			require.NoError(t, run.at(0))
			require.Equal(t, 2, counter.reads)
			counter.reads = 0
		}
		var ranges []factRunRange
		var want []string
		for i := 0; i < 128; i += step {
			key := fmt.Sprintf("k%03d", i)
			ranges = append(ranges, factRunRange{key, key + "\x00"})
			want = append(want, key)
		}
		var got []string
		require.NoError(t, runs.join(t.Context(), ranges, func(_ int, row *factRun) (bool, error) {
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
	require.ErrorIs(t, runs.join(ctx, []factRunRange{{"k000", "l"}}, func(_ int, _ *factRun) (bool, error) { t.Fatal("cancelled lookup visited a row"); return false, nil }), context.Canceled)
	failure := fmt.Errorf("visit refused")
	require.ErrorIs(t, runs.join(t.Context(), []factRunRange{{"k000", "k001"}}, func(_ int, _ *factRun) (bool, error) { return false, failure }), failure)
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	require.ErrorIs(t, runs.join(ctx, []factRunRange{{"k000", "k001"}, {"k127", "l"}}, func(_ int, _ *factRun) (bool, error) { cancel(); return false, nil }), context.Canceled)

}

func TestNativeFactRunRejectsMetadataLengths(t *testing.T) {
	for _, mode := range []string{"short", "past-end", "key", "metadata-read", "index-read"} {
		t.Run(mode, func(t *testing.T) {
			spool, err := newFactSpool()
			require.NoError(t, err)
			t.Cleanup(spool.close)
			rows := []factRunRecord{{"key", fmt.Sprint(1), []byte(fmt.Sprint(1))}}
			require.NoError(t, spool.appendRun(rows, 0))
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
			run, err := openFactRun(path)
			require.NoError(t, err)
			defer run.file.Close()
			if mode == "metadata-read" {
				run.reader = factFailingReader{ReaderAt: run.file, offset: int64(binary.BigEndian.Uint64(data[16:24]))}
			}
			if mode == "index-read" {
				run.reader = factFailingReader{ReaderAt: run.file, offset: 16}
			}
			require.Error(t, run.at(0))
		})
	}
}

type factFailingReader struct {
	io.ReaderAt
	offset int64
}

func (r factFailingReader) ReadAt(b []byte, offset int64) (int, error) {
	if offset == r.offset {
		return 0, io.ErrUnexpectedEOF
	}
	return r.ReaderAt.ReadAt(b, offset)
}

func TestNativeFactRunCompactionKeepsEmptyFileMarkers(t *testing.T) {
	spool, err := newFactSpool()
	require.NoError(t, err)
	t.Cleanup(spool.close)
	require.NoError(t, spool.appendRun([]factRunRecord{{"ffile", "repo", nil}}, 1))
	require.NoError(t, spool.appendRun([]factRunRecord{{"cfile", "repo", []byte("class")}}, 2))
	spool, err = openFactSpool(spool.path)
	require.NoError(t, err)
	var keys []string
	require.NoError(t, spool.walk(t.Context(), "", "z", func(row *factRun) (bool, error) {
		keys = append(keys, row.key)
		if row.key == "ffile" {
			require.Equal(t, row.end, row.payload)
			require.Equal(t, "repo", row.repo)
		}
		return false, nil
	}))
	require.Equal(t, []string{"cfile", "ffile"}, keys)
}
