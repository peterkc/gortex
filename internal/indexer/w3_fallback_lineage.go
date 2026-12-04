// W3 disposable exact-lineage evidence. Never copy to the Product branch.
package indexer

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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
		if len(row.Fields) != 0 {
			counts[rebuildfallbackaudit.V7]++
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
	report.Counts = counts
	return nil
}

// w3WritePublishedWorker serializes the qualified published counts, or refuses
// to create a worker receipt if any claim is invalid.
func w3WritePublishedWorker(audit *w3FallbackRun, lease string, rows []rebuildfallbackaudit.PublishedRow, report rebuildfallbackaudit.Report) error {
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
		ChooserEventDiagnostics: chooserEventDiagnostics,
	})
}
