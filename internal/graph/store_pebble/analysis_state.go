package store_pebble

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

const analysisPrefix byte = 0x81
const analysisChunkLimit = 5000
const analysisRecordFormat = 1

const (
	analysisBuilding = "building"
	analysisReady    = "ready"
	analysisStale    = "stale"
)

var analysisComponents = [...]graph.AnalysisComponent{
	graph.AnalysisComponentNodes, graph.AnalysisComponentCommunities,
	graph.AnalysisComponentProcesses, graph.AnalysisComponentConcepts,
	graph.AnalysisComponentAdjacency, graph.AnalysisComponentLeiden,
}

// Analysis is a detached derived plane in the owner's primary DB, keyed by
// the exact full-base payload view. It never changes sealed payload bytes.
// Ordinary handles do not opt into whole-store analysis persistence.
type analysisRecord struct {
	Format      int
	Header      graph.AnalysisGenerationHeader
	State       string
	Incarnation string
	NextNode    int64
}

var _ graph.AnalysisGenerationStore = (*store)(nil)

func (s *store) ViewScopedAnalysisStore() graph.Store {
	if s.IsNilGenerationHandle() {
		return nil
	}
	h := *s
	h.borrowed, h.analysisScoped = true, true
	return &h
}
func (s *store) BindAnalysisWriteContext(ctx context.Context) graph.AnalysisGenerationStore {
	if s.IsNilGenerationHandle() {
		return nil
	}
	h := *s
	h.borrowed, h.analysisCtx = true, ctx
	return &h
}
func (s *store) analysisContext() context.Context {
	if s.analysisCtx != nil {
		return s.analysisCtx
	}
	return context.Background()
}
func (s *store) AnalysisMutationRevision() uint64 {
	if s.analysisScoped {
		return s.generation.graphRevision.Load()
	}
	return s.MutationRevision()
}
func (s *store) analysisAdmission(ctx context.Context) error {
	if err := contextError(ctx, "analysis", versionRef{}); err != nil {
		return err
	}
	if !s.analysisScoped {
		return notBuiltFeature("global analysis", "analysis")
	}
	if s.catalog == nil {
		return fail(invalidInput, "analysis", versionRef{}, storage.ErrCatalogInvalidValue)
	}
	if !s.catalog.alive.Load() {
		return fail(staleOwner, "analysis", versionRef{}, pebble.ErrClosed)
	}
	return nil
}
func (s *store) CommitAnalysisSnapshot(revision uint64, install func()) bool {
	if install == nil || s.IsNilGenerationHandle() {
		return false
	}
	s.identity.writeMu.Lock()
	defer s.identity.writeMu.Unlock()
	if s.analysisAdmission(s.analysisContext()) != nil || s.AnalysisMutationRevision() != revision {
		return false
	}
	install() // only in-memory publication; callers must not re-enter mutations
	return true
}
func analysisKey(view, id int64, kind byte, parts ...string) []byte {
	key := append([]byte{analysisPrefix}, localBytes(uint64(view))...)
	key = append(key, localBytes(uint64(id))...)
	if kind != 0 {
		key = append(key, kind)
	}
	for _, part := range parts {
		key = hex.AppendEncode(key, []byte(part))
		key = append(key, '/')
	}
	return key
}
func analysisGet[T any](r baseRows, key []byte) (value T, found bool, err error) {
	raw, err := r.get(key)
	if err != nil || raw == nil {
		return value, false, err
	}
	if string(raw) == "null" {
		return value, false, invalid("null analysis row")
	}
	err = json.Unmarshal(raw, &value)
	return value, err == nil, err
}
func analysisPut(w *baseWrite, key []byte, value any) error { return putSidecar(w, key, value) }
func (s *store) analysisRecord(r baseRows, id int64) (analysisRecord, error) {
	rec, found, err := analysisGet[analysisRecord](r, analysisKey(s.ViewGeneration(), id, 'H'))
	if err != nil {
		return rec, err
	}
	if !found {
		return rec, fmt.Errorf("analysis generation %d does not exist in view %d", id, s.ViewGeneration())
	}
	if rec.Format != analysisRecordFormat || rec.Header.GenerationID != id {
		return rec, invalid("invalid analysis header")
	}
	return rec, nil
}

