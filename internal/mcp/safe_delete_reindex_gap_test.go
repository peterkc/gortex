package mcp

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/zzet/gortex/internal/search"
)

// deleteBound ends a failing test instead of letting it hang; a passing test
// never waits on it.
const deleteBound = 10 * time.Second

// reindexGapFixture is an indexed repository (or two) whose b.go holds the
// only call to Target, and a hook that can hold b.go's re-index inside its
// replacement window (after the eviction, before the re-add).
type reindexGapFixture struct {
	s          *Server
	idx        *indexer.Indexer // the indexer that owns b.go
	a, b       string
	target     string // Target's graph ID
	callerBody string // b.go before the line each save appends
	entered    chan struct{}
	release    chan struct{}
	opened     sync.Once
	saves      atomic.Int32
}

// open lets a held window end. It is safe to call more than once.
func (f *reindexGapFixture) open() { f.opened.Do(func() { close(f.release) }) }

func newReindexGapFixture(t *testing.T) *reindexGapFixture {
	t.Helper()
	dir := t.TempDir()
	f := &reindexGapFixture{a: filepath.Join(dir, "a.go"), b: filepath.Join(dir, "b.go"), target: "a.go::Target",
		callerBody: "package a\n\nfunc Caller() int { return Target() }\n"}
	writeTestFile(t, filepath.Join(dir, "go.mod"), "module example.com/a\n\ngo 1.22\n")
	writeTestFile(t, f.a, "package a\n\nfunc Target() int { return 1 }\n\nfunc Unused() int { return 2 }\n")
	writeTestFile(t, f.b, f.callerBody)
	g := graph.New()
	f.idx = indexer.New(g, testRegistry(), config.Default().Index, zap.NewNop())
	_, err := f.idx.Index(dir)
	require.NoError(t, err)
	f.s = &Server{indexer: f.idx, graph: g, session: newSessionState(), tokenStats: &tokenStats{},
		symHistory: &symbolHistory{entries: make(map[string][]SymbolModification)}, sessions: newSessionMap(), toolScopes: newScopeRegistry()}
	f.hold(t)
	return f
}

// newCrossRepoReindexGapFixture is the daemon's shape: two tracked
// repositories in one multi-repository indexer, where repo-b's b.go holds the
// only call to repo-a's Target.
func newCrossRepoReindexGapFixture(t *testing.T) *reindexGapFixture {
	t.Helper()
	root := t.TempDir()
	repoA, repoB := filepath.Join(root, "repo-a"), filepath.Join(root, "repo-b")
	require.NoError(t, os.MkdirAll(repoA, 0o755))
	require.NoError(t, os.MkdirAll(repoB, 0o755))
	f := &reindexGapFixture{a: filepath.Join(repoA, "a.go"), b: filepath.Join(repoB, "b.go"), target: "repo-a/a.go::Target",
		callerBody: "package b\n\nimport \"example.com/a\"\n\nfunc Caller() int { return a.Target() }\n"}
	writeTestFile(t, filepath.Join(repoA, "go.mod"), "module example.com/a\n\ngo 1.22\n")
	writeTestFile(t, f.a, "package a\n\nfunc Target() int { return 1 }\n")
	writeTestFile(t, filepath.Join(repoB, "go.mod"), "module example.com/b\n\ngo 1.22\n")
	writeTestFile(t, f.b, f.callerBody)

	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	// One workspace, so repo-b's import of example.com/a binds to repo-a.
	gc := &config.GlobalConfig{Repos: []config.RepoEntry{
		{Path: repoA, Name: "repo-a", Workspace: "shared"}, {Path: repoB, Name: "repo-b", Workspace: "shared"}}}
	gc.SetConfigPath(cfgPath)
	require.NoError(t, gc.Save())
	cm, err := config.NewConfigManager(cfgPath)
	require.NoError(t, err)
	g := graph.New()
	mi := indexer.NewMultiIndexer(g, testRegistry(), search.NewNull(), cm, zap.NewNop())
	for _, entry := range cm.Global().ReposSnapshot() {
		_, err := mi.TrackRepoCtx(context.Background(), entry)
		require.NoError(t, err)
	}
	f.idx = mi.GetIndexer("repo-b")
	require.NotNil(t, f.idx)
	f.s = &Server{multiIndexer: mi, graph: g, session: newSessionState(), tokenStats: &tokenStats{},
		symHistory: &symbolHistory{entries: make(map[string][]SymbolModification)}, sessions: newSessionMap(), toolScopes: newScopeRegistry()}
	f.hold(t)
	return f
}

func writeTestFile(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
}

