package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	mcplib "github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func nativeSymbolCandidate(id string) symbolPageCandidate {
	return symbolPageCandidate{id: id, node: json.RawMessage(" {\"id\":\"" + id + "\",\"name\":\"name\"} "), row: json.RawMessage(" {\"id\":\"" + id + "\",\"name\":\"row\"} "), rank: json.RawMessage(` {"score":0.5} `)}
}
func nativeSymbolReplay(t *testing.T, id string) symbolPageReplay {
	t.Helper()
	result, err := mcplib.NewToolResultJSON(map[string]any{"id": id})
	require.NoError(t, err)
	return symbolPageReplay{result: result, nodes: []*graph.Node{{ID: id, Name: "name"}}}
}
func TestNativeSymbolPagesConstructorFailureCleanupAndReopen(t *testing.T) {
	storage := newSymbolPageStorage()
	defer storage.close()
	bad := filepath.Join(t.TempDir(), "missing", "tmp")
	redirectNativeSymbolTempRoot(t, bad)
	require.Error(t, storage.spill(t.Context()))
	require.Empty(t, storage.path)
	require.NotNil(t, storage.memory)
	tmp := t.TempDir()
	redirectNativeSymbolTempRoot(t, tmp)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, storage.spill(ctx), context.Canceled)
	entries, err := os.ReadDir(tmp)
	require.NoError(t, err)
	require.Empty(t, entries)
	require.NoError(t, storage.spill(t.Context()))
	path := storage.path
	stage, err := storage.begin(t.Context(), []symbolPageCandidate{nativeSymbolCandidate("one"), nativeSymbolCandidate("two")})
	require.NoError(t, err)
	replay := nativeSymbolReplay(t, "one")
	require.NoError(t, stage.commit(t.Context(), 0, replay, []symbolPageCandidate{nativeSymbolCandidate("one")}))
	stage.rollback()
	disk, err := openSymbolPageArtifact(t.Context(), path)
	require.NoError(t, err)
	require.Equal(t, 2, disk.total)
	require.Equal(t, 1, disk.pending)
	reopened := &symbolPageStorage{path: path}
	stage, err = reopened.begin(t.Context(), nil)
	require.NoError(t, err)
	page, err := stage.page(t.Context(), 10)
	require.NoError(t, err)
	require.Equal(t, []symbolPageCandidate{nativeSymbolCandidate("two")}, page)
	stage.rollback()
	got, ok, err := reopened.replay(t.Context(), 0)
	require.NoError(t, err)
	require.True(t, ok)
	assertNativeSymbolReplay(t, replay, got)
	storage.close()
	storage.close()
	_, err = os.Stat(filepath.Dir(path))
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = openSymbolPageArtifact(t.Context(), path)
	require.Error(t, err)
}
func TestNativeSymbolPagesKeepFirstDiscoveryAndSparseEmissions(t *testing.T) {
	storage := newSymbolPageStorage()
	defer storage.close()
	require.NoError(t, storage.spill(t.Context()))
	first := nativeSymbolCandidate("a")
	decoy := first
	decoy.row = json.RawMessage(`{"id":"wrong"}`)
	stage, err := storage.begin(t.Context(), []symbolPageCandidate{first, nativeSymbolCandidate("b"), decoy, nativeSymbolCandidate("c")})
	require.NoError(t, err)
	require.Equal(t, 3, stage.total)
	require.Equal(t, 3, stage.pending)
	zero, err := stage.page(t.Context(), 0)
	require.NoError(t, err)
	require.Empty(t, zero)
	page, err := stage.page(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, []symbolPageCandidate{first, nativeSymbolCandidate("b"), nativeSymbolCandidate("c")}, page)
	require.NoError(t, stage.commit(t.Context(), 0, nativeSymbolReplay(t, "b"), []symbolPageCandidate{page[1]}))
	stage.rollback()
	stage, err = storage.begin(t.Context(), []symbolPageCandidate{decoy, nativeSymbolCandidate("d")})
	require.NoError(t, err)
	require.Equal(t, 4, stage.total)
	require.Equal(t, 3, stage.pending)
	page, err = stage.page(t.Context(), 4)
	require.NoError(t, err)
	require.Equal(t, []symbolPageCandidate{first, nativeSymbolCandidate("c"), nativeSymbolCandidate("d")}, page)
	require.NoError(t, stage.commit(t.Context(), 1, nativeSymbolReplay(t, "a"), page))
	stage.rollback()
	stage, err = storage.begin(t.Context(), []symbolPageCandidate{nativeSymbolCandidate("b")})
	require.NoError(t, err)
	defer stage.rollback()
	require.Equal(t, 4, stage.total)
	require.Zero(t, stage.pending)
	page, err = stage.page(t.Context(), 5)
	require.NoError(t, err)
	require.Empty(t, page)
	_, ok, err := storage.replay(t.Context(), 0)
	require.NoError(t, err)
	require.True(t, ok)
	_, ok, err = storage.replay(t.Context(), 99)
	require.NoError(t, err)
	require.False(t, ok)
}
func TestNativeSymbolPagesBoundedQueueAndReplayReads(t *testing.T) {
	storage := newSymbolPageStorage()
	defer storage.close()
	require.NoError(t, storage.spill(t.Context()))
	var candidates []symbolPageCandidate
	for i := 0; i < 40; i++ {
		candidates = append(candidates, nativeSymbolCandidate(fmt.Sprintf("id%02d", i)))
	}
	stage, err := storage.begin(t.Context(), candidates)
	require.NoError(t, err)
	require.NoError(t, stage.commit(t.Context(), 0, nativeSymbolReplay(t, "initial"), nil))
	stage.rollback()
	disk, err := openSymbolPageArtifact(t.Context(), storage.path)
	require.NoError(t, err)
	var path string
	var offset int64
	for _, name := range disk.levels {
		if name == "" {
			continue
		}
		run, openErr := openSymbolRun(filepath.Join(storage.path, name))
		require.NoError(t, openErr)
		require.NoError(t, run.seek("q"+string(symbolOrdinalBytes(39))))
		if run.index < run.count && run.key == "q"+string(symbolOrdinalBytes(39)) {
			path = filepath.Join(storage.path, name)
			offset = run.payload
			require.NoError(t, run.file.Close())
			break
		}
		require.NoError(t, run.file.Close())
	}
	require.NotEmpty(t, path)
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = file.WriteAt([]byte("!"), offset)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	stage, err = storage.begin(t.Context(), nil)
	require.NoError(t, err)
	defer stage.rollback()
	page, err := stage.page(t.Context(), 5)
	require.NoError(t, err)
	require.Equal(t, candidates[:5], page)
	_, err = stage.page(t.Context(), 40)
	require.Error(t, err)
	// Replay reads exactly the requested page and never decodes candidate history.
	replay, ok, err := storage.replay(t.Context(), 0)
	require.NoError(t, err)
	require.True(t, ok)
	assertNativeSymbolReplay(t, nativeSymbolReplay(t, "initial"), replay)
}
func TestNativeSymbolPagesFailedCommitAndCancellationKeepHistory(t *testing.T) {
	storage := newSymbolPageStorage()
	defer storage.close()
	require.NoError(t, storage.spill(t.Context()))
	stage, err := storage.begin(t.Context(), []symbolPageCandidate{nativeSymbolCandidate("old")})
	require.NoError(t, err)
	require.NoError(t, stage.commit(t.Context(), 0, nativeSymbolReplay(t, "old"), nil))
	stage.rollback()
	for _, failure := range []string{"cancel", "rename"} {
		t.Run(failure, func(t *testing.T) {
			stage, err := storage.begin(t.Context(), []symbolPageCandidate{nativeSymbolCandidate("new")})
			require.NoError(t, err)
			defer stage.rollback()
			current := filepath.Join(storage.path, "CURRENT")
			backup := current + ".saved"
			ctx := t.Context()
			if failure == "cancel" {
				cancelCtx, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cancelCtx
			} else {
				require.NoError(t, os.Rename(current, backup))
				require.NoError(t, os.Mkdir(current, 0o700))
			}
			err = stage.commit(ctx, 1, nativeSymbolReplay(t, "new"), []symbolPageCandidate{nativeSymbolCandidate("old")})
			require.Error(t, err)
			if failure == "cancel" {
				require.ErrorIs(t, err, context.Canceled)
			} else {
				require.NoError(t, os.Remove(current))
				require.NoError(t, os.Rename(backup, current))
			}
			replay, ok, err := storage.replay(t.Context(), 0)
			require.NoError(t, err)
			require.True(t, ok)
			assertNativeSymbolReplay(t, nativeSymbolReplay(t, "old"), replay)
			_, ok, err = storage.replay(t.Context(), 1)
			require.NoError(t, err)
			require.False(t, ok)
			check, err := storage.begin(t.Context(), nil)
			require.NoError(t, err)
			defer check.rollback()
			require.Equal(t, 1, check.total)
			require.Equal(t, 1, check.pending)
			page, err := check.page(t.Context(), 5)
			require.NoError(t, err)
			require.Equal(t, []symbolPageCandidate{nativeSymbolCandidate("old")}, page)
		})
	}
}
func TestNativeSymbolPagesRejectMalformedStateAndRuns(t *testing.T) {
	for _, mode := range []string{"state", "trailing", "path", "counts", "magic", "missing", "missing-current"} {
		t.Run(mode, func(t *testing.T) {
			storage := newSymbolPageStorage()
			defer storage.close()
			require.NoError(t, storage.spill(t.Context()))
			disk, err := openSymbolPageArtifact(t.Context(), storage.path)
			require.NoError(t, err)
			current := filepath.Join(storage.path, "CURRENT")
			switch mode {
			case "missing-current":
				require.NoError(t, os.Remove(current))
			case "state":
				require.NoError(t, os.WriteFile(current, []byte(`{"future":true}`), 0o600))
			case "trailing":
				f, openErr := os.OpenFile(current, os.O_APPEND|os.O_WRONLY, 0)
				require.NoError(t, openErr)
				_, err = f.WriteString(` {}`)
				require.NoError(t, err)
				require.NoError(t, f.Close())
			case "path":
				require.NoError(t, os.WriteFile(current, []byte(`{"levels":["../escape"]}`), 0o600))
			case "counts":
				require.NoError(t, os.WriteFile(current, []byte(`{"total":1,"pending":2}`), 0o600))
			case "magic", "missing":
				for _, name := range disk.levels {
					if name == "" {
						continue
					}
					path := filepath.Join(storage.path, name)
					if mode == "missing" {
						require.NoError(t, os.Remove(path))
					} else {
						f, openErr := os.OpenFile(path, os.O_WRONLY, 0)
						require.NoError(t, openErr)
						_, err = f.WriteAt([]byte("!"), 0)
						require.NoError(t, err)
						require.NoError(t, f.Close())
					}
					break
				}
			}
			_, err = openSymbolPageArtifact(t.Context(), storage.path)
			require.Error(t, err)
			if mode == "missing" {
				require.True(t, errors.Is(err, os.ErrNotExist))
			}
		})
	}
}

func assertNativeSymbolReplay(t *testing.T, want, got symbolPageReplay) {
	t.Helper()
	expected, err := json.Marshal(want.result)
	require.NoError(t, err)
	actual, err := json.Marshal(got.result)
	require.NoError(t, err)
	require.Equal(t, string(expected), string(actual))
	require.Equal(t, want.nodes, got.nodes)
}

func redirectNativeSymbolTempRoot(t *testing.T, path string) {
	t.Helper()
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, path)
	}
	if os.TempDir() != path {
		t.Skipf("temp root not redirectable on this platform: %q", os.TempDir())
	}
}