// analysisBatch requires identity.writeMu. It deliberately bypasses payload
// admission (analysis may cache a sealed view), receipts and payload revisions.
func (s *store) analysisBatch(ctx context.Context, visit func(*baseWrite) error) (err error) {
	if err = s.analysisAdmission(ctx); err != nil {
		return err
	}
	owner := s.catalog.primary
	owner.mu.Lock()
	if owner.closed {
		owner.mu.Unlock()
		return pebble.ErrClosed
	}
	snapshot := owner.db.NewSnapshot()
	owner.readers.Add(1)
	owner.mu.Unlock()
	defer owner.readers.Done()
	defer func() { err = errors.Join(err, snapshot.Close()) }()
	if err = owner.Err(); err != nil {
		return err
	}
	// The snapshot pins the native baseline/lifetime without primary.mu.
	// Under writeMu no writer can move it. The indexed batch reads that same
	// baseline plus its own process/concept upserts.
	s.identity.transactions.Add(1)
	batch := owner.db.NewIndexedBatch()
	defer func() { err = errors.Join(err, batch.Close()) }()
	w := &baseWrite{baseRows: baseRows{batch}, b: batch}
	if err = visit(w); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	return batch.Commit(pebble.Sync)
}
func (s *store) changeAnalysis(revision uint64, id int64, component graph.AnalysisComponent, visit func(*baseWrite, *analysisRecord) error) (accepted bool, err error) {
	ctx := s.analysisContext()
	s.identity.writeMu.Lock()
	defer s.identity.writeMu.Unlock()
	if err = s.analysisAdmission(ctx); err != nil {
		return false, err
	}
	if s.AnalysisMutationRevision() != revision {
		return false, nil
	}
	err = s.analysisBatch(ctx, func(w *baseWrite) error {
		rec, err := s.analysisRecord(w.baseRows, id)
		if err != nil {
			return err
		}
		if rec.State != analysisBuilding || rec.Incarnation != s.catalog.incarnation || rec.Header.GraphRevision != revision {
			return nil
		}
		if component != "" {
			_, sealed, err := analysisGet[int](w.baseRows, analysisKey(s.ViewGeneration(), id, 'S', string(component)))
			if err != nil {
				return err
			}
			if sealed {
				return fmt.Errorf("analysis component %s is already sealed", component)
			}
		}
		if err = visit(w, &rec); err != nil {
			return err
		}
		if err = analysisPut(w, analysisKey(s.ViewGeneration(), id, 'H'), rec); err != nil {
			return err
		}
		accepted = true
		return nil
	})
	return accepted && err == nil, err
}
func (s *store) BeginAnalysisGeneration(revision uint64, header graph.AnalysisGenerationHeader) (id int64, accepted bool, err error) {
	if header.GenerationID != 0 || header.GraphRevision != 0 && header.GraphRevision != revision || header.NodeCount < 0 || header.CommunityCount < 0 || header.ProcessCount < 0 || header.ConceptCount < 0 || !analysisFinite(header.PageRankMax, header.AuthorityMax, header.HubMax, header.Modularity) {
		return 0, false, invalid("invalid analysis generation header")
	}
	ctx := s.analysisContext()
	s.identity.writeMu.Lock()
	defer s.identity.writeMu.Unlock()
	if err = s.analysisAdmission(ctx); err != nil {
		return 0, false, err
	}
	if s.AnalysisMutationRevision() != revision {
		return 0, false, nil
	}
	if header.CreatedAtUnix == 0 {
		header.CreatedAtUnix = time.Now().Unix()
	}
	err = s.analysisBatch(ctx, func(w *baseWrite) error {
		counter := []byte{analysisPrefix, 'M'}
		previous, err := w.local(counter)
		if err != nil {
			return err
		}
		if previous >= math.MaxInt64 {
			return invalid("analysis generation ID exhausted")
		}
		id = int64(previous) + 1
		header.GenerationID, header.GraphRevision = id, revision
		rec := analysisRecord{Format: analysisRecordFormat, Header: header, State: analysisBuilding, Incarnation: s.catalog.incarnation}
		if err = w.b.Set(counter, localBytes(uint64(id)), nil); err != nil {
			return err
		}
		return analysisPut(w, analysisKey(s.ViewGeneration(), id, 'H'), rec)
	})
	if err != nil {
		return 0, false, err
	}
	return id, true, nil
}
func analysisFinite(values ...float64) bool {
	for _, v := range values {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}
func analysisChunk(size int) error {
	if size > analysisChunkLimit {
		return fmt.Errorf("analysis chunk has %d rows, limit %d", size, analysisChunkLimit)
	}
	return nil
}
func analysisUnique(values []string) error {
	if err := analysisChunk(len(values)); err != nil {
		return err
	}
	seen := make(map[string]bool, len(values))
	for _, v := range values {
		if v == "" || seen[v] {
			return invalid("empty or duplicate analysis identity")
		}
		seen[v] = true
	}
	return nil
}
func analysisOrdinal(n int) string { return fmt.Sprintf("%020d", n) }
func analysisKind(c graph.AnalysisComponent) byte {
	switch c {
	case graph.AnalysisComponentNodes:
		return 'N'
	case graph.AnalysisComponentCommunities:
		return 'C'
	case graph.AnalysisComponentProcesses:
		return 'P'
	case graph.AnalysisComponentConcepts:
		return 'T'
	case graph.AnalysisComponentAdjacency:
		return 'a'
	case graph.AnalysisComponentLeiden:
		return 'l'
	default:
		return 0
	}
}
func analysisScan[T any](r baseRows, prefix []byte, visit func(T) (bool, error)) error {
	return r.scan(prefix, func(_, raw []byte) (bool, error) {
		var row T
		if err := json.Unmarshal(raw, &row); err != nil {
			return false, err
		}
		return visit(row)
	})
}

// invalidateAnalysis runs after validation, before payload Commit, under the
// same owner gate. A separate sync can only discard a cache if payload Commit
// later fails; it cannot resurrect stale analysis after a crash.
func (s *store) invalidateAnalysis() (err error) {
	if s.catalog == nil {
		return nil
	}
	owner := s.catalog.primary
	if owner.baseCore != s.baseCore {
		owner.mu.Lock()
		defer owner.mu.Unlock()
	}
	key := analysisKey(s.ViewGeneration(), 0, 'A')
	raw, err := (baseRows{owner.db}).get(key)
	if err != nil || raw == nil {
		return err
	}
	return owner.db.Delete(key, pebble.Sync)
}
func (s *store) AbortAnalysisGeneration(id int64) error {
	if id <= 0 {
		return invalid("invalid analysis generation id")
	}
	s.identity.writeMu.Lock()
	defer s.identity.writeMu.Unlock()
	return s.analysisBatch(s.analysisContext(), func(w *baseWrite) error {
		rec, err := s.analysisRecord(w.baseRows, id)
		if err != nil {
			return err
		}
		if rec.State == analysisReady {
			return invalid("cannot abort ready analysis generation")
		}
		rec.State = analysisStale
		return analysisPut(w, analysisKey(s.ViewGeneration(), id, 'H'), rec)
	})
}
func (s *store) PruneAnalysisGenerations(ctx context.Context, keep, batch int) (removed int64, err error) {
	if keep == 0 {
		keep = 1
	}
	if batch == 0 {
		batch = 1000
	}
	if keep < 1 || batch < 1 || batch > analysisChunkLimit {
		return 0, invalid("invalid analysis prune bounds")
	}
	// Select only this view. Current builders and the active generation remain
	// roots; deletion releases the writer gate after every bounded batch.
	s.identity.writeMu.Lock()
	var ids []int64
	err = s.analysisBatch(ctx, func(w *baseWrite) error {
		active, _, e := analysisGet[int64](w.baseRows, analysisKey(s.ViewGeneration(), 0, 'A'))
		if e != nil {
			return e
		}
		return s.visitAnalysisHeaders(w.baseRows, func(rec analysisRecord) error {
			if rec.Header.GenerationID != active && (rec.State != analysisBuilding || rec.Incarnation != s.catalog.incarnation || rec.Header.GraphRevision != s.AnalysisMutationRevision()) {
				ids = append(ids, rec.Header.GenerationID)
			}
			return nil
		})
	})
	s.identity.writeMu.Unlock()
	if err != nil {
		return 0, err
	}
	// Headers are in ascending numeric key order. Keep the newest fallback rows.
	if len(ids) <= keep {
		return 0, nil
	}
	ids = ids[:len(ids)-keep]
	for _, id := range ids {
		for {
			count := 0
			finished := false
			s.identity.writeMu.Lock()
			err = s.analysisBatch(ctx, func(w *baseWrite) error {
				active, _, e := analysisGet[int64](w.baseRows, analysisKey(s.ViewGeneration(), 0, 'A'))
				if e != nil {
					return e
				}
				if active == id {
					return nil
				}
				rec, e := s.analysisRecord(w.baseRows, id)
				if e != nil {
					return e
				}
				if rec.State == analysisBuilding && rec.Incarnation == s.catalog.incarnation && rec.Header.GraphRevision == s.AnalysisMutationRevision() {
					return nil
				}
				prefix := analysisKey(s.ViewGeneration(), id, 0)
				var keys [][]byte
				if e = w.scan(prefix, func(k, _ []byte) (bool, error) {
					if len(k) < 18 {
						return false, invalid("short analysis row key")
					}
					if k[17] != 'H' {
						keys = append(keys, append([]byte(nil), k...))
					}
					return len(keys) < batch, nil
				}); e != nil {
					return e
				}
				if len(keys) == 0 {
					// Remove the header last so interrupted chunks remain resumable.
					keys = append(keys, analysisKey(s.ViewGeneration(), id, 'H'))
					finished = true
				}
				for _, k := range keys {
					if e = w.b.Delete(k, nil); e != nil {
						return e
					}
				}
				count = len(keys)
				return nil
			})
			s.identity.writeMu.Unlock()
			if err != nil {
				return removed, err
			}
			removed += int64(count)
			if count == 0 {
				break
			}
			if finished {
				break
			}
		}
	}
	return removed, nil
}

// Seek past each generation's entire row range. Prune selection reads one
// header per retained analysis, not every metric/step/index row in the view.
func (s *store) visitAnalysisHeaders(r baseRows, visit func(analysisRecord) error) (err error) {
	prefix := analysisKey(s.ViewGeneration(), 0, 0)[:9]
	it, err := r.r.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: prefixEnd(prefix)})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	for ok := it.First(); ok; {
		key := it.Key()
		if len(key) < 17 {
			return invalid("short analysis generation key")
		}
		value, e := parseLocal(key[9:17])
		if e != nil {
			return e
		}
		id := int64(value)
		if id > 0 {
			rec, e := s.analysisRecord(r, id)
			if e != nil {
				return e
			}
			if e = visit(rec); e != nil {
				return e
			}
		}
		ok = it.SeekGE(prefixEnd(analysisKey(s.ViewGeneration(), id, 0)))
	}
	return it.Error()
}
