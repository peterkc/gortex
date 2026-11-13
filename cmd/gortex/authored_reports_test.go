package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/savings"
)

func seedAuthoredReportRoot(t *testing.T, base string) {
	t.Helper()
	owner := persistence.NewAuthoredService(base)
	_, err := owner.Sidecar(persistence.DefaultSidecarPath(base)).CLIEventsSince(time.Time{})
	require.NoError(t, err)
	require.NoError(t, owner.Close())
}

// A fixture socket handler exchanges the existing envelopes over net.Pipe.
// There is no listening socket, live daemon or network sandbox exception.
type reportPipeClient struct {
	conn   net.Conn
	reader *bufio.Reader
	done   <-chan struct{}
}

func (c *reportPipeClient) Control(kind string, params any) (daemon.ControlResponse, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return daemon.ControlResponse{}, err
	}
	if err := daemon.WriteJSONLine(c.conn, daemon.ControlRequest{Kind: kind, Params: raw}); err != nil {
		return daemon.ControlResponse{}, err
	}
	line, err := c.reader.ReadBytes('\n')
	if err != nil {
		return daemon.ControlResponse{}, err
	}
	var response daemon.ControlResponse
	err = json.Unmarshal(line, &response)
	return response, err
}
func (c *reportPipeClient) Close() error { err := c.conn.Close(); <-c.done; return err }

func fixtureAuthoredSocket(controller *realController, wrongReply bool) authoredControlClient {
	client, peer := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer peer.Close()
		line, err := bufio.NewReader(peer).ReadBytes('\n')
		if err != nil {
			return
		}
		var req daemon.ControlRequest
		if json.Unmarshal(line, &req) != nil {
			return
		}
		var params daemon.AuthoredReportParams
		if json.Unmarshal(req.Params, &params) != nil {
			return
		}
		var result daemon.AuthoredReportResult
		if req.Kind == daemon.ControlAuthoredReset {
			result, err = controller.ResetAuthoredSavings(context.Background(), params.Root)
		} else {
			result, err = controller.AuthoredReport(context.Background(), params)
		}
		response := daemon.ControlResponse{OK: err == nil}
		if err != nil {
			response.ErrorCode = daemon.ErrInternal
			response.ErrorMsg = err.Error()
		} else {
			if wrongReply {
				result.Root += "-wrong"
			}
			response.Result, _ = json.Marshal(result)
		}
		_ = daemon.WriteJSONLine(peer, response)
	}()
	return &reportPipeClient{conn: client, reader: bufio.NewReader(client), done: done}
}

func installAuthoredSocket(t *testing.T, dial func(context.Context) (authoredControlClient, error)) {
	t.Helper()
	original := dialAuthoredReport
	dialAuthoredReport = dial
	t.Cleanup(func() { dialAuthoredReport = original })
}

