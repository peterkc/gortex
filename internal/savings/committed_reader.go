package savings

import (
	"fmt"
	"time"

	"github.com/zzet/gortex/internal/persistence"
)

// CommittedRecords is the read-only projection used by authored reports. The
// daemon and temporary direct handles expose the same existing record queries.
type CommittedRecords interface {
	SavingsTotals() (map[string]persistence.SavingsTotalsRow, time.Time, time.Time, error)
	SavingsEventsSince(time.Time) ([]persistence.SavingsEvent, error)
	SavingsToolTotals(time.Time) ([]persistence.SavingsToolRow, error)
	SavingsModelTotals(time.Time) ([]persistence.SavingsDimRow, error)
	SavingsClientTotals(time.Time) ([]persistence.SavingsDimRow, error)
}

// CommittedReader has no buffer or mutation authority. Unlike Store reads, it
// does not flush live observations, so both report routes read committed rows.
type CommittedReader struct{ Records CommittedRecords }

func (r CommittedReader) Snapshot() (File, error) {
	buckets, firstSeen, lastUpdated, err := r.Records.SavingsTotals()
	if err != nil {
		return emptyFile(), fmt.Errorf("savings totals read: %w", err)
	}
	out := emptyFile()
	out.FirstSeen = firstSeen
	out.LastUpdated = lastUpdated
	for bucket, r := range buckets {
		t := &Totals{TokensSaved: r.Saved, TokensReturned: r.Returned, CallsCounted: r.Calls}
		switch {
		case bucket == "":
			out.Totals = *t
		case len(bucket) > 5 && bucket[:5] == "repo:":
			out.PerRepo[bucket[5:]] = t
		case len(bucket) > 5 && bucket[:5] == "lang:":
			out.PerLanguage[bucket[5:]] = t
		}
	}
	return out, nil
}

func (r CommittedReader) ToolTotals(since time.Time) ([]ToolTotal, error) {
	rows, err := r.Records.SavingsToolTotals(since)
	if err != nil {
		return nil, err
	}
	out := make([]ToolTotal, 0, len(rows))
	for _, r := range rows {
		out = append(out, ToolTotal{Tool: r.Tool, Totals: Totals{
			TokensSaved: r.Saved, TokensReturned: r.Returned, CallsCounted: r.Calls,
		}})
	}
	return out, nil
}

func (r CommittedReader) EventsSince(since time.Time) ([]Event, error) {
	rows, err := r.Records.SavingsEventsSince(since)
	if err != nil {
		return nil, err
	}
	out := make([]Event, 0, len(rows))
	for _, r := range rows {
		out = append(out, Event{
			TS: r.TS, SessionID: r.SessionID, Repo: r.Repo, Language: r.Language,
			Tool: r.Tool, Model: r.Model, Client: r.Client, Returned: r.Returned, Saved: r.Saved,
		})
	}
	return out, nil
}

func (r CommittedReader) ModelTotals(since time.Time) ([]DimTotal, error) {
	return dimTotalsFromRows(r.Records.SavingsModelTotals(since))
}
func (r CommittedReader) ClientTotals(since time.Time) ([]DimTotal, error) {
	return dimTotalsFromRows(r.Records.SavingsClientTotals(since))
}
func dimTotalsFromRows(rows []persistence.SavingsDimRow, err error) ([]DimTotal, error) {
	if err != nil {
		return nil, err
	}
	out := make([]DimTotal, 0, len(rows))
	for _, r := range rows {
		out = append(out, DimTotal{Name: r.Name, Totals: Totals{
			TokensSaved: r.Saved, TokensReturned: r.Returned, CallsCounted: r.Calls,
		}})
	}
	return out, nil
}
