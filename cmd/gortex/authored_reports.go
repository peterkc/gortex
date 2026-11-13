package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/zzet/gortex/internal/daemon"
	"github.com/zzet/gortex/internal/persistence"
	"github.com/zzet/gortex/internal/savings"
)

type authoredReportRecords interface {
	savings.CommittedRecords
	CLIEventsBySession(string) ([]persistence.CLIEvent, error)
	CLIEventsSince(time.Time) ([]persistence.CLIEvent, error)
}

type authoredControlClient interface {
	Control(string, any) (daemon.ControlResponse, error)
	Close() error
}

var dialAuthoredReport = func(ctx context.Context) (authoredControlClient, error) {
	deadline, _ := ctx.Deadline()
	return daemon.DialToWithDeadline(daemon.SocketPath(), daemon.Handshake{Mode: daemon.ModeControl, ClientName: "cli"}, deadline)
}

func runAuthoredReport(ctx context.Context, dataDir string, directOnly bool, kind string, params any) (_ json.RawMessage, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	paths, err := persistence.ResolveAuthoredPaths(dataDir)
	if err != nil {
		return nil, err
	}
	direct, err := persistence.OpenAuthoredReport(dataDir)
	if err == nil {
		defer func() { err = errors.Join(err, direct.Close()) }()
		return executeAuthoredReport(direct.Records, direct.Paths.DataDir, kind, raw)
	}
	if !errors.Is(err, persistence.ErrAuthoredOwnerHeld) {
		return nil, err
	}
	if directOnly {
		return nil, fmt.Errorf("selected authored root %s is held; --cache-dir is direct read-only selection: %w", paths.Root, err)
	}
	return matchingAuthoredControl(ctx, paths.Root, daemon.ControlAuthoredReport, kind, raw)
}

func matchingAuthoredControl(ctx context.Context, root, control, kind string, params json.RawMessage) (json.RawMessage, error) {
	client, err := dialAuthoredReport(ctx)
	if err != nil {
		return nil, fmt.Errorf("authored root %s requires its matching daemon; start it with `gortex daemon start --detach`: %w", root, err)
	}
	defer client.Close()
	response, err := client.Control(control, daemon.AuthoredReportParams{Root: root, Report: kind, Params: params})
	if err != nil {
		return nil, err
	}
	if !response.OK {
		return nil, fmt.Errorf("authored report [%s]: %s", response.ErrorCode, response.ErrorMsg)
	}
	var result daemon.AuthoredReportResult
	if err := json.Unmarshal(response.Result, &result); err != nil {
		return nil, err
	}
	if result.Root != root {
		return nil, fmt.Errorf("authored socket returned root %q, selected %q", result.Root, root)
	}
	return result.Data, nil
}

func (c *realController) authoredPathsForRequest(root string) (persistence.AuthoredPaths, error) {
	if c.authored == nil {
		return persistence.AuthoredPaths{}, fmt.Errorf("daemon authored service is unavailable")
	}
	paths, err := c.authored.AuthoredPaths()
	if err != nil {
		return persistence.AuthoredPaths{}, err
	}
	if root != paths.Root {
		return persistence.AuthoredPaths{}, fmt.Errorf("daemon authored root %q does not match selected %q", paths.Root, root)
	}
	if err := c.authored.EnsureAvailable(); err != nil {
		return persistence.AuthoredPaths{}, err
	}
	paths, err = c.authored.AuthoredPaths()
	if err != nil {
		return persistence.AuthoredPaths{}, err
	}
	if paths.Root != root {
		return persistence.AuthoredPaths{}, fmt.Errorf("authored ownership changed from selected %q to %q", root, paths.Root)
	}
	return paths, nil
}

func (c *realController) AuthoredReport(ctx context.Context, request daemon.AuthoredReportParams) (daemon.AuthoredReportResult, error) {
	if err := ctx.Err(); err != nil {
		return daemon.AuthoredReportResult{}, err
	}
	paths, err := c.authoredPathsForRequest(request.Root)
	if err != nil {
		return daemon.AuthoredReportResult{}, err
	}
	records := c.authored.Sidecar(persistence.DefaultSidecarPath(paths.DataDir))
	data, err := executeAuthoredReport(records, paths.DataDir, request.Report, request.Params)
	return daemon.AuthoredReportResult{Root: request.Root, Data: data}, err
}

func (c *realController) ResetAuthoredSavings(ctx context.Context, root string) (daemon.AuthoredReportResult, error) {
	if err := ctx.Err(); err != nil {
		return daemon.AuthoredReportResult{}, err
	}
	if _, err := c.authoredPathsForRequest(root); err != nil {
		return daemon.AuthoredReportResult{}, err
	}
	if c.resetSavings == nil {
		return daemon.AuthoredReportResult{}, fmt.Errorf("daemon savings reset is unavailable")
	}
	if err := c.resetSavings(); err != nil {
		return daemon.AuthoredReportResult{}, err
	}
	return daemon.AuthoredReportResult{Root: root, Data: json.RawMessage(`{}`)}, nil
}