func TestAuthoredReportDirectAndSocketCompleteEquality(t *testing.T) {
	base := t.TempDir()
	owner := persistence.NewAuthoredService(base)
	records := owner.Sidecar(persistence.DefaultSidecarPath(base))
	at := time.Unix(1800000000, 42).UTC()
	batch := persistence.AccountingBatch{
		Savings: []persistence.SavingsEvent{
			{TS: at, SessionID: "s", Tool: "read", Repo: "r", Language: "go", Client: "client", Model: "model", Saved: 21, Returned: 7},
			{TS: at.Add(-time.Hour), SessionID: "other", Tool: "search", Repo: "other", Language: "rs", Saved: 9, Returned: 3},
		},
		CLI: []persistence.CLIEvent{{TS: at.Add(-time.Minute), SessionID: "s", Verb: "edit.verify"}, {TS: at, SessionID: "s", Verb: "query.stats"}},
	}
	require.NoError(t, records.ApplyAccounting(batch))
	require.NoError(t, owner.Close())
	drop, err := persistence.NewAccountingDrop(persistence.AccountingBatch{Savings: []persistence.SavingsEvent{{TS: at, Tool: "pending", Saved: 999}}})
	require.NoError(t, err)
	require.NoError(t, drop.Publish(base))
	paths, err := persistence.ResolveAuthoredPaths(base)
	require.NoError(t, err)
	invalid := filepath.Join(paths.DropNew, "do-not-parse")
	require.NoError(t, os.WriteFile(invalid, []byte("not JSON"), 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(paths.DropBad, "quarantine"), 0o700))
	requests := []struct {
		kind   string
		params any
	}{
		{"receipt", receiptReportParams{SessionID: "s", Since: at.Add(-2 * time.Hour)}},
		{"savings", savingsReportParams{Since: at.Add(-2 * time.Hour)}},
		{"gain", gainReportParams{Since: 2 * time.Hour, Now: at}},
		{"doctor", doctorReportParams{Since: at.Add(-2 * time.Hour)}},
	}
	dialed := 0
	installAuthoredSocket(t, func(context.Context) (authoredControlClient, error) {
		dialed++
		return nil, errors.New("must not dial")
	})
	direct := map[string]json.RawMessage{}
	for _, req := range requests {
		direct[req.kind], err = runAuthoredReport(t.Context(), base, false, req.kind, req.params)
		require.NoError(t, err)
	}
	require.Zero(t, dialed)
	var receipt receiptLedgerReport
	require.NoError(t, json.Unmarshal(direct["receipt"], &receipt))
	require.Equal(t, receiptLedgerReport{Verbs: []string{"edit.verify", "query.stats"}, PendingDrops: 2}, receipt)
	var savingsData savingsLedgerReport
	require.NoError(t, json.Unmarshal(direct["savings"], &savingsData))
	require.Equal(t, savings.File{
		Version: 1, FirstSeen: at.Add(-time.Hour), LastUpdated: at,
		Totals:      savings.Totals{TokensSaved: 30, TokensReturned: 10, CallsCounted: 2},
		PerRepo:     map[string]*savings.Totals{"r": {TokensSaved: 21, TokensReturned: 7, CallsCounted: 1}, "other": {TokensSaved: 9, TokensReturned: 3, CallsCounted: 1}},
		PerLanguage: map[string]*savings.Totals{"go": {TokensSaved: 21, TokensReturned: 7, CallsCounted: 1}, "rs": {TokensSaved: 9, TokensReturned: 3, CallsCounted: 1}},
	}, savingsData.Snapshot)
	require.Equal(t, []savings.Event{
		{TS: at.Add(-time.Hour), SessionID: "other", Tool: "search", Repo: "other", Language: "rs", Saved: 9, Returned: 3},
		{TS: at, SessionID: "s", Tool: "read", Repo: "r", Language: "go", Client: "client", Model: "model", Saved: 21, Returned: 7},
	}, savingsData.Events)
	require.Equal(t, []savings.ToolTotal{{Tool: "read", Totals: savings.Totals{TokensSaved: 21, TokensReturned: 7, CallsCounted: 1}}, {Tool: "search", Totals: savings.Totals{TokensSaved: 9, TokensReturned: 3, CallsCounted: 1}}}, savingsData.Tools)
	require.Equal(t, []savings.DimTotal{{Name: "model", Totals: savings.Totals{TokensSaved: 21, TokensReturned: 7, CallsCounted: 1}}}, savingsData.Models)
	require.Equal(t, []savings.DimTotal{{Name: "client", Totals: savings.Totals{TokensSaved: 21, TokensReturned: 7, CallsCounted: 1}}}, savingsData.Clients)
	require.Equal(t, 2, savingsData.PendingDrops)
	var gain gainLedgerReport
	require.NoError(t, json.Unmarshal(direct["gain"], &gain))
	require.Equal(t, gainLedgerReport{Totals: savings.Totals{TokensSaved: 30, TokensReturned: 10, CallsCounted: 2}, PendingDrops: 2}, gain)
	owner = persistence.NewAuthoredService(base)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	records = owner.Sidecar(persistence.DefaultSidecarPath(base))
	_, err = records.CLIEventsSince(time.Time{})
	require.NoError(t, err)
	ledger := savings.NewWithRecords(records)
	t.Cleanup(func() { require.NoError(t, ledger.Close()) })
	ledger.AddObservation(savings.Observation{Tool: "buffered", Saved: 888})
	controller := &realController{authored: owner, resetSavings: ledger.Reset}
	dialAuthoredReport = func(context.Context) (authoredControlClient, error) {
		dialed++
		return fixtureAuthoredSocket(controller, false), nil
	}
	for _, req := range requests {
		got, err := runAuthoredReport(t.Context(), base, false, req.kind, req.params)
		require.NoError(t, err)
		require.JSONEq(t, string(direct[req.kind]), string(got), req.kind)
		require.Equal(t, 1, ledger.Pending(), "report flushed daemon accounting")
	}
	require.Equal(t, 4, dialed)
	var doctor doctorLedgerReport
	require.NoError(t, json.Unmarshal(direct["doctor"], &doctor))
	require.Equal(t, 2, doctor.Queue.Pending)
	require.Equal(t, 1, doctor.Queue.Quarantined)
	require.NotEmpty(t, doctor.Queue.Diagnostic)
	require.Equal(t, doctorSavings{
		Available: true, Events: 2, Saved: 30, Returned: 10, NoClient: 1, NoModel: 1,
		ByTool:   []doctorDimTotal{{Name: "read", Calls: 1, Saved: 21}, {Name: "search", Calls: 1, Saved: 9}},
		ByClient: []doctorDimTotal{{Name: "client", Calls: 1, Saved: 21}}, ByModel: []doctorDimTotal{{Name: "model", Calls: 1, Saved: 21}},
	}, doctor.Savings)
	data, err := os.ReadFile(invalid)
	require.NoError(t, err)
	require.Equal(t, "not JSON", string(data))
	before, err := records.CLIEventsSince(time.Time{})
	require.NoError(t, err)
	importer := persistence.NewAuthoredDropImporter(base, records)
	_, err = importer.Import(t.Context(), at)
	require.NoError(t, err)
	after, err := records.CLIEventsSince(time.Time{})
	require.NoError(t, err)
	require.Equal(t, before, after)
	queue, err := persistence.ReadAccountingQueueStatus(base)
	require.NoError(t, err)
	require.Zero(t, queue.Pending)
}

