package store_pebble

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/cockroachdb/pebble/v2/sstable"
	"github.com/zzet/gortex/internal/graph"
)

type V3TopKey struct {
	Key     string `json:"key"`
	Display string `json:"display"`
	Pairs   uint64 `json:"pairs"`
}
type V3CandidateStats struct {
	Budget                   int64             `json:"budget"`
	LiveReuse                bool              `json:"live_reuse"`
	FileBuildNS              int64             `json:"file_build_ns"`
	ImmutableNS              int64             `json:"immutable_ns"`
	LiveNS                   int64             `json:"live_ns"`
	StageNS                  int64             `json:"stage_ns"`
	VisitNS                  int64             `json:"visit_ns"`
	Cache                    V3CacheStats      `json:"cache"`
	LiveCachePeak            int64             `json:"live_cache_peak"`
	LivePeakReserve          int64             `json:"live_peak_reserve"`
	LiveUnboundedLoads       uint64            `json:"live_unbounded_loads"`
	LiveUnboundedBytes       uint64            `json:"live_unbounded_bytes"`
	LiveUnboundedPeakReserve int64             `json:"live_unbounded_peak_reserve"`
	LiveCacheHits            uint64            `json:"live_cache_hits"`
	LiveChargeHits           uint64            `json:"live_charge_hits"`
	WildcardReorders         uint64            `json:"wildcard_reorders"`
	WildcardRows             uint64            `json:"wildcard_rows"`
	WildcardBytes            uint64            `json:"wildcard_bytes"`
	WildcardNS               int64             `json:"wildcard_ns"`
	PairsByFamily            map[string]uint64 `json:"pairs_by_family"`
	Kinds                    map[string]uint64 `json:"kinds"`
	TopKeys                  []V3TopKey        `json:"top_keys"`
	Misses                   uint64            `json:"misses"`
}

func (s *RebuildLink) V3ReferenceStats() *V3CandidateStats {
	if s.referenceStats == nil {
		return nil
	}
	current := *s.referenceStats
	current.PairsByFamily = maps.Clone(current.PairsByFamily)
	current.Kinds = maps.Clone(current.Kinds)
	current.TopKeys = slices.Clone(current.TopKeys)
	return &current
}

type v3Reader struct {
	mu                    sync.Mutex // context-owned reap can race final telemetry
	summaries             map[string]v3Summary
	buildEpoch            uint64
	buildView             *BuildStore
	table                 *sstable.Reader
	cache                 *v3Cache
	stats                 V3CandidateStats
	liveReuse             bool
	liveBudget, liveBytes int64
	live                  map[string]*v3LiveRun
	charges               map[string]CandidateBatchCharge
}
type v3LiveRow struct {
	key, raw            []byte
	unbounded           bool
	node                *graph.Node
	digest, fingerprint [32]byte
}
type v3LiveRun struct {
	rows    []v3LiveRow
	cached  bool
	noReuse bool
	bytes   int64
}

func (v *v3Reader) resetPage() error {
	for _, run := range v.live {
		for _, r := range run.rows {
			if r.node == nil {
				continue
			}
			fingerprint, err := v3Fingerprint(r.node)
			if err != nil {
				return err
			}
			if fingerprint != r.fingerprint {
				return errors.New("v3 cached live candidate mutated")
			}
		}
	}
	v.live = nil
	v.charges = nil
	v.summaries = nil
	v.liveBytes = 0
	return nil
}
func (v *v3Reader) close() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	err := v.resetPage()
	err = errors.Join(err, v.cache.close(), v.table.Close())
	v.stats.Cache = v.cache.stats
	return err
}
func (s *RebuildLink) V3Stats() *V3CandidateStats {
	if s.v3 == nil {
		return nil
	}
	s.v3.mu.Lock()
	defer s.v3.mu.Unlock()
	current := s.v3.stats
	current.Cache = s.v3.cache.stats
	current.PairsByFamily = maps.Clone(current.PairsByFamily)
	current.Kinds = maps.Clone(current.Kinds)
	current.TopKeys = slices.Clone(current.TopKeys)
	return &current
}
func (s *RebuildLink) V3ResetPage() error {
	if s.v3 == nil {
		return nil
	}
	s.v3.mu.Lock()
	defer s.v3.mu.Unlock()
	return s.v3.resetPage()
}
func V3NodeCharge(n *graph.Node) int64 { return v3NodeCharge(n) }

