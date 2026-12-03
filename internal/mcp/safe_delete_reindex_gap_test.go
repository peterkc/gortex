package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/indexer"
)

// reindexGapFixture is an indexed repository whose b.go holds the only call
// to a.go's Target, and a hook that can hold b.go's re-index inside its
// replacement window (after the eviction, before the re-add).
const deleteBound = 10 * time.Second

type reindexGapFixture struct {
	s       *Server
	idx     *indexer.Indexer
	a, b    string
	entered chan struct{}
	release chan struct{}
	opened  sync.Once
	saves   atomic.Int32
}

// open lets a held window end. It is safe to call more than once.
func (f *reindexGapFixture) open() { f.opened.Do(func() { close(f.release) }) }

func newReindexGapFixture(t *testing.T) *reindexGapFixture {
	t.Helper()
	dir := t.TempDir()
	f := &reindexGapFixture{a: filepath.Join(dir, "a.go"), b: filepath.Join(dir, "b.go"), entered: make(chan struct{}, 4), release: make(chan struct{})}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/a\n\ngo 1.22\n"), 0o644))
	require.NoError(t, os.WriteFile(f.a, []byte("package a\n\nfunc Target() int { return 1 }\n\nfunc Unused() int { return 2 }\n"), 0o644))
	require.NoError(t, os.WriteFile(f.b, []byte("package a\n\nfunc Caller() int { return Target() }\n"), 0o644))
	g := graph.New()
	f.idx = indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := f.idx.Index(dir)
	require.NoError(t, err)
	f.s = &Server{indexer: f.idx, graph: g, session: newSessionState(), tokenStats: &tokenStats{},
		symHistory: &symbolHistory{entries: make(map[string][]SymbolModification)}, sessions: newSessionMap(), toolScopes: newScopeRegistry()}
	t.Cleanup(indexer.SetStructuralReplaceHookForTest(func(_ string, paths []string) {
		if slices.Contains(paths, "b.go") {
			f.entered <- struct{}{}
			<-f.release
		}
	}))
	t.Cleanup(func() { safeDeleteReplaceTestHooks.snapshotted, safeDeleteReplaceTestHooks.waiting = nil, nil })
	t.Cleanup(f.open)
	return f
}

// saveCaller is an external save of b.go (a new function; the call to Target
// stays), re-indexed with no MCP receipt and no projection. It returns once
// the re-index is inside b.go's window, and a channel that closes when the
// re-index finished.
func (f *reindexGapFixture) saveCaller(t *testing.T) <-chan struct{} {
	t.Helper()
	n := f.saves.Add(1)
	require.NoError(t, os.WriteFile(f.b, []byte("package a\n\nfunc Caller() int { return Target() }\n\nfunc Extra"+strings.Repeat("X", int(n))+"() {}\n"), 0o644))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = f.idx.IndexFile(f.b)
	}()
	<-f.entered
	return done
}

// delete calls safe_delete_symbol. A delete that acts inside a held window
// then blocks on its own re-index, which queues behind the held one, so a
// delete still running after deleteBound fails the test instead of hanging.
// The bound only ends a failed test; a passing test never waits on it.
func (f *reindexGapFixture) delete(t *testing.T, id string, dryRun bool) map[string]any {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"id": id, "dry_run": dryRun}
	type reply struct {
		res *mcp.CallToolResult
		err error
	}
	replies := make(chan reply, 1)
	go func() {
		res, err := f.s.handleSafeDeleteSymbol(t.Context(), req)
		replies <- reply{res, err}
	}()
	var res *mcp.CallToolResult
	var err error
	select {
	case r := <-replies:
		res, err = r.res, r.err
	case <-time.After(deleteBound):
		f.open()
		r := <-replies
		t.Fatalf("delete of %s blocked behind the held window: it acted inside it (target on disk: %v, reply: %+v)", id, f.targetOnDisk(t), r.res)
	}
	require.NoError(t, err)
	require.NotNil(t, res)
	text, ok := res.Content[0].(mcp.TextContent)
	require.True(t, ok)
	var body map[string]any
	require.NoError(t, json.Unmarshal([]byte(text.Text), &body))
	body["is_error"] = res.IsError
	return body
}