func TestAuthoredReportHeldWrongUnavailableAndReadOnlySelection(t *testing.T) {
	base := t.TempDir()
	seedAuthoredReportRoot(t, base)
	owner := persistence.NewAuthoredService(base)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	_, err := owner.Sidecar(persistence.DefaultSidecarPath(base)).CLIEventsSince(time.Time{})
	require.NoError(t, err)
	calls := 0
	installAuthoredSocket(t, func(context.Context) (authoredControlClient, error) {
		calls++
		return nil, errors.New("socket unavailable")
	})
	_, err = runAuthoredReport(t.Context(), base, true, "receipt", receiptReportParams{})
	require.ErrorContains(t, err, "direct read-only")
	require.Zero(t, calls)
	_, err = runAuthoredReport(t.Context(), base, false, "receipt", receiptReportParams{})
	require.ErrorContains(t, err, "socket unavailable")
	require.Equal(t, 1, calls)
	wrongBase := t.TempDir()
	seedAuthoredReportRoot(t, wrongBase)
	wrongOwner := persistence.NewAuthoredService(wrongBase)
	t.Cleanup(func() { require.NoError(t, wrongOwner.Close()) })
	controller := &realController{authored: wrongOwner}
	dialAuthoredReport = func(context.Context) (authoredControlClient, error) {
		return fixtureAuthoredSocket(controller, false), nil
	}
	_, err = runAuthoredReport(t.Context(), base, false, "receipt", receiptReportParams{})
	require.ErrorContains(t, err, "does not match selected")
	controller = &realController{authored: owner}
	dialAuthoredReport = func(context.Context) (authoredControlClient, error) {
		return fixtureAuthoredSocket(controller, true), nil
	}
	_, err = runAuthoredReport(t.Context(), base, false, "receipt", receiptReportParams{})
	require.ErrorContains(t, err, "returned root")
	dialAuthoredReport = func(context.Context) (authoredControlClient, error) {
		require.NoError(t, owner.Close())
		return fixtureAuthoredSocket(controller, false), nil
	}
	_, err = runAuthoredReport(t.Context(), base, false, "receipt", receiptReportParams{})
	require.ErrorContains(t, err, persistence.ErrAuthoredServiceClosed.Error())
}

func TestAuthoredReportRejectsMissingUnknownAndCancelledWithoutSocket(t *testing.T) {
	calls := 0
	installAuthoredSocket(t, func(context.Context) (authoredControlClient, error) { calls++; return nil, errors.New("must not dial") })
	base := t.TempDir()
	_, err := runAuthoredReport(t.Context(), base, false, "receipt", receiptReportParams{})
	require.ErrorIs(t, err, os.ErrNotExist)
	require.Zero(t, calls)
	entries, err := os.ReadDir(base)
	require.NoError(t, err)
	require.Empty(t, entries)
	seedAuthoredReportRoot(t, base)
	_, err = runAuthoredReport(t.Context(), base, false, "unknown", struct{}{})
	require.ErrorContains(t, err, "unknown authored report")
	direct, err := persistence.OpenAuthoredReport(base)
	require.NoError(t, err)
	require.NoError(t, direct.Close())
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = runAuthoredReport(ctx, base, false, "receipt", receiptReportParams{})
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, calls)
}