func (s *RebuildLink) ChargeCandidateRequest(ctx context.Context, view RebuildView, req LinkRequest) (CandidateBatchCharge, error) {
	v := s.v3
	if v == nil {
		return view.ChargeCandidateRequest(ctx, req)
	}
	select {
	case <-s.ctx.Done():
		return CandidateBatchCharge{}, context.Cause(s.ctx)
	case <-ctx.Done():
		return CandidateBatchCharge{}, ctx.Err()
	case s.active <- struct{}{}:
	}
	defer func() { <-s.active }()
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := context.Cause(s.ctx); err != nil {
		return CandidateBatchCharge{}, err
	}
	if !req.valid() || req.Kind == LinkQualName && (!req.AllRepos || len(req.Languages) != 0) {
		return CandidateBatchCharge{Oversize: true}, nil
	}
	if liveCandidateRequest(req) {
		key := v3RequestKey(req)
		if c, ok := v.charges[key]; ok {
			v.stats.LiveChargeHits++
			c.AdmissionReads, c.AdmissionBytes = 0, 0
			return c, nil
		}
		c, err := view.ChargeCandidateRequest(ctx, req)
		if err == nil && v.liveReuse && len(v.charges) < 896 && len(key) < 4096 {
			if v.charges == nil {
				v.charges = map[string]CandidateBatchCharge{}
			}
			v.charges[key] = c
		}
		return c, err
	}
	if view.build == nil {
		return view.ChargeCandidateRequest(ctx, req)
	}
	view.build.mu.Lock()
	changed := v.buildView != view.build || v.buildEpoch != view.build.v3NodeWrites
	mutationErr := view.build.first
	view.build.mu.Unlock()
	if changed || mutationErr != nil {
		return view.ChargeCandidateRequest(ctx, req)
	}
	sum, err := v.requestSummary(ctx, req)
	if err != nil {
		return CandidateBatchCharge{}, err
	}
	if sum.unsized || sum.maxOrder > linkRecordBytes || sum.rows > linkResultRows || sum.orderBytes > linkResultBytes {
		// H98 accumulates a partial charge even when it routes the request to a
		// singleton. Read the original compact index to preserve those exact
		// partial counters; the singleton still uses the v3 reader, never IPC.
		return view.ChargeCandidateRequest(ctx, req)
	}
	return CandidateBatchCharge{Rows: sum.rows, Bytes: sum.orderBytes}, nil
}

type v3Checks struct {
	stats CandidatePageStats
	runs  v3LogicalRuns
	exact bool
	spill int
}

func (c *v3Checks) add(size int) error {
	if size > linkRecordBytes || c.stats.ResultRows >= linkResultRows || size > linkResultBytes-c.stats.ResultBytes {
		return errors.New("candidate order exceeds link record or page bound")
	}
	if c.exact {
		if err := c.runs.add(size, c.spill); err != nil {
			return err
		}
	}
	c.stats.ResultRows++
	c.stats.ResultBytes += size
	return nil
}
func (c *v3Checks) finish() error {
	if c.exact {
		if err := c.runs.finish(); err != nil {
			return err
		}
		c.stats.SpillRows = c.runs.spilled
		c.stats.SpillRuns = c.runs.runs
	}
	return nil
}

type v3StageRow struct {
	size    int
	ordinal uint64
	err     error
}

func (v *v3Reader) checkImmutable(ctx context.Context, req LinkRequest, sum v3Summary, c *v3Checks) error {
	start := time.Now()
	defer func() { v.stats.ImmutableNS += time.Since(start).Nanoseconds() }()
	// With globally admissible row/byte totals, the only reason to replay
	// source order is an unsized/failed codec or the ambiguous run boundary.
	replay := c.exact || sum.unsized || sum.maxOrder > linkRecordBytes || sum.rows > linkResultRows-c.stats.ResultRows || sum.orderBytes > linkResultBytes-c.stats.ResultBytes
	var source []v3StageRow
	rows, size := 0, 0
	err := v.walk(ctx, req, func(r v3CachedRow) error {
		rows++
		size += r.orderBytes
		if replay {
			source = append(source, v3StageRow{r.orderBytes, r.ordinal, r.err})
			return nil
		}
		if r.err != nil {
			return r.err
		}
		return c.add(r.orderBytes)
	})
	if err != nil {
		return err
	}
	if replay {
		sort.Slice(source, func(i, j int) bool { return source[i].ordinal < source[j].ordinal })
		for _, r := range source {
			if r.err != nil {
				return r.err
			}
			if err := c.add(r.size); err != nil {
				return err
			}
		}
	}
	if rows != sum.rows || (!sum.unsized && size != sum.orderBytes) {
		return invalid("v3 summary differs from candidate rows")
	}
	return nil
}

