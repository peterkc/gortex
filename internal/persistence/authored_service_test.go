package persistence

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuthoredOwnerSQLiteRowsPartitionsAndReopen(t *testing.T) {
	base := t.TempDir()
	workspace := filepath.Join(base, "sidecar.sqlite")
	global := filepath.Join(base, "memories", "sidecar.sqlite")
	dataDir := t.TempDir()
	owner := NewAuthoredService(dataDir)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	records := owner.Sidecar(workspace)
	globals := owner.Sidecar(global)
	at := time.Unix(100, 42).UTC()
	note := NoteEntry{ID: "same", Timestamp: at, UpdatedAt: at, Body: "note", Tags: []string{"tag", "tag"}, AutoLinks: []string{"x"}, SessionID: "session", ClientName: "client", FilePath: "nested/../file.go", SymbolID: "symbol", RepoPrefix: "r", WorkspaceID: "w", ProjectID: "p", Pinned: true}
	memory := MemoryEntry{ID: "same", Timestamp: at, UpdatedAt: at, LastAccessed: at, AccessCount: 7, Body: "workspace", Title: "title", Kind: "decision", Source: "user", Confidence: 0.75, Importance: 5, AuthorAgent: "agent", SymbolIDs: []string{"x", "x"}, FilePaths: []string{"file.go"}, AutoLinks: []string{"y"}, Tags: []string{"tag"}, WorkspaceID: "w", ProjectID: "p", RepoPrefix: "r", SupersededBy: "next", Pinned: true}
	notebook := NotebookRow{ID: "same", Title: "title", Body: "notebook", Tags: []string{"tag"}, SymbolIDs: []string{"x"}, UsedCount: 9, Created: at, Updated: at, LastUsed: at}
	suppression := SuppressionEntry{IdentityKey: "same", Rule: "rule", Category: "category", File: "file.go", SymbolID: "x", Reason: "reason", Author: "author", HitCount: 3, Created: at, LastHit: at}
	promotion := PromotedToolEntry{Tool: "tool", WorkspaceID: "w", PromotedEpoch: 1, LastUsedEpoch: 2, UseCount: 3, UpdatedAt: at}
	scope := ScopeRow{Name: "scope", Description: "description", Repos: []string{"r", "r"}, Paths: []string{"src", "src"}}
	require.NoError(t, records.UpsertNote("repo", note))
	require.NoError(t, records.UpsertMemory("repo", memory))
	globalMemory := memory
	globalMemory.Body = "global"
	require.NoError(t, globals.UpsertMemory("repo", globalMemory))
	require.NoError(t, records.UpsertNotebook("repo", notebook))
	require.NoError(t, records.UpsertSuppression("repo", suppression))
	require.NoError(t, records.UpsertPromotedTool("repo", promotion))
	require.NoError(t, records.UpsertScope(scope))
	direct, err := OpenSidecar(workspace)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, direct.Close()) })
	require.NoError(t, direct.UpsertNote("repo", note))
	require.NoError(t, direct.UpsertMemory("repo", memory))
	require.NoError(t, direct.UpsertNotebook("repo", notebook))
	require.NoError(t, direct.UpsertSuppression("repo", suppression))
	require.NoError(t, direct.UpsertPromotedTool("repo", promotion))
	require.NoError(t, direct.UpsertScope(scope))
	compare := func() {
		wn, err := direct.LoadNotesRows("repo")
		require.NoError(t, err)
		require.Len(t, wn, 1)
		gn, err := records.LoadNotesRows("repo")
		require.NoError(t, err)
		require.Equal(t, wn, gn)
		wm, err := direct.LoadMemoriesRows("repo")
		require.NoError(t, err)
		require.Len(t, wm, 1)
		gm, err := records.LoadMemoriesRows("repo")
		require.NoError(t, err)
		require.Equal(t, wm, gm)
		require.Equal(t, "workspace", gm[0].Body)
		globalRows, err := globals.LoadMemoriesRows("repo")
		require.NoError(t, err)
		require.Len(t, globalRows, 1)
		require.Equal(t, "global", globalRows[0].Body)
		wb, err := direct.LoadNotebookRows("repo")
		require.NoError(t, err)
		require.Len(t, wb, 1)
		gb, err := records.LoadNotebookRows("repo")
		require.NoError(t, err)
		require.Equal(t, wb, gb)
		one, ok := records.GetNotebookRow("repo", "same")
		require.True(t, ok)
		require.Equal(t, wb[0], one)
		ws, err := direct.LoadSuppressions("repo")
		require.NoError(t, err)
		require.Len(t, ws, 1)
		gs, err := records.LoadSuppressions("repo")
		require.NoError(t, err)
		require.Equal(t, ws, gs)
		oneSuppression, ok := records.LoadSuppression("repo", "same")
		require.True(t, ok)
		require.Equal(t, ws[0], oneSuppression)
		wp, err := direct.LoadPromotedTools("repo")
		require.NoError(t, err)
		require.Len(t, wp, 1)
		gp, err := records.LoadPromotedTools("repo")
		require.NoError(t, err)
		require.Equal(t, wp, gp)
		wc, err := direct.LoadScopes()
		require.NoError(t, err)
		require.Len(t, wc, 1)
		gc, err := records.LoadScopes()
		require.NoError(t, err)
		require.Equal(t, wc, gc)
		missing, err := records.LoadNotesRows("missing")
		require.NoError(t, err)
		require.Nil(t, missing)
		require.NoError(t, records.TrimNotes("repo", 0))
		require.NoError(t, records.TrimMemories("repo", 0))
		// Both rows are pinned; trimming preserves them as on SQLite.
	}
	compare()
	require.NoError(t, owner.Close())
	owner = NewAuthoredService(dataDir)
	records, globals = owner.Sidecar(workspace), owner.Sidecar(global)
	direct, err = OpenSidecar(workspace)
	require.NoError(t, err)
	compare()
	for _, call := range []func() error{
		func() error { return records.DeleteNote("repo", "missing") },
		func() error { return records.DeleteMemory("repo", "missing") },
		func() error { return records.DeleteNotebook("repo", "missing") },
		func() error { return records.DeleteSuppression("repo", "missing") },
		func() error { return records.DeletePromotedTool("repo", "missing") },
		func() error { return records.DeleteScope("missing") },
	} {
		require.NoError(t, call())
	}
	epoch, err := records.BumpSessionEpoch("repo")
	require.NoError(t, err)
	require.EqualValues(t, 1, epoch)
	require.NoError(t, records.BumpSuppressionHit("repo", "same", at.Add(time.Second)))
	require.NoError(t, records.NotebookPrune("repo", at.Add(-time.Second)))
}

