package resolver

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/gob"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// Each pass owns private sorted runs. Work and carried flags have separate key
// spaces so a record-only drain never reads or decodes full edge payloads.
func newDeferredLSPSpool() (*deferredLSPSpool, error) {
	path, err := os.MkdirTemp("", "gortex-resolve-lsp-")
	if err != nil {
		return nil, err
	}
	spool, err := openDeferredLSPSpool(path)
	if err != nil {
		_ = os.RemoveAll(path)
	}
	return spool, err
}
func (s *deferredLSPSpool) context() context.Context {
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}
func (s *deferredLSPSpool) close() {
	if s == nil {
		return
	}
	s.closed = true
	_ = os.RemoveAll(s.path)
}
func (s *deferredLSPSpool) count() int {
	if s == nil || s.closed {
		return 0
	}
	return s.total
}

func encodeLSPPayload(wire persistedEdgeSpoolSnapshot) ([]byte, error) {
	var out bytes.Buffer
	err := gob.NewEncoder(&out).Encode(wire)
	return out.Bytes(), err
}
func decodeLSPRecord(row *lspRun) (lspSpoolRecord, error) {
	key, err := parseLSPDiskKey(row.key[1:])
	if err != nil {
		return lspSpoolRecord{}, err
	}
	payload, err := row.bytes()
	if err != nil {
		return lspSpoolRecord{}, err
	}
	var wire persistedEdgeSpoolSnapshot
	if err := gob.NewDecoder(bytes.NewReader(payload)).Decode(&wire); err != nil {
		return lspSpoolRecord{}, fmt.Errorf("decode LSP spool record: %w", err)
	}
	if wire.FilePath != key.filePath || wire.Line != key.line || wire.From != key.from || wire.Kind != key.kind {
		return lspSpoolRecord{}, fmt.Errorf("LSP spool payload identity mismatch")
	}
	return lspSpoolRecord{key: key, currentTo: wire.To, payload: wire.snapshot()}, nil
}
func lspProbeRanges(keys []string) []lspRunRange {
	keys = append([]string(nil), keys...)
	sort.Strings(keys)
	ranges := make([]lspRunRange, 0, len(keys))
	for i, key := range keys {
		if i == 0 || key != keys[i-1] {
			ranges = append(ranges, lspRunRange{key, key + "\x00"})
		}
	}
	return ranges
}
func (s *deferredLSPSpool) append(edges []deferredLSPEdge) error {
	if s == nil || len(edges) == 0 {
		return nil
	}
	byKey := map[string]deferredLSPEdge{}
	var keys []string
	for _, edge := range edges {
		if edge.edge != nil {
			key := "w" + lspDiskKey(deferredLSPWorkKeyFor(edge))
			byKey[key] = edge
			keys = append(keys, key)
		}
	}
	runs, err := s.readers(s.context())
	if err != nil {
		return err
	}
	defer runs.close()
	total := s.total + len(byKey)
	if err := runs.join(s.context(), lspProbeRanges(keys), func(_ int, row *lspRun) (bool, error) {
		if row.end > row.payload {
			total--
		}
		return false, nil
	}); err != nil {
		return err
	}
	runs.close()
	runs = nil
	rows := make([]lspRunRecord, 0, 2*len(byKey))
	for key, edge := range byKey {
		payload, err := encodeLSPPayload(spoolSnapshotPersistedEdge(edge.edge))
		if err != nil {
			return err
		}
		carried := byte(0)
		if edge.carried {
			carried = 1
		}
		rows = append(rows, lspRunRecord{key, payload}, lspRunRecord{"c" + key[1:], []byte{carried}})
	}
	return s.appendRun(s.context(), rows, total)
}
func (s *deferredLSPSpool) hasForScope(scope map[string]struct{}) bool {
	if s == nil {
		return false
	}
	if len(scope) == 0 {
		return s.count() > 0
	}
	runs, err := s.readers(s.context())
	if err != nil {
		return false
	}
	defer runs.close()
	found := false
	// Preserve the earlier best-effort policy: read errors report no scoped work.
	_ = runs.walk(s.context(), "w", "x", func(row *lspRun) (bool, error) {
		if row.end == row.payload {
			return false, nil
		}
		record, err := decodeLSPRecord(row)
		if err != nil {
			return false, err
		}
		edge := &graph.Edge{From: record.key.from, To: record.currentTo, Kind: record.key.kind, FilePath: record.key.filePath, Line: record.key.line}
		found = edgeInResolveScope(edge, scope)
		return found, nil
	})
	return found
}