// hold installs the window hook: a re-index of b.go stops inside its window
// until open. The test hooks are restored when the test ends.
func (f *reindexGapFixture) hold(t *testing.T) {
	f.entered, f.release = make(chan struct{}, 1), make(chan struct{})
	t.Cleanup(indexer.SetStructuralReplaceHookForTest(func(_ string, paths []string) {
		if slices.ContainsFunc(paths, func(p string) bool { return strings.HasSuffix(p, "b.go") }) {
			select {
			case f.entered <- struct{}{}:
			default:
			}
			<-f.release
		}
	}))
	previous := safeDeleteReplaceTestHooks
	t.Cleanup(func() { safeDeleteReplaceTestHooks = previous })
	t.Cleanup(f.open)
}

// writeCaller changes b.go (a new function; the call to Target stays), so
// its re-index replaces the file's rows.
func (f *reindexGapFixture) writeCaller() error {
	n := f.saves.Add(1)
	return os.WriteFile(f.b, []byte(f.callerBody+"\nfunc Extra"+strings.Repeat("X", int(n))+"() {}\n"), 0o644)
}

// startSave is an external save of b.go, re-indexed in the background with no
// MCP receipt and no projection. It returns once the re-index is inside b.go's
// window, and a channel that closes when the re-index finished. It does not
// use t, so a hook on another goroutine may call it.
func (f *reindexGapFixture) startSave() (<-chan struct{}, error) {
	if err := f.writeCaller(); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = f.idx.IndexFile(f.b)
	}()
	select {
	case <-f.entered:
		return done, nil
	case <-time.After(deleteBound):
		return done, errors.New("the re-index of b.go never reached its window")
	}
}

func (f *reindexGapFixture) saveCaller(t *testing.T) <-chan struct{} {
	t.Helper()
	done, err := f.startSave()
	require.NoError(t, err)
	return done
}

// await waits for ch on the test goroutine, at most deleteBound.
func await(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(deleteBound):
		t.Fatalf("%s did not happen within %v", what, deleteBound)
	}
}

func (f *reindexGapFixture) delete(t *testing.T, id string, dryRun bool) map[string]any {
	t.Helper()
	return f.deleteWith(t, map[string]any{"id": id, "dry_run": dryRun})
}