func TestAuthoredOwnerAliasesShareOneHandle(t *testing.T) {
	base := t.TempDir()
	real := filepath.Join(base, "real")
	require.NoError(t, os.Mkdir(real, 0o700))
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(real, alias); err != nil {
		t.Skipf("symlink fixture unavailable: %v", err)
	}
	owner := NewAuthoredService(t.TempDir())
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	first := owner.Sidecar(filepath.Join(real, "sidecar.sqlite"))
	second := owner.Sidecar(filepath.Join(alias, "sidecar.sqlite"))
	require.Same(t, first, second)
	canonicalReal, err := filepath.EvalSymlinks(real)
	require.NoError(t, err)
	require.Equal(t, []string{filepath.Join(canonicalReal, "sidecar.sqlite")}, owner.SidecarPaths())
	require.NoError(t, first.UpsertNote("repo", NoteEntry{ID: "note", Body: "shared"}))
	require.NoError(t, second.Close(), "borrower close must not close the shared owner")
	rows, err := first.LoadNotesRows("repo")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.NoError(t, owner.Close())
	_, err = second.LoadNotesRows("repo")
	require.ErrorIs(t, err, ErrAuthoredServiceClosed)
	require.ErrorIs(t, second.OpenError(), ErrAuthoredServiceClosed)
	// Native SQLite no-ops still return before DB access.
	require.NoError(t, second.NotebookPrune("repo", time.Time{}))
	require.NoError(t, second.ApplyAccounting(AccountingBatch{}))
	changed, err := second.PrefixSymbolIDs("", nil)
	require.NoError(t, err)
	require.Zero(t, changed)
	reopened, err := OpenAuthoredStore(owner.store.dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	require.NotSame(t, first.store, reopened)
}

func TestAuthoredOwnerRetainsOpenCauseAndRetriesOnlyPerCall(t *testing.T) {
	base := t.TempDir()
	parent := filepath.Join(base, "blocked")
	require.NoError(t, os.WriteFile(parent, []byte("not a directory"), 0o600))
	owner := NewAuthoredService(t.TempDir())
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	open := owner.open
	var attempts atomic.Int64
	owner.open = func(path string) (*AuthoredStore, error) {
		attempts.Add(1)
		if info, err := os.Stat(parent); err == nil && !info.IsDir() {
			return nil, errors.New("blocked authored root")
		}
		return open(path)
	}
	records := owner.Sidecar(filepath.Join(t.TempDir(), "sidecar.sqlite"))
	require.Zero(t, attempts.Load())
	_, err := records.LoadNotesRows("repo")
	require.Error(t, err)
	require.Same(t, err, records.OpenError())
	require.EqualValues(t, 1, attempts.Load())
	_, err = records.LoadNotesRows("repo")
	require.Error(t, err)
	require.EqualValues(t, 2, attempts.Load())
	require.NoError(t, os.Remove(parent))
	require.NoError(t, os.Mkdir(parent, 0o700))
	require.NoError(t, records.UpsertNote("repo", NoteEntry{ID: "recovered", Body: "kept"}))
	require.Nil(t, records.OpenError())
	require.EqualValues(t, 3, attempts.Load())
	rows, err := records.LoadNotesRows("repo")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.EqualValues(t, 3, attempts.Load(), "successful handle is reused")
}

func TestAuthoredOwnerSerializesReopenAndJoinsCallsBeforeClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		owner := NewAuthoredService(t.TempDir())
		path := filepath.Join(t.TempDir(), "sidecar.sqlite")
		records := owner.Sidecar(path)
		open := owner.open
		entered, release := make(chan struct{}), make(chan struct{})
		var attempts atomic.Int64
		owner.open = func(path string) (*AuthoredStore, error) {
			if attempts.Add(1) == 1 {
				close(entered)
				<-release
			}
			return open(path)
		}
		var callers sync.WaitGroup
		failures := make(chan error, 4)
		for range 4 {
			callers.Go(func() { failures <- records.UpsertNote("repo", NoteEntry{ID: "one"}) })
		}
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("open did not start")
		}
		require.EqualValues(t, 1, attempts.Load())
		close(release)
		callers.Wait()
		close(failures)
		for err := range failures {
			require.NoError(t, err)
		}
		require.EqualValues(t, 1, attempts.Load())
		inCall, finishCall := make(chan struct{}), make(chan struct{})
		finished := make(chan error, 1)
		go func() {
			finished <- records.withSidecar(func(s *AuthoredStore) error {
				close(inCall)
				<-finishCall
				return s.UpsertNote("repo", NoteEntry{ID: "last"})
			})
		}()
		<-inCall
		closed := make(chan error, 1)
		go func() { closed <- owner.Close() }()
		synctest.Wait()
		// The in-flight call retains the owner even when close is requested.
		closedEarly := false
		select {
		case err := <-closed:
			closedEarly = true
			t.Errorf("closed before admitted call finished: %v", err)
		default:
		}
		close(finishCall)
		require.NoError(t, <-finished)
		if !closedEarly {
			require.NoError(t, <-closed)
		}
		require.NoError(t, owner.Close())
		require.ErrorIs(t, records.UpsertNote("repo", NoteEntry{ID: "late"}), ErrAuthoredServiceClosed)
		require.EqualValues(t, 1, attempts.Load(), "closed service must not reopen")
	})
}