func (f *reindexGapFixture) targetOnDisk(t *testing.T) bool {
	t.Helper()
	raw, err := os.ReadFile(f.a)
	require.NoError(t, err)
	return strings.Contains(string(raw), "func Target()")
}

// Given an external save whose re-index holds b.go, the only caller file,
// between its eviction and its re-add, when safe_delete_symbol deletes
// Target for real, then it deletes nothing and answers a typed retriable
// refusal; after the window the same delete sees the reference.
func TestSafeDeleteRefusesWhileTheCallerFileIsReplaced(t *testing.T) {
	f := newReindexGapFixture(t)
	done := f.saveCaller(t)
	out := f.delete(t, "a.go::Target", false)
	assert.Equal(t, true, out["is_error"])
	assert.Equal(t, string(ErrCodeFileViewPending), out["error_code"])
	assert.Equal(t, true, out["retriable"])
	assert.Equal(t, map[string]any{"reason": "reindex_in_flight", "retry_scope": "read_only", "delivery_unknown": false}, out["data"])
	assert.True(t, f.targetOnDisk(t), "nothing was deleted")
	f.open()
	<-done
	out = f.delete(t, "a.go::Target", false)
	assert.Equal(t, "rejected_has_references", out["status"])
	assert.True(t, f.targetOnDisk(t))
}

// Given the same held window, when the delete is a dry run, then it answers
// at once from the graph as before (a preview) and never waits.
func TestSafeDeleteDryRunInTheWindowIsUnchanged(t *testing.T) {
	f := newReindexGapFixture(t)
	waited := false
	safeDeleteReplaceTestHooks.waiting = func() { waited = true }
	done := f.saveCaller(t)
	out := f.delete(t, "a.go::Target", true)
	assert.Equal(t, "preview", out["status"])
	assert.False(t, waited)
	assert.True(t, f.targetOnDisk(t))
	f.open()
	<-done
}

// Given no re-index in flight, when an unreferenced symbol is deleted, then
// it is deleted; and when a referenced one is, then it is refused.
func TestSafeDeleteWithNoReplaceKeepsItsVerdicts(t *testing.T) {
	f := newReindexGapFixture(t)
	assert.Equal(t, "rejected_has_references", f.delete(t, "a.go::Target", false)["status"])
	assert.Equal(t, "deleted", f.delete(t, "a.go::Unused", false)["status"])
	raw, err := os.ReadFile(f.a)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "func Unused()")
	assert.Contains(t, string(raw), "func Target()")
}

// Given a held window, when the delete waits and the window ends before its
// deadline, then it counts after the re-add and refuses on the reference.
func TestSafeDeleteWaitsForAReplaceThatEndsInTime(t *testing.T) {
	f := newReindexGapFixture(t)
	done := f.saveCaller(t)
	safeDeleteReplaceTestHooks.waiting = func() {
		safeDeleteReplaceTestHooks.waiting = nil
		f.open()
	}
	out := f.delete(t, "a.go::Target", false)
	f.open()
	<-done
	assert.Equal(t, "rejected_has_references", out["status"])
	assert.EqualValues(t, 1, out["reference_count"])
	assert.True(t, f.targetOnDisk(t))
}

// Given an idle snapshot, when a re-index of the caller file starts after it
// and before the reads, so the reads see b.go empty, then the delete does not
// act on that count: it starts over, waits for the re-add, and refuses on the
// reference.
func TestSafeDeleteStartsOverWhenAReplaceRunsDuringItsReads(t *testing.T) {
	f := newReindexGapFixture(t)
	var done <-chan struct{}
	snapshots := 0
	safeDeleteReplaceTestHooks.snapshotted = func() {
		snapshots++
		if snapshots == 1 {
			done = f.saveCaller(t)
			safeDeleteReplaceTestHooks.waiting = func() {
				safeDeleteReplaceTestHooks.waiting = nil
				f.open()
			}
		}
	}
	out := f.delete(t, "a.go::Target", false)
	f.open()
	if done != nil {
		<-done
	}
	assert.Equal(t, 2, snapshots)
	assert.Equal(t, "rejected_has_references", out["status"])
	assert.EqualValues(t, 1, out["reference_count"])
	assert.True(t, f.targetOnDisk(t))
}
