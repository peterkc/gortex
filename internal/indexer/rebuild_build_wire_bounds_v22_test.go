package indexer

import (
	"bytes"
	"encoding/binary"
	"encoding/gob"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func TestRebuildBuildWireV22RequestWriterLimit(t *testing.T) {
	var dst bytes.Buffer
	w := rebuildRequestWriter{out: &dst, left: 3}

	n, err := w.Write([]byte("ab"))
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Equal(t, "ab", dst.String())

	n, err = w.Write([]byte("cd"))
	require.ErrorIs(t, err, errRebuildBuildRequestSize)
	require.EqualError(t, err, "rebuild request exceeds its byte limit")
	require.Zero(t, n)
	require.Equal(t, "ab", dst.String())

	n, err = w.Write([]byte("c"))
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Equal(t, "abc", dst.String())

	n, err = w.Write([]byte("d"))
	require.ErrorIs(t, err, errRebuildBuildRequestSize)
	require.EqualError(t, err, "rebuild request exceeds its byte limit")
	require.Zero(t, n)
	require.Equal(t, "abc", dst.String())
}

func TestRebuildBuildWireV22RequestFileLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, rebuildRequestName)
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	// Set the logical file size without allocating a request-sized buffer.
	require.NoError(t, os.Truncate(path, int64(rebuildRequestBytes)+1))
	st, err := os.Stat(path)
	require.NoError(t, err)
	require.True(t, st.Mode().IsRegular())
	require.Equal(t, int64(rebuildRequestBytes)+1, st.Size())

	got, inputs, err := readRebuildBuildRequest(t.Context(), dir)
	require.ErrorIs(t, err, errRebuildBuildRequestSize)
	require.EqualError(t, err, "rebuild request exceeds its byte limit")
	require.Zero(t, got)
	require.Empty(t, inputs)
}

func TestRebuildBuildWireV22RequestTrailingData(t *testing.T) {
	dir := t.TempDir()
	req := rebuildBuildRequest{
		Root: dir, ParseDir: t.TempDir(), ParseLimit: 1024,
		Incarnation: rebuildTestIncarnation, ProvidersOff: true,
		Bounds:     rebuildTransformBounds{CaptureBytes: 10, FileBytes: 1024},
		BaseRecipe: store_pebble.HeadDigest{1}, Files: 1,
		Witness: store_pebble.Witness{
			Stage: store_pebble.StageManifest, Profile: store_pebble.FullProfile,
			PlatformCatalogRevision: graph.PlatformCatalogRevision,
		},
	}
	req.Witness.Recipe = req.projectRecipe(0)
	input := rebuildInput{Path: "a.go", Language: "go", Kind: 'f'}
	var fixture bytes.Buffer
	enc := gob.NewEncoder(&fixture)
	require.NoError(t, enc.Encode(&req))
	require.NoError(t, enc.Encode(&input))
	path := filepath.Join(dir, rebuildRequestName)
	require.NoError(t, os.WriteFile(path, fixture.Bytes(), 0o600))
	got, inputs, err := readRebuildBuildRequest(t.Context(), dir)
	require.NoError(t, err)
	require.Equal(t, req, got)
	require.Equal(t, []rebuildInput{input}, inputs)

	// A single additional, normally encoded input must not be accepted.
	extra := rebuildInput{Path: "b.go", Language: "go", Kind: 'f'}
	require.NoError(t, enc.Encode(&extra))
	require.NoError(t, os.WriteFile(path, fixture.Bytes(), 0o600))
	_, inputs, err = readRebuildBuildRequest(t.Context(), dir)
	require.ErrorIs(t, err, errRebuildBuildWire)
	require.EqualError(t, err, "invalid rebuild worker transport: trailing or unreadable request data: <nil>")
	require.Empty(t, inputs)
}

func TestRebuildBuildWireV22ReplyLength(t *testing.T) {
	for _, tc := range []struct {
		name string
		size uint32
	}{
		{"empty", 0},
		{"over limit by one", rebuildReplyBytes + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var size [4]byte
			binary.BigEndian.PutUint32(size[:], tc.size)
			got, err := readRebuildBuildReply(bytes.NewReader(size[:]))
			require.ErrorIs(t, err, errRebuildBuildWire)
			require.EqualError(t, err, fmt.Sprintf("invalid rebuild worker transport: stage frame length %d", tc.size))
			require.Zero(t, got)
		})
	}

	// Exactly the limit passes the length check. The absent body must instead
	// report a truncated frame, not a length refusal.
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], rebuildReplyBytes)
	got, err := readRebuildBuildReply(bytes.NewReader(size[:]))
	require.ErrorIs(t, err, errRebuildBuildWire)
	require.ErrorIs(t, err, io.EOF)
	require.EqualError(t, err, "invalid rebuild worker transport: truncated stage frame: EOF")
	require.Zero(t, got)
}

func TestRebuildBuildWireV22ReplyTrailingData(t *testing.T) {
	want := rebuildBuildReply{Refusal: 1, Detail: "fixture"}
	var fixture bytes.Buffer
	enc := gob.NewEncoder(&fixture)
	require.NoError(t, enc.Encode(&want))
	read := func() (rebuildBuildReply, error) {
		var size [4]byte
		binary.BigEndian.PutUint32(size[:], uint32(fixture.Len()))
		return readRebuildBuildReply(io.MultiReader(bytes.NewReader(size[:]), bytes.NewReader(fixture.Bytes())))
	}
	got, err := read()
	require.NoError(t, err)
	require.Equal(t, want, got)

	// Only one value is allowed in each reply frame.
	require.NoError(t, enc.Encode(&want))
	_, err = read()
	require.ErrorIs(t, err, errRebuildBuildWire)
	require.EqualError(t, err, "invalid rebuild worker transport: trailing or unreadable stage data: <nil>")
}