// deleteWith calls safe_delete_symbol. A delete that acts inside a held window
// then blocks on its own re-index, which queues behind the held one, so a
// delete still running after deleteBound fails the test instead of hanging.
func (f *reindexGapFixture) deleteWith(t *testing.T, args map[string]any) map[string]any {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = args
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
		select {
		case r := <-replies:
			t.Fatalf("delete %v blocked behind the held window: it acted inside it (target on disk: %v, reply: %+v)", args, f.targetOnDisk(t), r.res)
		case <-time.After(deleteBound):
			t.Fatalf("delete %v did not return within %v", args, 2*deleteBound)
		}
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

func assertReindexInFlight(t *testing.T, out map[string]any) {
	t.Helper()
	assert.Equal(t, true, out["is_error"])
	assert.Equal(t, string(ErrCodeFileViewPending), out["error_code"])
	assert.Equal(t, true, out["retriable"])
	assert.Equal(t, map[string]any{"reason": "reindex_in_flight", "retry_scope": "read_only", "delivery_unknown": false}, out["data"])
}

// Given an external save whose re-index holds b.go, the only caller file,
// between its eviction and its re-add, when safe_delete_symbol deletes
// Target for real, then it deletes nothing and answers a typed retriable
// refusal; after the window the same delete sees the reference.
func TestSafeDeleteRefusesWhileTheCallerFileIsReplaced(t *testing.T) {
	f := newReindexGapFixture(t)
	done := f.saveCaller(t)
	assertReindexInFlight(t, f.delete(t, f.target, false))
	assert.True(t, f.targetOnDisk(t), "nothing was deleted")
	f.open()
	await(t, done, "the re-index of b.go")
	out := f.delete(t, f.target, false)
	assert.Equal(t, "rejected_has_references", out["status"])
	assert.True(t, f.targetOnDisk(t))
}

// Given the daemon's multi-repository server, where repo-b's b.go holds the
// only (cross-repository) call to repo-a's Target, when repo-b's indexer
// holds b.go inside its window and Target is deleted for real, then the
// delete watches repo-b's indexer too: it refuses and deletes nothing.
func TestSafeDeleteWatchesEveryRepositoryIndexer(t *testing.T) {
	f := newCrossRepoReindexGapFixture(t)
	require.Equal(t, "rejected_has_references", f.delete(t, f.target, false)["status"],
		"the fixture's cross-repository call must count as a reference")
	done := f.saveCaller(t)
	assertReindexInFlight(t, f.delete(t, f.target, false))
	assert.True(t, f.targetOnDisk(t), "nothing was deleted")
	f.open()
	await(t, done, "the re-index of b.go")
}

// Given the same held window, when the delete is a dry run, then it answers
// at once from the graph as before (a preview) and never waits.
func TestSafeDeleteDryRunInTheWindowIsUnchanged(t *testing.T) {
	f := newReindexGapFixture(t)
	waited := false
	safeDeleteReplaceTestHooks.waiting = func() { waited = true }
	done := f.saveCaller(t)
	out := f.delete(t, f.target, true)
	assert.Equal(t, "preview", out["status"])
	assert.False(t, waited)
	assert.True(t, f.targetOnDisk(t))
	f.open()
	await(t, done, "the re-index of b.go")
}

// Given no re-index in flight, when an unreferenced symbol is deleted, then
// it is deleted; and when a referenced one is, then it is refused.
func TestSafeDeleteWithNoReplaceKeepsItsVerdicts(t *testing.T) {
	f := newReindexGapFixture(t)
	assert.Equal(t, "rejected_has_references", f.delete(t, f.target, false)["status"])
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
	out := f.delete(t, f.target, false)
	f.open()
	await(t, done, "the re-index of b.go")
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
	var saveErr error
	snapshots := 0
	safeDeleteReplaceTestHooks.snapshotted = func() {
		snapshots++
		if snapshots == 1 {
			done, saveErr = f.startSave()
			safeDeleteReplaceTestHooks.waiting = func() {
				safeDeleteReplaceTestHooks.waiting = nil
				f.open()
			}
		}
	}
	out := f.delete(t, f.target, false)
	f.open()
	require.NoError(t, saveErr)
	if done != nil {
		await(t, done, "the re-index of b.go")
	}
	assert.Equal(t, 2, snapshots)
	assert.Equal(t, "rejected_has_references", out["status"])
	assert.EqualValues(t, 1, out["reference_count"])
	assert.True(t, f.targetOnDisk(t))
}

// inEdgesSpy runs after on each in-edge read, once that read has its answer.
type inEdgesSpy struct {
	graph.Store
	after func()
}

func (s inEdgesSpy) GetInEdges(id string) []*graph.Edge {
	edges := s.Store.GetInEdges(id)
	if s.after != nil {
		s.after()
	}
	return edges
}

// Given re-indexes of the caller file that each start after the delete's idle
// snapshot and end right after its reference read, so the read sees b.go
// empty and the next snapshot sees no re-index in flight, when the request's
// wait deadline passes, then the delete stops starting over and refuses.
func TestSafeDeleteRefusesWhenReplacesKeepRunningPastItsDeadline(t *testing.T) {
	f := newReindexGapFixture(t)
	f.open()
	entered, proceed := make(chan struct{}), make(chan struct{})
	t.Cleanup(indexer.SetStructuralReplaceHookForTest(func(_ string, paths []string) {
		if slices.ContainsFunc(paths, func(p string) bool { return strings.HasSuffix(p, "b.go") }) {
			entered <- struct{}{}
			<-proceed
		}
	}))
	// Past stop no new re-index starts, so a delete that ignored its deadline
	// gets a clean count and returns instead of spinning.
	stop := time.Now().Add(deleteBound / 2)
	var inFlight <-chan struct{}
	var hookErr error
	bounded := func(ch <-chan struct{}, what string) {
		select {
		case <-ch:
		case <-time.After(deleteBound):
			hookErr = errors.Join(hookErr, errors.New(what+" did not happen in time"))
		}
	}
	safeDeleteReplaceTestHooks.snapshotted = func() {
		if hookErr != nil || time.Now().After(stop) {
			return
		}
		if hookErr = f.writeCaller(); hookErr != nil {
			return
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = f.idx.IndexFile(f.b)
		}()
		bounded(entered, "the re-index reaching its window")
		inFlight = done
	}
	f.s.graph = inEdgesSpy{Store: f.s.graph, after: func() {
		if inFlight == nil {
			return
		}
		select {
		case proceed <- struct{}{}:
		case <-time.After(deleteBound):
			hookErr = errors.Join(hookErr, errors.New("the held re-index never took its release"))
		}
		bounded(inFlight, "the re-index finishing")
		inFlight = nil
	}}
	out := f.deleteWith(t, map[string]any{"id": f.target, "dry_run": false,
		"wait_deadline": time.Now().Add(50 * time.Millisecond).Format(time.RFC3339Nano)})
	require.NoError(t, hookErr)
	assertReindexInFlight(t, out)
	assert.True(t, f.targetOnDisk(t))
}