func TestAuthoredOwnerAccountingMatchesSQLiteAndRollsBackWholeBatch(t *testing.T) {
	direct, err := OpenSidecar(filepath.Join(t.TempDir(), "direct.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, direct.Close()) })
	owner := NewAuthoredService(t.TempDir())
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	records := owner.Sidecar(filepath.Join(t.TempDir(), "service.sqlite"))
	at := time.Unix(100, 42).UTC()
	events := []SavingsEvent{{TS: at, SessionID: "s", Tool: "read", Repo: "r", Language: "go", Model: "m", Client: "c", Returned: 3, Saved: 7}, {TS: at.Add(-time.Second), SessionID: "s", Tool: "search", Returned: 2, Saved: 5}}
	cli := []CLIEvent{{TS: at, SessionID: "s", Verb: "query"}, {TS: at.Add(-time.Second), SessionID: "s", Verb: "repos"}, {TS: at, SessionID: "s", Verb: "call"}}
	require.NoError(t, direct.AddSavingsObservations(events))
	for _, ev := range cli {
		require.NoError(t, direct.AddCLIEvent(ev.TS, ev.SessionID, ev.Verb))
	}
	require.NoError(t, records.ApplyAccounting(AccountingBatch{Savings: events, CLI: cli}))
	we, err := direct.SavingsEventsSince(time.Time{})
	require.NoError(t, err)
	require.Len(t, we, 2)
	ge, err := records.SavingsEventsSince(time.Time{})
	require.NoError(t, err)
	require.Equal(t, we, ge)
	wc, err := direct.CLIEventsBySession("s")
	require.NoError(t, err)
	require.Len(t, wc, 3)
	gc, err := records.CLIEventsBySession("s")
	require.NoError(t, err)
	require.Equal(t, wc, gc)
	gc, err = records.CLIEventsSince(time.Time{})
	require.NoError(t, err)
	require.Equal(t, wc, gc)
	wt, wf, wl, err := direct.SavingsTotals()
	require.NoError(t, err)
	gt, gf, gl, err := records.SavingsTotals()
	require.NoError(t, err)
	require.Equal(t, wt, gt)
	require.Equal(t, wf, gf)
	require.Equal(t, wl, gl)
	wtool, err := direct.SavingsToolTotals(time.Time{})
	require.NoError(t, err)
	gtool, err := records.SavingsToolTotals(time.Time{})
	require.NoError(t, err)
	require.Equal(t, wtool, gtool)
	wm, err := direct.SavingsModelTotals(time.Time{})
	require.NoError(t, err)
	gm, err := records.SavingsModelTotals(time.Time{})
	require.NoError(t, err)
	require.Equal(t, wm, gm)
	wclient, err := direct.SavingsClientTotals(time.Time{})
	require.NoError(t, err)
	gclient, err := records.SavingsClientTotals(time.Time{})
	require.NoError(t, err)
	require.Equal(t, wclient, gclient)
	require.False(t, records.SavingsLegacyImportDone())
	require.NoError(t, records.ImportLegacySavings(nil, time.Time{}, time.Time{}, nil))
	require.True(t, records.SavingsLegacyImportDone())
	require.NoError(t, records.ResetSavings())
	records.store.engine.fault = func(point string) error {
		if point == "before_commit" {
			return errors.New("rejected")
		}
		return nil
	}
	err = records.ApplyAccounting(AccountingBatch{Savings: events, CLI: []CLIEvent{{TS: at, Verb: "reject"}}})
	require.ErrorContains(t, err, "rejected")
	ge, err = records.SavingsEventsSince(time.Time{})
	require.NoError(t, err)
	require.Nil(t, ge)
	gt, _, _, err = records.SavingsTotals()
	require.NoError(t, err)
	require.Empty(t, gt)
	gc, err = records.CLIEventsSince(time.Time{})
	require.NoError(t, err)
	require.Equal(t, wc, gc)
	require.True(t, records.SavingsLegacyImportDone(), "reset preserves migration mark")
}

func TestAuthoredOwnerProcessReopenHelper(t *testing.T) {
	path := os.Getenv("GORTEX_TEST_AUTHORED_OWNER")
	if path == "" {
		return
	}
	owner := NewAuthoredService(filepath.Dir(path))
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	rows, err := owner.Sidecar(path).LoadNotesRows("repo")
	require.NoError(t, err)
	require.Equal(t, []NoteEntry{{ID: "persisted", Body: "survives"}}, rows)
}

func TestAuthoredOwnerProcessReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sidecar.sqlite")
	owner := NewAuthoredService(filepath.Dir(path))
	require.NoError(t, owner.Sidecar(path).UpsertNote("repo", NoteEntry{ID: "persisted", Body: "survives"}))
	require.NoError(t, owner.Close())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestAuthoredOwnerProcessReopenHelper$")
	cmd.Env = append(os.Environ(), "GORTEX_TEST_AUTHORED_OWNER="+path)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	require.ErrorIs(t, owner.Sidecar(path).OpenError(), ErrAuthoredServiceClosed)
}

func TestAuthoredOwnerCloseBeforeCallsCreatesNothing(t *testing.T) {
	base := t.TempDir()
	owner := NewAuthoredService(base)
	records := owner.Sidecar(filepath.Join(base, "sidecar.sqlite"))
	require.NoError(t, owner.Close())
	require.NoError(t, owner.Close())
	_, err := records.LoadNotesRows("repo")
	require.ErrorIs(t, err, ErrAuthoredServiceClosed)
	entries, err := os.ReadDir(base)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestAuthoredOwnerPermissionCauseMatchesSQLiteAndRecovers(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("fixture needs Unix mode permissions for a non-root user")
	}
	parent := filepath.Join(t.TempDir(), "denied")
	require.NoError(t, os.Mkdir(parent, 0o700))
	owner := NewAuthoredService(parent)
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700); require.NoError(t, owner.Close()) })
	records := owner.Sidecar(DefaultSidecarPath(parent))
	require.NoError(t, os.Chmod(parent, 0))
	_, pathErr := ResolveAuthoredPaths(parent)
	require.ErrorIs(t, pathErr, os.ErrPermission)
	_, err := records.LoadNotesRows("repo")
	require.ErrorIs(t, err, os.ErrPermission)
	require.NotErrorIs(t, err, ErrAuthoredOwnerHeld)
	require.Same(t, err, records.OpenError())
	require.NoError(t, os.Chmod(parent, 0o700))
	require.NoError(t, records.UpsertNote("repo", NoteEntry{ID: "after-permission"}))
	require.Nil(t, records.OpenError())
}