// Every first live scan remains H98's working-view read and codec order. The
// raw canonical values are bounded by the old logical result cap before
// retention or the no-language wildcard reorder can run.
func (v *v3Reader) checkLive(ctx context.Context, view RebuildView, req LinkRequest, c *v3Checks) (run *v3LiveRun, err error) {
	started := time.Now()
	defer func() { v.stats.LiveNS += time.Since(started).Nanoseconds() }()
	key := v3RequestKey(req)
	if run = v.live[key]; run != nil {
		v.stats.LiveCacheHits++
		for _, r := range run.rows {
			if err := c.add(len(r.key) + len(r.raw)); err != nil {
				return nil, fmt.Errorf("%w: %w", ErrRebuildView, err)
			}
		}
		return run, nil
	}
	run = &v3LiveRun{}
	err = view.VisitNameCandidates(ctx, req.Key, req.Languages, func(n *graph.Node) error {
		raw, err := encodeNode(n)
		if err != nil {
			return err
		}
		key := candidateOrderKey(req, 0, n, uint64(len(run.rows)))
		if err := c.add(len(key) + len(raw)); err != nil {
			return err
		}
		unbounded, preErr := v3UnboundedRecord(raw)
		unbounded = unbounded || preErr != nil
		run.noReuse = run.noReuse || unbounded || len(key)+len(raw) > v3PieceBytes
		run.rows = append(run.rows, v3LiveRow{key: key, raw: raw, unbounded: unbounded, digest: sha256.Sum256(raw)})
		run.bytes += int64(cap(key) + cap(raw) + 256)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if v.liveReuse && !run.noReuse && len(v.live) < 896 && len(key) < 4096 && run.bytes+int64(len(key)+512) <= v.liveBudget-v.liveBytes {
		if v.live == nil {
			v.live = map[string]*v3LiveRun{}
		}
		run.cached = true
		v.live[key] = run
		v.liveBytes += run.bytes + int64(len(key)+512)
		v.stats.LiveCachePeak = max(v.stats.LiveCachePeak, v.liveBytes)
	}
	return run, nil
}
func (v *v3Reader) visitLive(ctx context.Context, req LinkRequest, run *v3LiveRun, visit func(*graph.Node, [32]byte, int) error) error {
	// Preserve original source order for stage replay on the next hit. Only
	// the no-language wildcard uses an ordered pointer projection at visits.
	var ordered []*v3LiveRow
	if len(req.Languages) == 0 && len(run.rows) > 1 {
		started := time.Now()
		ordered = make([]*v3LiveRow, len(run.rows))
		for i := range run.rows {
			ordered[i] = &run.rows[i]
		}
		slices.SortFunc(ordered, func(a, b *v3LiveRow) int { return bytes.Compare(a.key, b.key) })
		v.stats.WildcardReorders++
		v.stats.WildcardRows += uint64(len(ordered))
		for _, r := range ordered {
			v.stats.WildcardBytes += uint64(len(r.key) + len(r.raw))
		}
		v.stats.WildcardNS += time.Since(started).Nanoseconds()
	}
	for i := range run.rows {
		if err := ctx.Err(); err != nil {
			return err
		}
		r := &run.rows[i]
		if ordered != nil {
			r = ordered[i]
		}
		n := r.node
		if n == nil {
			reserve := v3ReserveBytes(len(r.raw) + len(r.key))
			v.stats.LivePeakReserve = max(v.stats.LivePeakReserve, reserve)
			if r.unbounded {
				v.stats.LiveUnboundedLoads++
				v.stats.LiveUnboundedBytes += uint64(len(r.raw) + len(r.key))
				v.stats.LiveUnboundedPeakReserve = max(v.stats.LiveUnboundedPeakReserve, reserve)
			}
			var err error
			n, err = decodeNode(r.raw)
			if err != nil {
				return err
			}
			if run.cached && !r.unbounded {
				cost := v3NodeCharge(n)
				if cost <= v.liveBudget-v.liveBytes {
					if fingerprint, err := v3Fingerprint(n); err == nil {
						r.node = n
						r.fingerprint = fingerprint
						v.liveBytes += cost
						v.stats.LiveCachePeak = max(v.stats.LiveCachePeak, v.liveBytes)
					} // an unchargeable/unfingerprintable delivered node remains uncached
				}
			}
		}
		if err := visit(n, r.digest, len(r.raw)); err != nil {
			return err
		}
	}
	return nil
}

func (v *v3Reader) selectPage(ctx context.Context, view RebuildView, requests []LinkRequest, parts, spill int, visit func(int, *graph.Node) error, obs *CandidatePageObservation) (CandidatePageStats, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	stageStart := time.Now()
	sums := make([]v3Summary, len(requests))
	var partRows, partBytes [linkPartitionLimit]int
	totalRows, totalBytes := 0, 0
	// Stage 2: child logical limits apply per original partition (including
	// duplicate positions). Do not expose any coordinator or live error yet.
	for i, req := range requests {
		if liveCandidateRequest(req) {
			continue
		}
		sum, err := v.requestSummary(ctx, req)
		if err != nil {
			return CandidatePageStats{}, err
		}
		sums[i] = sum
		part := linkPartition(linkPrefix(req.Kind, req.Key), parts)
		if sum.maxChild > linkRecordBytes || sum.rows > linkResultRows-partRows[part] || sum.childBytes > linkResultBytes-partBytes[part] {
			return CandidatePageStats{}, fmt.Errorf("partition %d: read candidate partition: candidate result exceeds link record or page bound", part)
		}
		partRows[part] += sum.rows
		partBytes[part] += sum.childBytes
		totalRows += sum.rows
		totalBytes += sum.childBytes
	}
	// Stage 3: merged cap.
	if totalRows > linkResultRows || totalBytes > linkResultBytes {
		return CandidatePageStats{}, errors.New("merged candidate page exceeds row or byte bound")
	}
	// Stage 4: exact original immutable-then-live check order. The worst-case
	// total accepted order payload bounds run count without a size replay.
	checks := v3Checks{spill: spill, exact: min(linkResultRows, 2*(linkResultBytes+48*linkResultRows)/spill+1) > goldFileCap}
	for i, req := range requests {
		if liveCandidateRequest(req) {
			continue
		}
		if err := v.checkImmutable(ctx, req, sums[i], &checks); err != nil {
			return CandidatePageStats{}, err
		}
	}
	lives := make([]*v3LiveRun, len(requests))
	for i, req := range requests {
		if !liveCandidateRequest(req) {
			continue
		}
		run, err := v.checkLive(ctx, view, req, &checks)
		if err != nil {
			return CandidatePageStats{}, err
		}
		lives[i] = run
	}
	if err := checks.finish(); err != nil {
		return CandidatePageStats{}, err
	}
	v.stats.StageNS += time.Since(stageStart).Nanoseconds()
	if obs != nil {
		obs.PositionBytes = make([]uint64, len(requests))
	}
	// Stage 5. All checks succeeded before the first visitor. The file order
	// is already exact native order, including duplicates and checked misses.
	for pos, req := range requests {
		ordinal := 0
		var reducerNS int64
		emit := func(n *graph.Node, digest [32]byte, size int) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if obs != nil {
				obs.PositionBytes[pos] += uint64(size + 16)
				if obs.Trace != nil {
					obs.Trace(pos, ordinal, digest)
				}
			}
			ordinal++
			v.stats.Kinds[string(n.Kind)]++
			started := time.Now()
			err := visit(pos, n)
			reducerNS += time.Since(started).Nanoseconds()
			return err
		}
		started := time.Now()
		var err error
		family := "Q"
		if liveCandidateRequest(req) {
			family = "live"
			err = v.visitLive(ctx, req, lives[pos], func(n *graph.Node, digest [32]byte, size int) error { return emit(n, digest, size) })
		} else {
			if req.Kind == LinkName {
				family = "A"
				if len(req.Languages) == 0 {
					family = "B"
				}
			}
			err = v.walk(ctx, req, func(r v3CachedRow) error {
				if r.err != nil {
					return r.err
				}
				return emit(r.node, r.digest, r.canonicalBytes)
			})
		}
		elapsed := time.Since(started).Nanoseconds()
		v.stats.VisitNS += reducerNS
		if family == "live" {
			v.stats.LiveNS += elapsed - reducerNS
		} else {
			v.stats.ImmutableNS += elapsed - reducerNS
		}
		if err != nil {
			return CandidatePageStats{}, err
		}
		v.stats.PairsByFamily[family] += uint64(ordinal)
		if ordinal == 0 {
			v.stats.Misses++
		}
		v.stats.top(req, ordinal)
	}
	return checks.stats, nil
}
