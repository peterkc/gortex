// W3 disposable exact-lineage evidence. Never copy to the Product branch.
package indexer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
)

const w3FallbackLineageLimit = 64 << 20

func w3WriteFallbackLineage(dir string, rows []rebuildfallbackaudit.PublishedRow) (digest string, err error) {
	f, err := os.OpenFile(filepath.Join(dir, "lineage.ndjson"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	hash := sha256.New()
	out := io.MultiWriter(f, hash)
	remaining := w3FallbackLineageLimit
	for _, row := range rows {
		raw, err := json.Marshal(row)
		if err != nil {
			return "", err
		}
		if len(raw)+1 > remaining {
			return "", errors.New("chooser lineage receipt exceeded its limit")
		}
		remaining -= len(raw) + 1
		if _, err := out.Write(append(raw, '\n')); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// w3FallbackPublishedCounts reports claimed surviving writes. The owner-side
// physical replay still must verify every row before granting count credit.
func w3FallbackPublishedCounts(rows []rebuildfallbackaudit.PublishedRow, report *rebuildfallbackaudit.Report) error {
	counts := make(map[rebuildfallbackaudit.Tier]uint64, len(report.Counts))
	for tier := range report.Counts {
		counts[tier] = 0
	}
	fields := make(map[rebuildfallbackaudit.FieldSite]string)
	for _, row := range rows {
		for _, tier := range row.Links {
			if _, known := counts[tier]; !known || tier == rebuildfallbackaudit.V7 {
				return errors.New("invalid published link tier")
			}
			counts[tier]++
		}
		for _, field := range row.Fields {
			id, typ := field, field.TypeID
			id.TypeID = ""
			if prior, seen := fields[id]; seen && prior != typ {
				return errors.New("published field type disagreement")
			}
			fields[id] = typ
		}
	}
	counts[rebuildfallbackaudit.V7] = uint64(len(fields))
	report.Counts = counts
	return nil
}

// w3WritePublishedWorker serializes the qualified published counts, or refuses
// to create a worker receipt if any claim is invalid.
func w3WritePublishedWorker(audit *w3FallbackRun, lease string, rows []rebuildfallbackaudit.PublishedRow, report rebuildfallbackaudit.Report, capacity rebuildfallbackaudit.ExactCapacity) error {
	chooserEventDiagnostics := report.Counts
	if err := w3FallbackPublishedCounts(rows, &report); err != nil {
		return err
	}
	lineageSHA, err := w3WriteFallbackLineage(audit.dir, rows)
	if err != nil {
		return err
	}
	return w3FallbackWrite(audit.dir, "worker.json", w3FallbackWorkerReceipt{
		Schema: "b2-fallback-exact-worker/2", ToggleSHA256: audit.digest,
		PID: os.Getpid(), Lease: lease, Report: report, LineageSHA256: lineageSHA,
		ChooserEventDiagnostics: chooserEventDiagnostics, ExactCapacity: capacity,
	})
}

// A refused observer must never enter the normal lineage/receipt writer.
func w3FinishFallbackWorker(audit *w3FallbackRun, lease string, observer *rebuildfallbackaudit.Observer, stderr io.Writer) error {
	rows, diagnostic := observer.InspectExactRows()
	report := observer.Stop()
	outcome := "qualified"
	if diagnostic.Reason != "" {
		outcome = "refused"
	}
	// The line describes the observer outcome, even when a receipt cannot
	// be written. The tier map has only string keys and integer values.
	peaks, _ := json.Marshal(diagnostic.TierHighWaterBytes)
	_, printErr := fmt.Fprintf(stderr, "W3 fallback exact capacity: outcome=%s pid=%d toggle_sha256=%s high_water_bytes=%d budget_bytes=%d tier_high_water_bytes=%s shared_high_water_bytes=%d\n",
		outcome, os.Getpid(), audit.digest, diagnostic.HighWaterBytes, diagnostic.BudgetBytes, peaks, diagnostic.SharedHighWaterBytes)
	if diagnostic.Reason == "" {
		if err := w3WritePublishedWorker(audit, lease, rows, report, diagnostic.ExactCapacity); err != nil {
			return err
		}
		return printErr
	}
	receipt := struct {
		Schema       string `json:"schema"`
		ToggleSHA256 string `json:"toggle_sha256"`
		PID          int    `json:"pid"`
		rebuildfallbackaudit.ExactDiagnostic
	}{"b2-fallback-exact-refusal/1", audit.digest, os.Getpid(), diagnostic}
	status := "exact fallback refused"
	if err := w3FallbackWrite(audit.dir, "refusal.json", receipt); err != nil {
		// Filesystem errors may include paths; expose only the bounded diagnostic.
		status = "exact fallback refusal write failed"
	}
	return fmt.Errorf("%s: reason=%s tier=%s pid=%d toggle_sha256=%s high_water_bytes=%d budget_bytes=%d", status, diagnostic.Reason, diagnostic.Tier, receipt.PID, receipt.ToggleSHA256, diagnostic.HighWaterBytes, diagnostic.BudgetBytes)
}