// Report dispatch and the four functions below contain no transport logic.
// Both routes call this same code over committed record queries only.
func executeAuthoredReport(records authoredReportRecords, dataDir, kind string, raw json.RawMessage) (json.RawMessage, error) {
	queue, err := persistence.ReadAccountingQueueStatus(dataDir)
	if err != nil {
		return nil, err
	}
	var result any
	switch kind {
	case "receipt":
		var params receiptReportParams
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, err
		}
		result, err = readReceiptReport(records, params, queue)
	case "savings":
		var params savingsReportParams
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, err
		}
		result, err = readSavingsReport(records, params, queue)
	case "gain":
		var params gainReportParams
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, err
		}
		result, err = readGainReport(records, params, queue)
	case "doctor":
		var params doctorReportParams
		if err := json.Unmarshal(raw, &params); err != nil {
			return nil, err
		}
		result, err = readDoctorReport(records, params, queue)
	default:
		return nil, fmt.Errorf("unknown authored report %q", kind)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

type receiptReportParams struct {
	SessionID string
	Since     time.Time
}
type receiptLedgerReport struct {
	Verbs        []string `json:"verbs"`
	PendingDrops int      `json:"pending_drops"`
}

func readReceiptReport(records authoredReportRecords, params receiptReportParams, queue persistence.AccountingQueueStatus) (receiptLedgerReport, error) {
	var events []persistence.CLIEvent
	var err error
	if params.SessionID != "" {
		events, err = records.CLIEventsBySession(params.SessionID)
	} else {
		events, err = records.CLIEventsSince(params.Since)
	}
	if err != nil {
		return receiptLedgerReport{}, err
	}
	return receiptLedgerReport{Verbs: distinctVerbs(events), PendingDrops: queue.Pending}, nil
}

type savingsReportParams struct{ Since time.Time }
type savingsLedgerReport struct {
	Snapshot     savings.File        `json:"snapshot"`
	Events       []savings.Event     `json:"events"`
	Tools        []savings.ToolTotal `json:"tools"`
	Models       []savings.DimTotal  `json:"models"`
	Clients      []savings.DimTotal  `json:"clients"`
	PendingDrops int                 `json:"pending_drops"`
}

func readSavingsReport(records authoredReportRecords, params savingsReportParams, queue persistence.AccountingQueueStatus) (savingsLedgerReport, error) {
	reader := savings.CommittedReader{Records: records}
	var out savingsLedgerReport
	var err error
	out.Snapshot, err = reader.Snapshot()
	if err != nil {
		return out, err
	}
	out.Events, err = reader.EventsSince(params.Since)
	if err != nil {
		return out, err
	}
	out.Tools, err = reader.ToolTotals(time.Time{})
	if err != nil {
		return out, err
	}
	out.Models, err = reader.ModelTotals(time.Time{})
	if err != nil {
		return out, err
	}
	out.Clients, err = reader.ClientTotals(time.Time{})
	if err != nil {
		return out, err
	}
	out.PendingDrops = queue.Pending
	return out, nil
}

type gainReportParams struct {
	Since       time.Duration
	Now         time.Time
	SkipHistory bool
}
type gainLedgerReport struct {
	Totals       savings.Totals `json:"totals"`
	PendingDrops int            `json:"pending_drops"`
}

func readGainReport(records authoredReportRecords, params gainReportParams, queue persistence.AccountingQueueStatus) (gainLedgerReport, error) {
	if params.SkipHistory {
		return gainLedgerReport{PendingDrops: queue.Pending}, nil
	}
	reader := savings.CommittedReader{Records: records}
	var totals savings.Totals
	if params.Since <= 0 {
		snapshot, err := reader.Snapshot()
		if err != nil {
			return gainLedgerReport{}, err
		}
		totals = snapshot.Totals
	} else {
		events, err := reader.EventsSince(params.Now.Add(-params.Since))
		if err != nil {
			return gainLedgerReport{}, err
		}
		totals, _ = savings.AggregateByTool(events)
	}
	return gainLedgerReport{Totals: totals, PendingDrops: queue.Pending}, nil
}

type doctorReportParams struct{ Since time.Time }
type doctorLedgerReport struct {
	Savings doctorSavings                     `json:"savings"`
	Queue   persistence.AccountingQueueStatus `json:"queue"`
}

func readDoctorReport(records authoredReportRecords, params doctorReportParams, queue persistence.AccountingQueueStatus) (doctorLedgerReport, error) {
	out := doctorSavings{Available: true}
	reader := savings.CommittedReader{Records: records}
	events, err := reader.EventsSince(params.Since)
	if err != nil {
		return doctorLedgerReport{}, err
	}
	out.Events = len(events)
	for _, event := range events {
		out.Saved += event.Saved
		out.Returned += event.Returned
		if event.Client == "" {
			out.NoClient++
		}
		if event.Model == "" {
			out.NoModel++
		}
	}
	tools, err := reader.ToolTotals(params.Since)
	if err != nil {
		return doctorLedgerReport{}, err
	}
	for _, item := range tools {
		out.ByTool = append(out.ByTool, doctorDimTotal{Name: item.Tool, Calls: item.CallsCounted, Saved: item.TokensSaved})
	}
	clients, err := reader.ClientTotals(params.Since)
	if err != nil {
		return doctorLedgerReport{}, err
	}
	for _, item := range clients {
		out.ByClient = append(out.ByClient, doctorDimTotal{Name: item.Name, Calls: item.CallsCounted, Saved: item.TokensSaved})
	}
	models, err := reader.ModelTotals(params.Since)
	if err != nil {
		return doctorLedgerReport{}, err
	}
	for _, item := range models {
		out.ByModel = append(out.ByModel, doctorDimTotal{Name: item.Name, Calls: item.CallsCounted, Saved: item.TokensSaved})
	}
	return doctorLedgerReport{Savings: out, Queue: queue}, nil
}
