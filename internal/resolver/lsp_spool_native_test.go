package resolver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func nativeLSPWork(file string, line int, target string) deferredLSPEdge {
	return deferredLSPEdge{edge: &graph.Edge{FilePath: file, Line: line, From: "repo:src::Caller", To: "unresolved::" + target, Kind: graph.EdgeCalls, Confidence: 0.75, ConfidenceLabel: "inferred", Origin: "heuristic", Tier: "local", CrossRepo: true, Meta: map[string]any{"origin": "fixture", "receiver": "T"}}, target: target}
}
func nativeLSPSpool(t *testing.T) *deferredLSPSpool {
	t.Helper()
	spool, err := newDeferredLSPSpool()
	require.NoError(t, err)
	t.Cleanup(spool.close)
	return spool
}
func nativeLSPAll(t *testing.T, spool *deferredLSPSpool, start *deferredLSPWorkKey) []lspSpoolRecord {
	t.Helper()
	var out []lspSpoolRecord
	iterator := spool.iterator(start)
	for {
		page, done, err := iterator.next(2)
		require.NoError(t, err)
		out = append(out, page...)
		if done {
			return out
		}
	}
}
func redirectNativeLSPTempRoot(t *testing.T, path string) {
	t.Helper()
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, path)
	}
	if os.TempDir() != path {
		t.Skipf("temp root not redirectable on this platform: %q", os.TempDir())
	}
}
func TestNativeLSPSpoolOwnerFailureCleanupAndReopen(t *testing.T) {
	redirectNativeLSPTempRoot(t, filepath.Join(t.TempDir(), "missing", "tmp"))
	_, err := newDeferredLSPSpool()
	require.Error(t, err)
	g, _ := lspBudgetGraph("Alpha", "Beta")
	resolver := New(g)
	defer func() {
		if resolver.lspDeferredSpool != nil {
			resolver.lspDeferredSpool.close()
		}
	}()
	resolver.SetLSPHelper(&flippingLSPHelper{})
	_, err = resolver.ResolveAllContext(t.Context())
	require.Error(t, err)
	require.Nil(t, resolver.lspDeferredSpool)
	redirectNativeLSPTempRoot(t, t.TempDir())
	spool := nativeLSPSpool(t)
	work := nativeLSPWork("src/a.ts", 7, "Foo")
	require.NoError(t, spool.append([]deferredLSPEdge{work}))
	path := spool.path
	require.NoError(t, closeNativeLSPHandle(spool))
	require.ErrorIs(t, spool.append([]deferredLSPEdge{work}), os.ErrClosed)
	reopened, err := openDeferredLSPSpool(path)
	require.NoError(t, err)
	records := nativeLSPAll(t, reopened, nil)
	require.Len(t, records, 1)
	require.True(t, records[0].payload.matches(work.edge))
	reopened.close()
	reopened.close()
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = openDeferredLSPSpool(path)
	require.Error(t, err)
	var nilSpool *deferredLSPSpool
	nilSpool.close()
	require.Zero(t, nilSpool.count())
}
func TestNativeLSPSpoolTupleOrderReplacementAndWrap(t *testing.T) {
	spool := nativeLSPSpool(t)
	works := []deferredLSPEdge{
		nativeLSPWork("src/a.ts", -1, "A"), nativeLSPWork("src/a.ts", 0, "A"), nativeLSPWork("src/a.ts", 10, "A"),
		nativeLSPWork("src/a.ts", 10, "B"), nativeLSPWork("src/a.ts\x00nested", -7, "C"), nativeLSPWork("src/a.ts/child", 1, "D"), nativeLSPWork("src/z.ts", 1, "Z"),
	}
	works[3].edge.From = "repo:src::Caller\x00member"
	works[4].edge.Kind = graph.EdgeReferences
	works[5].target = "D\x00tail"
	for i := len(works) - 1; i >= 0; i-- {
		require.NoError(t, spool.append([]deferredLSPEdge{works[i]}))
	}
	duplicate := works[2]
	copyEdge := *duplicate.edge
	duplicate.edge = &copyEdge
	duplicate.edge.Confidence = 0.4
	duplicate.edge.ConfidenceLabel = "new"
	duplicate.edge.Origin = "lsp"
	duplicate.edge.Tier = "cross"
	duplicate.edge.CrossRepo = false
	duplicate.edge.Meta = map[string]any{"changed": "yes"}
	duplicate.edge.To = "pkg::Target"
	duplicate.carried = true
	require.NoError(t, spool.append([]deferredLSPEdge{works[2], duplicate}))
	works[2] = duplicate
	sort.Slice(works, func(i, j int) bool {
		return deferredLSPWorkKeyLess(deferredLSPWorkKeyFor(works[i]), deferredLSPWorkKeyFor(works[j]))
	})
	reopened, err := openDeferredLSPSpool(spool.path)
	require.NoError(t, err)
	records := nativeLSPAll(t, reopened, nil)
	require.Len(t, records, len(works))
	require.Equal(t, len(works), spool.count())
	for i, work := range works {
		require.Equal(t, deferredLSPWorkKeyFor(work), records[i].key)
		require.True(t, records[i].payload.matches(work.edge))
		require.Equal(t, work.carried, records[i].carried)
	}
	start := records[3].key
	wrapped := nativeLSPAll(t, spool, &start)
	want := append(append([]lspSpoolRecord(nil), records[3:]...), records[:3]...)
	require.Equal(t, want, wrapped)
	keys, done, err := spool.keysPage(&records[1].key, &records[5].key, 20)
	require.NoError(t, err)
	require.True(t, done)
	require.Equal(t, []deferredLSPWorkKey{records[2].key, records[3].key, records[4].key}, keys)
	keys, done, err = spool.keysPage(&records[5].key, &records[1].key, 2)
	require.NoError(t, err)
	require.True(t, done)
	require.Empty(t, keys)
}
func TestNativeLSPSpoolSparseMutationsAndExactRefresh(t *testing.T) {
	spool := nativeLSPSpool(t)
	a, b, c := nativeLSPWork("src/a.ts", 7, "A"), nativeLSPWork("src/a.ts", 7, "B"), nativeLSPWork("src/b.ts", 8, "C")
	a.edge.To = "bound::A"
	b.edge.To = "bound::B"
	c.edge.To = "bound::A"
	require.NoError(t, spool.append([]deferredLSPEdge{a, b, c}))
	records := nativeLSPAll(t, spool, nil)
	require.NoError(t, spool.markCarriedRange(&records[0].key, &records[2].key))
	require.NoError(t, spool.markCarried([]deferredLSPWorkKey{records[0].key, records[0].key, {filePath: "absent"}}))
	reverted := *a.edge
	reverted.To = "unresolved::A"
	reverted.Confidence = 0
	reverted.ConfidenceLabel = ""
	reverted.Origin = ""
	reverted.Tier = ""
	reverted.CrossRepo = false
	reverted.Meta = map[string]any{"guard": "reverted"}
	require.NoError(t, spool.refreshRevertedEdges([]lspSpoolRevert{{nil, "bound::A"}, {&reverted, "wrong"}, {&reverted, "bound::A"}}))
	records = nativeLSPAll(t, spool, nil)
	require.Len(t, records, 3)
	require.True(t, records[0].payload.matches(&reverted))
	require.True(t, records[1].payload.matches(b.edge))
	require.True(t, records[2].payload.matches(c.edge))
	require.True(t, records[0].carried)
	require.True(t, records[1].carried)
	require.False(t, records[2].carried)
	require.NoError(t, spool.deleteKeys([]deferredLSPWorkKey{records[1].key, records[1].key, {filePath: "absent"}}))
	require.Equal(t, 2, spool.count())
	require.NoError(t, spool.deleteKeys([]deferredLSPWorkKey{records[1].key}))
	require.Equal(t, 2, spool.count())
	require.NoError(t, spool.append([]deferredLSPEdge{b}))
	require.Equal(t, 3, spool.count())
	records = nativeLSPAll(t, spool, nil)
	require.False(t, records[1].carried)
	scoped := nativeLSPSpool(t)
	work := nativeLSPWork("repo/src/a.ts", 1, "T")
	work.edge.From, work.edge.To = "repo/src/a.ts::Caller", "repo::unresolved::T"
	require.NoError(t, scoped.append([]deferredLSPEdge{work}))
	require.True(t, scoped.hasForScope(map[string]struct{}{"repo": {}}))
	require.False(t, scoped.hasForScope(map[string]struct{}{"other": {}}))
}
func TestNativeLSPSpoolBoundedPayloadsAndKeyOnlyDrain(t *testing.T) {
	spool := nativeLSPSpool(t)
	var works []deferredLSPEdge
	for i := 0; i < 80; i++ {
		works = append(works, nativeLSPWork(fmt.Sprintf("f%03d.ts", i), i, "T"))
	}
	require.NoError(t, spool.append(works))
	runPath := ""
	var offset int64
	for _, name := range spool.levels {
		if name != "" {
			path := filepath.Join(spool.path, name)
			run, err := openLSPRun(path)
			require.NoError(t, err)
			key := "w" + lspDiskKey(deferredLSPWorkKeyFor(works[79]))
			require.NoError(t, run.seek(key))
			if run.key == key {
				runPath = path
				offset = run.payload
			}
			require.NoError(t, run.file.Close())
		}
	}
	require.NotEmpty(t, runPath)
	file, err := os.OpenFile(runPath, os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = file.WriteAt([]byte("!"), offset)
	require.NoError(t, err)
	require.NoError(t, file.Close())
	keys, _, err := spool.keysPage(nil, nil, 200)
	require.NoError(t, err)
	require.Len(t, keys, 80)
	require.NoError(t, spool.markCarriedRange(nil, nil), "range carry must not decode edge payloads")
	iterator := spool.iterator(nil)
	page, _, err := iterator.next(2)
	require.NoError(t, err)
	require.Len(t, page, 2)
	require.True(t, page[0].carried)
	_, _, err = spool.iterator(nil).next(100)
	require.Error(t, err)
}
func TestNativeLSPSpoolFailedPublicationAndCancellationKeepRows(t *testing.T) {
	spool := nativeLSPSpool(t)
	old := nativeLSPWork("old.ts", 1, "Old")
	next := nativeLSPWork("new.ts", 1, "New")
	require.NoError(t, spool.append([]deferredLSPEdge{old}))
	before := spool.levels
	current := filepath.Join(spool.path, "CURRENT")
	backup := current + ".saved"
	require.NoError(t, os.Rename(current, backup))
	require.NoError(t, os.Mkdir(current, 0o700))
	require.Error(t, spool.append([]deferredLSPEdge{next}))
	require.Equal(t, before, spool.levels)
	require.Equal(t, 1, spool.count())
	require.NoError(t, os.Remove(current))
	require.NoError(t, os.Rename(backup, current))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	spool.ctx = ctx
	require.ErrorIs(t, spool.append([]deferredLSPEdge{next}), context.Canceled)
	require.ErrorIs(t, spool.markCarriedRange(nil, nil), context.Canceled)
	_, _, err := spool.keysPage(nil, nil, 2)
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = spool.iterator(nil).next(2)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, before, spool.levels)
	spool.ctx = nil
	reopened, err := openDeferredLSPSpool(spool.path)
	require.NoError(t, err)
	records := nativeLSPAll(t, reopened, nil)
	require.Len(t, records, 1)
	require.True(t, records[0].payload.matches(old.edge))
}
func TestNativeLSPSpoolRejectsMalformedStateKeysAndFlags(t *testing.T) {
	for _, mode := range []string{"state", "trailing", "path", "count", "magic", "missing", "missing-current", "key", "flag", "missing-flag", "identity"} {
		t.Run(mode, func(t *testing.T) {
			spool := nativeLSPSpool(t)
			work := nativeLSPWork("src/a.ts", 1, "T")
			require.NoError(t, spool.append([]deferredLSPEdge{work}))
			current := filepath.Join(spool.path, "CURRENT")
			switch mode {
			case "state":
				require.NoError(t, os.WriteFile(current, []byte(`{"future":true}`), 0o600))
			case "trailing":
				data, err := os.ReadFile(current)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(current, append(data, []byte(` {}`)...), 0o600))
			case "path":
				require.NoError(t, os.WriteFile(current, []byte(`{"levels":["../outside"]}`), 0o600))
			case "count":
				require.NoError(t, os.WriteFile(current, []byte(`{"total":-1}`), 0o600))
			case "missing-current":
				require.NoError(t, os.Remove(current))
			case "magic", "missing":
				for _, name := range spool.levels {
					if name != "" {
						path := filepath.Join(spool.path, name)
						if mode == "missing" {
							require.NoError(t, os.Remove(path))
						} else {
							require.NoError(t, os.WriteFile(path, []byte("bad"), 0o600))
						}
						break
					}
				}
			case "key":
				require.NoError(t, spool.appendRun(t.Context(), []lspRunRecord{{"wbad", []byte("bad")}}, 2))
			case "flag":
				require.NoError(t, spool.appendRun(t.Context(), []lspRunRecord{{"c" + lspDiskKey(deferredLSPWorkKeyFor(work)), []byte{3}}}, 1))
			case "missing-flag":
				for i := range spool.levels {
					spool.levels[i] = ""
				}
				payload, err := encodeLSPPayload(spoolSnapshotPersistedEdge(work.edge))
				require.NoError(t, err)
				require.NoError(t, spool.appendRun(t.Context(), []lspRunRecord{{"w" + lspDiskKey(deferredLSPWorkKeyFor(work)), payload}}, 1))
			case "identity":
				wire := spoolSnapshotPersistedEdge(work.edge)
				wire.From = "wrong"
				payload, err := encodeLSPPayload(wire)
				require.NoError(t, err)
				require.NoError(t, spool.appendRun(t.Context(), []lspRunRecord{{"w" + lspDiskKey(deferredLSPWorkKeyFor(work)), payload}}, 1))
			}
			reopened, err := openDeferredLSPSpool(spool.path)
			if mode == "key" || mode == "flag" || mode == "missing-flag" || mode == "identity" {
				require.NoError(t, err)
				_, _, err = reopened.iterator(nil).next(4)
			}
			require.Error(t, err)
		})
	}
	for _, encoded := range []string{"", "\x00", "\x00x", lspKeyText("file") + "short", lspDiskKey(deferredLSPWorkKey{}) + "extra"} {
		_, err := parseLSPDiskKey(encoded)
		require.Error(t, err)
	}
	// CURRENT has a closed schema, independently of its Go field order.
	raw, err := json.Marshal(lspRunState{})
	require.NoError(t, err)
	require.Contains(t, string(raw), `"total"`)
}