func TestAuthoredReportCommandsShowPendingAndNeverImportLegacy(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	base := platform.DataDir()
	seedAuthoredReportRoot(t, base)
	paths, err := persistence.ResolveAuthoredPaths(base)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(paths.DropNew, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(paths.DropNew, "unparsed"), []byte("not JSON"), 0o600))
	legacy := savings.DefaultPath()
	require.NoError(t, os.MkdirAll(filepath.Dir(legacy), 0o700))
	require.NoError(t, os.WriteFile(legacy, []byte(`{"tokens_saved":999999}`), 0o600))
	originalReset, originalDir, originalJSON := savingsReset, savingsCacheDir, savingsJSON
	savingsReset = false
	savingsCacheDir = ""
	savingsJSON = true
	t.Cleanup(func() { savingsReset = originalReset; savingsCacheDir = originalDir; savingsJSON = originalJSON })
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	var runErr error
	output := captureStdout(t, func() { runErr = runSavings(cmd, nil) })
	require.NoError(t, runErr)
	var rendered map[string]any
	require.NoError(t, json.Unmarshal([]byte(output), &rendered))
	require.Equal(t, paths.DB, rendered["path"])
	require.EqualValues(t, 1, rendered["pending_drops"])
	require.EqualValues(t, 0, rendered["calls_counted"])
	history, err := loadHistory("", 0, false)
	require.NoError(t, err)
	require.Equal(t, paths.DB, history.Path)
	require.Equal(t, 1, history.PendingDrops)
	var gain bytes.Buffer
	renderGainHistory(&gain, history, "")
	require.Contains(t, gain.String(), "Pending drops:  1")
	raw, err := runAuthoredReport(t.Context(), base, false, "gain", gainReportParams{SkipHistory: true})
	require.NoError(t, err)
	var skipped gainLedgerReport
	require.NoError(t, json.Unmarshal(raw, &skipped))
	require.Equal(t, 1, skipped.PendingDrops)
	receipt := contextBudgetReceipt{}
	require.NoError(t, attachReceiptPartB(&receipt))
	require.Equal(t, 1, receipt.PendingDrops)
	var receiptOut bytes.Buffer
	cmd.SetOut(&receiptOut)
	require.NoError(t, renderReceipt(cmd, receipt, "json"))
	require.Contains(t, receiptOut.String(), `"pending_drops": 1`)
	doctor, err := loadDoctorLedger(time.Time{})
	require.NoError(t, err)
	require.Equal(t, 1, doctor.Queue.Pending)
	data, err := os.ReadFile(legacy)
	require.NoError(t, err)
	require.Equal(t, `{"tokens_saved":999999}`, string(data))
	_, err = os.Stat(legacy + ".bak")
	require.True(t, os.IsNotExist(err))
	data, err = os.ReadFile(filepath.Join(paths.DropNew, "unparsed"))
	require.NoError(t, err)
	require.Equal(t, "not JSON", string(data))
}

func TestAuthoredReportResetRequiresMatchingDaemonAndReadOnlyOverrideRefuses(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	base := platform.DataDir()
	seedAuthoredReportRoot(t, base)
	originalReset, originalDir := savingsReset, savingsCacheDir
	savingsReset = true
	savingsCacheDir = ""
	t.Cleanup(func() { savingsReset = originalReset; savingsCacheDir = originalDir })
	dialed := 0
	installAuthoredSocket(t, func(context.Context) (authoredControlClient, error) {
		dialed++
		return nil, errors.New("no fixture daemon")
	})
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	err := runSavings(cmd, nil)
	require.ErrorContains(t, err, "start it with")
	require.Equal(t, 1, dialed)
	selected := filepath.Join(t.TempDir(), "must-not-create")
	savingsCacheDir = selected
	err = runSavings(cmd, nil)
	require.ErrorContains(t, err, "read-only")
	require.Equal(t, 1, dialed)
	_, err = os.Stat(selected)
	require.True(t, os.IsNotExist(err))
	savingsCacheDir = ""
	owner := persistence.NewAuthoredService(base)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	records := owner.Sidecar(persistence.DefaultSidecarPath(base))
	require.NoError(t, records.AddSavingsObservations([]persistence.SavingsEvent{{TS: time.Now(), Tool: "committed", Saved: 17}}))
	ledger := savings.NewWithRecords(records)
	t.Cleanup(func() { require.NoError(t, ledger.Close()) })
	ledger.AddObservation(savings.Observation{Tool: "buffered", Saved: 23})
	controller := &realController{authored: owner, resetSavings: ledger.Reset}
	dialAuthoredReport = func(context.Context) (authoredControlClient, error) {
		return fixtureAuthoredSocket(controller, false), nil
	}
	require.NoError(t, runSavings(cmd, nil))
	require.Zero(t, ledger.Pending())
	totals, _, _, err := records.SavingsTotals()
	require.NoError(t, err)
	require.Empty(t, totals)
}