func (it *deferredLSPSpoolIter) next(limit int) ([]lspSpoolRecord, bool, error) {
	if it.done || it.spool == nil {
		return nil, true, nil
	}
	if limit <= 0 {
		limit = resolvePendingPageRows
	}
	for {
		lower, upper := it.bounds()
		runs, err := it.spool.readers(it.spool.context())
		if err != nil {
			return nil, false, err
		}
		records := make([]lspSpoolRecord, 0, limit)
		err = runs.walk(it.spool.context(), lower, upper, func(row *lspRun) (bool, error) {
			if row.end == row.payload {
				return false, nil
			}
			record, err := decodeLSPRecord(row)
			if err != nil {
				return false, err
			}
			records = append(records, record)
			return len(records) == limit, nil
		})
		if err == nil {
			err = it.spool.readCarried(runs, records)
		}
		runs.close()
		if err != nil {
			return nil, false, err
		}
		if len(records) > 0 {
			last := records[len(records)-1].key
			it.after = &last
			return records, false, nil
		}
		if it.start != nil && !it.wrapped {
			it.wrapped = true
			it.after = nil
			continue
		}
		it.done = true
		return nil, true, nil
	}
}
func (it *deferredLSPSpoolIter) bounds() (lower, upper string) {
	lower, upper = "w", "x"
	if it.after != nil {
		lower = "w" + lspDiskKey(*it.after) + "\x00"
	} else if it.start != nil && !it.wrapped {
		lower = "w" + lspDiskKey(*it.start)
	}
	if it.start != nil && it.wrapped {
		upper = "w" + lspDiskKey(*it.start)
	}
	return lower, upper
}
func (s *deferredLSPSpool) readCarried(runs lspRunReaders, records []lspSpoolRecord) error {
	ranges := make([]lspRunRange, len(records))
	for i, record := range records {
		key := "c" + lspDiskKey(record.key)
		ranges[i] = lspRunRange{key, key + "\x00"}
	}
	seen := make([]bool, len(records))
	err := runs.join(s.context(), ranges, func(i int, row *lspRun) (bool, error) {
		payload, err := row.bytes()
		if err != nil {
			return false, err
		}
		if len(payload) != 1 || payload[0] > 1 {
			return false, fmt.Errorf("invalid LSP carried flag")
		}
		seen[i] = true
		records[i].carried = payload[0] == 1
		return false, nil
	})
	if err != nil {
		return err
	}
	for _, found := range seen {
		if !found {
			return fmt.Errorf("LSP spool carried flag missing")
		}
	}
	return nil
}

func lspKeyBounds(after, before *deferredLSPWorkKey) (lower, upper string) {
	lower, upper = "w", "x"
	if after != nil {
		lower = "w" + lspDiskKey(*after) + "\x00"
	}
	if before != nil {
		upper = "w" + lspDiskKey(*before)
	}
	return lower, upper
}
func (s *deferredLSPSpool) keysPage(after, before *deferredLSPWorkKey, limit int) ([]deferredLSPWorkKey, bool, error) {
	if limit <= 0 {
		limit = resolvePendingPageRows
	}
	lower, upper := lspKeyBounds(after, before)
	runs, err := s.readers(s.context())
	if err != nil {
		return nil, false, err
	}
	defer runs.close()
	keys := make([]deferredLSPWorkKey, 0, limit)
	err = runs.walk(s.context(), lower, upper, func(row *lspRun) (bool, error) {
		if row.end == row.payload {
			return false, nil
		}
		key, err := parseLSPDiskKey(row.key[1:])
		if err != nil {
			return false, err
		}
		keys = append(keys, key)
		return len(keys) == limit, nil
	})
	if err != nil {
		return nil, false, err
	}
	return keys, len(keys) < limit, nil
}

// range flags stream as one sorted run, without materializing the corpus.
func (s *deferredLSPSpool) markCarriedRange(after, before *deferredLSPWorkKey) error {
	lower, upper := lspKeyBounds(after, before)
	return s.streamUpdates(func(runs lspRunReaders, put func(lspRunRecord) error) error {
		return runs.walk(s.context(), lower, upper, func(row *lspRun) (bool, error) {
			if row.end == row.payload {
				return false, nil
			}
			return false, put(lspRunRecord{"c" + row.key[1:], []byte{1}})
		})
	})
}

