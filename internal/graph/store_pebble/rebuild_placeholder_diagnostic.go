package store_pebble

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"time"
)

// Disposable measurement of the complete scratch interval before Apply or
// Close. Byte framing includes every key and value, in native iterator order.
// Stats.SpillBytes describes flushed physical bytes, not the logical digest.
type RebuildPlaceholderDiagnostic struct {
	SHA256    string                  `json:"sha256"`
	Rows      uint64                  `json:"rows"`
	SiteRows  uint64                  `json:"site_rows"`
	MoveRows  uint64                  `json:"move_rows"`
	LinkRows  uint64                  `json:"link_rows"`
	Stats     RebuildPlaceholderStats `json:"stats"`
	ElapsedNS int64                   `json:"elapsed_ns"`
}

func (p *RebuildPlaceholderSources) DiagnosticPlaceholder(ctx context.Context) (RebuildPlaceholderDiagnostic, error) {
	started := time.Now()
	d := RebuildPlaceholderDiagnostic{Stats: p.stats}
	h := sha256.New()
	var size [8]byte
	err := pendingVisit(ctx, p.build.pending, placeholderPrefix, func(r row) error {
		if len(r.key) <= len(placeholderPrefix) {
			return invalid("placeholder diagnostic key")
		}
		switch r.key[len(placeholderPrefix)] {
		case placeholderSites[len(placeholderPrefix)]:
			d.SiteRows++
		case placeholderMoves[len(placeholderPrefix)]:
			d.MoveRows++
		case placeholderLinks[len(placeholderPrefix)]:
			d.LinkRows++
		default:
			return invalid("placeholder diagnostic column")
		}
		d.Rows++
		for _, field := range [][]byte{r.key, r.value} {
			binary.BigEndian.PutUint64(size[:], uint64(len(field)))
			h.Write(size[:])
			h.Write(field)
		}
		return nil
	})
	if err != nil {
		return RebuildPlaceholderDiagnostic{}, placeholderError(err)
	}
	d.SHA256 = fmt.Sprintf("%x", h.Sum(nil))
	d.ElapsedNS = time.Since(started).Nanoseconds()
	return d, nil
}