func TestAuthoredServiceAvailabilityRetriesOnceAndReusesOpenHandle(t *testing.T) {
	owner := NewAuthoredService(t.TempDir())
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	cause := errors.New("initial authored open fault")
	failed := true
	opens := 0
	owner.open = func(path string) (*AuthoredStore, error) {
		opens++
		if failed {
			return nil, cause
		}
		return openRuntimeAuthored(path)
	}
	records := owner.Sidecar(filepath.Join(t.TempDir(), "sidecar.sqlite"))
	_, err := records.LoadNotesRows("repo")
	require.ErrorIs(t, err, cause)
	require.Equal(t, 1, opens)
	require.ErrorIs(t, owner.EnsureAvailable(), cause)
	require.Equal(t, 2, opens, "one reopen attempt per next availability call")
	require.ErrorIs(t, records.OpenError(), cause)
	failed = false
	require.NoError(t, owner.EnsureAvailable())
	require.Equal(t, 3, opens)
	require.NoError(t, records.OpenError())
	require.Zero(t, owner.unopened)
	for range 3 {
		require.NoError(t, owner.EnsureAvailable())
	}
	require.Equal(t, 3, opens, "healthy calls reuse the opened handle")
	require.NoError(t, owner.Close())
	require.ErrorIs(t, owner.EnsureAvailable(), ErrAuthoredServiceClosed)
}