// A streaming update has at most one output for each selected work record.
func (s *deferredLSPSpool) streamUpdates(emit func(lspRunReaders, func(lspRunRecord) error) error) error {
	runs, err := s.readers(s.context())
	if err != nil {
		return err
	}
	defer runs.close()
	capacity := int64(0)
	for _, run := range runs {
		capacity += run.count
	}
	count := 0
	name, err := writeLSPRun(s.path, capacity, func(put func(io.Reader, int64, int64) error) error {
		return emit(runs, func(record lspRunRecord) error {
			if err := s.context().Err(); err != nil {
				return err
			}
			var header [4]byte
			binary.BigEndian.PutUint32(header[:], uint32(len(record.key)))
			reader := io.MultiReader(bytes.NewReader(header[:]), strings.NewReader(record.key), bytes.NewReader(record.payload))
			if err := put(reader, int64(4+len(record.key)+len(record.payload)), int64(4+len(record.key))); err != nil {
				return err
			}
			count++
			return nil
		})
	})
	if err != nil {
		return err
	}
	runs.close()
	runs = nil
	if count == 0 {
		_ = os.Remove(filepath.Join(s.path, name))
		return nil
	}
	return s.publishRun(s.context(), name, s.total)
}

// Refresh matches the original site and abandoned target, then replaces every
// payload column. Target identity and the separate carried flag do not change.
func (s *deferredLSPSpool) refreshRevertedEdges(reverts []lspSpoolRevert) error {
	if s == nil || len(reverts) == 0 {
		return nil
	}
	bySite := map[string][]lspSpoolRevert{}
	var sites []string
	for _, revert := range reverts {
		if revert.edge != nil {
			site := "w" + lspSiteKey(deferredLSPWorkKeyForEdge(revert.edge))
			if _, found := bySite[site]; !found {
				sites = append(sites, site)
			}
			bySite[site] = append(bySite[site], revert)
		}
	}
	sort.Strings(sites)
	ranges := make([]lspRunRange, len(sites))
	for i, site := range sites {
		ranges[i] = lspRunRange{site, site[:len(site)-1] + "\x01"}
	}
	return s.streamUpdates(func(runs lspRunReaders, put func(lspRunRecord) error) error {
		return runs.join(s.context(), ranges, func(i int, row *lspRun) (bool, error) {
			if row.end == row.payload {
				return false, nil
			}
			record, err := decodeLSPRecord(row)
			if err != nil {
				return false, err
			}
			var wire persistedEdgeSpoolSnapshot
			changed := false
			for _, revert := range bySite[sites[i]] {
				if record.currentTo == revert.oldBoundTo {
					wire = spoolSnapshotPersistedEdge(revert.edge)
					record.currentTo = wire.To
					changed = true
				}
			}
			if !changed {
				return false, nil
			}
			payload, err := encodeLSPPayload(wire)
			if err != nil {
				return false, err
			}
			return false, put(lspRunRecord{row.key, payload})
		})
	})
}
func (s *deferredLSPSpool) deleteKeys(keys []deferredLSPWorkKey) error {
	return s.mutateKeys(keys, nil)
}
func (s *deferredLSPSpool) markCarried(keys []deferredLSPWorkKey) error {
	return s.mutateKeys(keys, []byte{1})
}
func (s *deferredLSPSpool) mutateKeys(keys []deferredLSPWorkKey, carried []byte) error {
	if len(keys) == 0 {
		return nil
	}
	var encoded []string
	for _, key := range keys {
		encoded = append(encoded, "w"+lspDiskKey(key))
	}
	runs, err := s.readers(s.context())
	if err != nil {
		return err
	}
	defer runs.close()
	var rows []lspRunRecord
	total := s.total
	err = runs.join(s.context(), lspProbeRanges(encoded), func(_ int, row *lspRun) (bool, error) {
		if row.end == row.payload {
			return false, nil
		}
		if len(carried) > 0 {
			rows = append(rows, lspRunRecord{"c" + row.key[1:], carried})
		} else {
			rows = append(rows, lspRunRecord{row.key, nil}, lspRunRecord{"c" + row.key[1:], nil})
			total--
		}
		return false, nil
	})
	if err != nil {
		return err
	}
	runs.close()
	runs = nil
	return s.appendRun(s.context(), rows, total)
}
