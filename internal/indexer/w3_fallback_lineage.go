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

// 128 MiB for writer and pilot reader. Mini-shaped extrapolation 52.7–65.0 MiB, not measured.
const w3FallbackLineageLimit int64 = 128 << 20

var errW3FallbackLineageLimit = errors.New("chooser lineage receipt exceeded its limit")

func w3EncodeFallbackLineage(out io.Writer, rows []rebuildfallbackaudit.PublishedRow, limit int64) (int64, error) {
	var size int64
	for _, row := range rows {
		raw, err := json.Marshal(row)
		if err != nil {
			return 0, err
		}
		size += int64(len(raw)) + 1
		if size <= limit {
			if _, err := out.Write(append(raw, '\n')); err != nil {
				return 0, err
			}
		}
	}
	if size > limit {
		return size, errW3FallbackLineageLimit
	}
	return size, nil
}

func w3WriteFallbackLineage(dir string, rows []rebuildfallbackaudit.PublishedRow, limit int64) (digest string, size int64, err error) {
	path := filepath.Join(dir, "lineage.ndjson")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", 0, err
	}
	hash := sha256.New()
	size, err = w3EncodeFallbackLineage(io.MultiWriter(f, hash), rows, limit)
	closeErr := f.Close()
	if err == errW3FallbackLineageLimit {
		// Only remove the prefix created by this attempt. Never create a normal
		// worker receipt or leave a partial lineage beside a valid refusal.
		if cleanupErr := errors.Join(closeErr, os.Remove(path)); cleanupErr != nil {
			return "", 0, cleanupErr
		}
		return "", size, err
	}
	if err := errors.Join(err, closeErr); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hash.Sum(nil)), size, nil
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
	_, err := w3WritePublishedWorkerWithLimit(audit, lease, rows, report, capacity, w3FallbackLineageLimit)
	return err
}

func w3WritePublishedWorkerWithLimit(audit *w3FallbackRun, lease string, rows []rebuildfallbackaudit.PublishedRow, report rebuildfallbackaudit.Report, capacity rebuildfallbackaudit.ExactCapacity, limit int64) (int64, error) {
	chooserEventDiagnostics := report.Counts
	if err := w3FallbackPublishedCounts(rows, &report); err != nil {
		return 0, err
	}
	lineageSHA, size, err := w3WriteFallbackLineage(audit.dir, rows, limit)
	if err != nil {
		return size, err
	}
	return size, w3FallbackWrite(audit.dir, "worker.json", w3FallbackWorkerReceipt{
		Schema: "b2-fallback-exact-worker/4", ToggleSHA256: audit.digest,
		PID: os.Getpid(), Lease: lease, Report: report, LineageSHA256: lineageSHA,
		ChooserEventDiagnostics: chooserEventDiagnostics, ExactCapacity: capacity,
		LineageEncodedBytes: size, LineageLimitBytes: limit,
	})
}

func w3FinishFallbackWorker(audit *w3FallbackRun, lease string, observer *rebuildfallbackaudit.Observer, stderr io.Writer) error {
	return w3FinishFallbackWorkerWithLimit(audit, lease, observer, stderr, w3FallbackLineageLimit)
}

func w3FinishFallbackWorkerWithLimit(audit *w3FallbackRun, lease string, observer *rebuildfallbackaudit.Observer, stderr io.Writer, limit int64) error {
	rows, diagnostic := observer.InspectExactRows()
	report := observer.Stop()
	var encoded *int64
	var writeErr error
	if diagnostic.Reason == "" {
		size, err := w3WritePublishedWorkerWithLimit(audit, lease, rows, report, diagnostic.ExactCapacity, limit)
		writeErr = err
		if err == nil || err == errW3FallbackLineageLimit {
			encoded = &size
		}
		if err == errW3FallbackLineageLimit {
			diagnostic.Reason, diagnostic.Site = "serializer_limit", "lineage_limit"
			diagnostic.Writer, diagnostic.Tier = rebuildfallbackaudit.WriterLineageEncoder, "observer"
			diagnostic.Tiers = []rebuildfallbackaudit.Tier{}
			diagnostic.ElapsedNS = observer.ElapsedNS()
		}
	}
	outcome := "qualified"
	if diagnostic.Reason != "" {
		outcome = "refused"
	} else if writeErr != nil {
		outcome = "write_error"
	}
	peaks, _ := json.Marshal(diagnostic.TierHighWaterBytes)
	writers, _ := json.Marshal(diagnostic.ExactCapacity.CheckedWritesByWriter)
	evaluated, _ := json.Marshal(diagnostic.EvaluatedWritesByWriter)
	afterLatch, _ := json.Marshal(diagnostic.AfterLatchWritesByWriter)
	reasserted, _ := json.Marshal(diagnostic.V2ReassertedByWriter)
	encodedText, _ := json.Marshal(encoded)
	_, printErr := fmt.Fprintf(stderr, "W3 fallback exact capacity: outcome=%s pid=%d toggle_sha256=%s high_water_bytes=%d budget_bytes=%d tier_high_water_bytes=%s shared_high_water_bytes=%d lineage_encoded_bytes=%s lineage_limit_bytes=%d checked_writes_by_writer=%s evaluated_writes_by_writer=%s after_latch_writes_by_writer=%s v2_reasserted_by_writer=%s\n",
		outcome, os.Getpid(), audit.digest, diagnostic.HighWaterBytes, diagnostic.BudgetBytes, peaks, diagnostic.SharedHighWaterBytes, encodedText, limit, writers, evaluated, afterLatch, reasserted)
	if diagnostic.Reason == "" {
		return errors.Join(writeErr, printErr)
	}
	receipt := struct {
		Schema              string `json:"schema"`
		ToggleSHA256        string `json:"toggle_sha256"`
		PID                 int    `json:"pid"`
		LineageEncodedBytes *int64 `json:"lineage_encoded_bytes"`
		LineageLimitBytes   int64  `json:"lineage_limit_bytes"`
		rebuildfallbackaudit.ExactDiagnostic
	}{"b2-fallback-exact-refusal/3", audit.digest, os.Getpid(), encoded, limit, diagnostic}
	status := "exact fallback refused"
	if err := w3FallbackWrite(audit.dir, "refusal.json", receipt); err != nil {
		// Do not leak the lease, key or filesystem path on this channel.
		status = "exact fallback refusal write failed"
	}
	return fmt.Errorf("%s: reason=%s site=%s writer=%s tier=%s elapsed_ns=%d pid=%d toggle_sha256=%s lineage_encoded_bytes=%s lineage_limit_bytes=%d", status, diagnostic.Reason, diagnostic.Site, diagnostic.Writer, diagnostic.Tier, diagnostic.ElapsedNS, receipt.PID, receipt.ToggleSHA256, encodedText, limit)
}