func TestNativeLSPSpoolResolverCancellationRetainsRows(t *testing.T) {
	g, _ := lspBudgetGraph("Alpha", "Beta")
	r := New(g)
	t.Cleanup(func() {
		if r.lspDeferredSpool != nil {
			r.lspDeferredSpool.close()
		}
	})
	helper := &flippingLSPHelper{defPath: "target.ts", defLine: 1}
	r.SetLSPHelper(helper)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.OnComputeDone = cancel
	_, err := r.ResolveAllContext(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.NotNil(t, r.lspDeferredSpool)
	require.Equal(t, 2, r.lspDeferredSpool.count())
	require.Nil(t, r.lspDeferredSpool.ctx, "do not retain a cancelled pass context")
	r.OnComputeDone = nil
	_, err = r.ResolveAllContext(t.Context())
	require.NoError(t, err)
	require.Greater(t, helper.callCount(), 0)
}

func TestNativeLSPSpoolInteractiveRefreshDuringCancelledBulkYield(t *testing.T) {
	t.Setenv("GORTEX_RESOLVE_CHUNK", "1")
	t.Setenv("GORTEX_RESOLVE_CHUNK_SIZE", "1")
	g, _ := lspBudgetGraph("Alpha", "Beta")
	r := New(g)
	r.lspDeferredSpool = nativeLSPSpool(t)
	work := nativeLSPWork("queued.ts", 7, "Target")
	work.edge.To = "old-bound"
	require.NoError(t, r.lspDeferredSpool.append([]deferredLSPEdge{work}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	var interactiveContext context.Context
	var refreshErr, readErr error
	var rows []lspSpoolRecord
	r.chunkYieldHook = func() {
		calls++
		cancel()
		// Do not call FailNow while ResolveAllContext has yielded its mutex.
		r.mu.Lock()
		defer r.mu.Unlock()
		interactiveContext = r.lspDeferredSpool.ctx
		work.edge.To = "unresolved::Target"
		refreshErr = r.lspDeferredSpool.refreshRevertedEdges([]lspSpoolRevert{{edge: work.edge, oldBoundTo: "old-bound"}})
		rows, _, readErr = r.lspDeferredSpool.iterator(nil).next(2)
	}
	_, err := r.ResolveAllContext(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, calls)
	require.Nil(t, interactiveContext)
	require.NoError(t, refreshErr)
	require.NoError(t, readErr)
	require.Len(t, rows, 1)
	require.True(t, rows[0].payload.matches(work.edge))
	require.Nil(t, r.lspDeferredSpool.ctx)
}

func TestNativeLSPSpoolRestoresBulkContextAfterYield(t *testing.T) {
	t.Setenv("GORTEX_RESOLVE_CHUNK", "1")
	t.Setenv("GORTEX_RESOLVE_CHUNK_SIZE", "1")
	g, _ := lspBudgetGraph("Alpha", "Beta")
	r := New(g)
	r.lspDeferredSpool = nativeLSPSpool(t)
	require.NoError(t, r.lspDeferredSpool.append([]deferredLSPEdge{nativeLSPWork("queued.ts", 7, "Target")}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	yields := 0
	r.chunkYieldHook = func() { yields++ }
	var restored context.Context
	var joinErr error
	r.OnComputeDone = func() {
		restored = r.lspDeferredSpool.ctx
		cancel()
		_, _, joinErr = r.lspDeferredSpool.iterator(nil).next(1)
	}
	_, err := r.ResolveAllContext(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, yields)
	require.NotNil(t, restored, "the bulk pass lost its context after taking r.mu")
	require.Same(t, ctx, restored, "the bulk pass must regain its context after taking r.mu")
	require.ErrorIs(t, joinErr, context.Canceled, "a later spool join must see the cancelled bulk pass")
	require.Nil(t, r.lspDeferredSpool.ctx)
}