func TestAuthoredReportAliasRetargetKeepsCapturedOwnerRoot(t *testing.T) {
	container := t.TempDir()
	first := filepath.Join(container, "first")
	second := filepath.Join(container, "second")
	require.NoError(t, os.Mkdir(first, 0o700))
	require.NoError(t, os.Mkdir(second, 0o700))
	seedAuthoredReportRoot(t, first)
	seedAuthoredReportRoot(t, second)
	alias := filepath.Join(container, "alias")
	if err := os.Symlink(first, alias); err != nil {
		t.Skipf("symlink fixture unavailable: %v", err)
	}
	owner := persistence.NewAuthoredService(alias)
	t.Cleanup(func() { require.NoError(t, owner.Close()) })
	records := owner.Sidecar(persistence.DefaultSidecarPath(alias))
	require.NoError(t, records.AddCLIEvent(time.Unix(100, 0), "s", "first-root"))
	paths, err := owner.AuthoredPaths()
	require.NoError(t, err)
	require.Equal(t, first, paths.DataDir)
	require.NoError(t, os.Remove(alias))
	require.NoError(t, os.Symlink(second, alias))
	controller := &realController{authored: owner}
	rawParams, err := json.Marshal(receiptReportParams{SessionID: "s"})
	require.NoError(t, err)
	response, err := controller.AuthoredReport(t.Context(), daemon.AuthoredReportParams{Root: paths.Root, Report: "receipt", Params: rawParams})
	require.NoError(t, err)
	var report receiptLedgerReport
	require.NoError(t, json.Unmarshal(response.Data, &report))
	require.Equal(t, []string{"first-root"}, report.Verbs)
	other, err := persistence.ResolveAuthoredPaths(alias)
	require.NoError(t, err)
	_, err = controller.AuthoredReport(t.Context(), daemon.AuthoredReportParams{Root: other.Root, Report: "receipt", Params: rawParams})
	require.ErrorContains(t, err, "does not match selected")
}

func TestAuthoredReportGainNoHistoryDoesNotQueryRecords(t *testing.T) {
	report, err := readGainReport(nil, gainReportParams{SkipHistory: true}, persistence.AccountingQueueStatus{Pending: 5})
	require.NoError(t, err)
	require.Equal(t, 5, report.PendingDrops)
	require.Equal(t, savings.Totals{}, report.Totals)
}

func TestAuthoredReportNativeLockIOErrorNeverSelectsSocket(t *testing.T) {
	base := t.TempDir()
	seedAuthoredReportRoot(t, base)
	paths, err := persistence.ResolveAuthoredPaths(base)
	require.NoError(t, err)
	lockPath := filepath.Join(paths.DB, "LOCK")
	require.NoError(t, os.Remove(lockPath))
	require.NoError(t, os.Mkdir(lockPath, 0o700))
	dialed := 0
	installAuthoredSocket(t, func(context.Context) (authoredControlClient, error) { dialed++; return nil, errors.New("not an owner") })
	_, err = runAuthoredReport(t.Context(), base, false, "receipt", receiptReportParams{})
	require.Error(t, err)
	require.Zero(t, dialed)
}

// The real report envelope reads committed records through the owner. It does
// not flush the fixture writer's live buffer or create a second native owner.
type authoredHistoryWriter struct {
	*savings.Store
	records *persistence.AuthoredSidecar
}

func openAuthoredHistoryWriter(t *testing.T, base string) (*authoredHistoryWriter, error) {
	t.Helper()
	owner := persistence.NewAuthoredService(base)
	records := owner.Sidecar(persistence.DefaultSidecarPath(base))
	if err := owner.EnsureAvailable(); err != nil {
		_ = owner.Close()
		return nil, err
	}
	store := savings.NewWithRecords(records)
	t.Cleanup(func() { require.NoError(t, store.Close()); require.NoError(t, owner.Close()) })
	controller := &realController{authored: owner}
	installAuthoredSocket(t, func(context.Context) (authoredControlClient, error) {
		return fixtureAuthoredSocket(controller, false), nil
	})
	return &authoredHistoryWriter{Store: store, records: records}, nil
}
