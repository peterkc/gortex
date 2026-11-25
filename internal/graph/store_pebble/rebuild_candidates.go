package store_pebble

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/cockroachdb/pebble/v2/sstable"
	"github.com/zzet/gortex/internal/graph"
)

// CandidatePageStats counts coordinator results and threshold-triggered runs.
// ResultBytes counts serialized keys and values. SpillBytes counts on-disk
// bytes of overflow runs, not the final run written to drain the buffer.
type CandidatePageStats struct {
	ResultRows    int
	ResultBytes   int
	SpillRows     int
	SpillRuns     int
	SpillBytes    int64
	OrderSSTs     int
	OrderSSTBytes int64
}

// SelectCandidatePage visits one coordinator-owned page in request-position
// order, then native candidate order. Only AllRepos exact-name requests read
// the live working view. Qualified-name and scoped name requests use the
// immutable pass, whose SelectPage transport remains in source order.
//
// The coordinator calls this serially and keeps requests and the working view
// unchanged until it returns. Visits are tentative: stage decisions only and
// apply nothing unless the call returns nil. Any error fails and reaps the pass.
func (s *RebuildLink) SelectCandidatePage(ctx context.Context, view RebuildView, requests []LinkRequest, spillBytes int, visit func(int, *graph.Node) error) (CandidatePageStats, error) {
	return s.SelectCandidatePageObserved(ctx, view, requests, spillBytes, visit, nil)
}

// Disposable C-rule shadow: count complete encoded candidate stream charges,
// not payloads. Frame interval is zero unless one actual child is exclusive.
type CandidatePageObservation struct {
	PositionBytes []uint64
	FrameNS       int64
	Trace         func(position, ordinal int, payload [32]byte) // delivered H98 order-value bytes
}

func (s *RebuildLink) SelectCandidatePageObserved(ctx context.Context, view RebuildView, requests []LinkRequest, spillBytes int, visit func(int, *graph.Node) error, obs *CandidatePageObservation) (stats CandidatePageStats, err error) {
	s.candidateCalls.Add(1)
	pageCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stop := context.AfterFunc(s.ctx, func() { cancel(context.Cause(s.ctx)) })
	defer stop()

	var dir string
	defer func() {
		var cleanup error
		if dir != "" {
			cleanup = os.RemoveAll(dir)
		}
		if err == nil {
			err = errors.Join(context.Cause(ctx), context.Cause(s.ctx), cleanup)
			cleanup = nil
		}
		if err != nil {
			stats, err = CandidatePageStats{}, errors.Join(s.fail(err), cleanup)
		}
	}()
	if err := errors.Join(context.Cause(ctx), context.Cause(s.ctx)); err != nil {
		return stats, err
	}
	if len(requests) > LinkPageRequests || spillBytes < 1 || spillBytes > linkResultBytes || visit == nil {
		return stats, errors.New("invalid candidate page length, spill limit or visitor")
	}
	immutable, positions, err := splitCandidateRequests(requests)
	if err != nil || len(requests) == 0 {
		return stats, err
	}
	if len(immutable) != len(requests) && view.build == nil {
		return stats, errors.New("live candidate page requires a working view")
	}
	if s.v3 != nil {
		select {
		case <-pageCtx.Done():
			return stats, context.Cause(pageCtx)
		case s.active <- struct{}{}:
		}
		defer func() { <-s.active }()
		return s.v3.selectPage(pageCtx, view, requests, s.parts, spillBytes, visit, obs)
	}
	var ref *V3CandidateStats
	var begin time.Time
	if obs != nil && obs.Trace != nil {
		if s.referenceStats == nil {
			s.referenceStats = &V3CandidateStats{FileBuildNS: s.fileBuildNS, PairsByFamily: map[string]uint64{}, Kinds: map[string]uint64{}}
		}
		ref = s.referenceStats
		begin = time.Now()
	}
	// SelectPage can reap its own directory before returning an error.
	// Page runs have an independent lifetime under the same private lease.
	dir, err = os.MkdirTemp(filepath.Dir(s.dir), "candidate-page-")
	if err != nil {
		return stats, err
	}
	if obs != nil {
		obs.PositionBytes = make([]uint64, len(requests))
	}
	page := candidatePageOrder{obs: obs, runs: sortedRuns{
		dir: dir, name: "order", limit: spillBytes,
		options: headOptions(), format: sstable.TableFormatPebblev4,
	}}
	if len(immutable) > 0 {
		started := time.Now()
		child, err := s.SelectPage(pageCtx, immutable, func(i int, n *graph.Node) error {
			pos := positions[i]
			return page.add(requests[pos], pos, n)
		})
		if err != nil {
			return stats, err
		}
		if ref != nil {
			ref.ImmutableNS += time.Since(started).Nanoseconds()
		}
		if obs != nil {
			obs.FrameNS = child.frameNS
		}
	}
	liveStarted := time.Now()
	for pos, req := range requests {
		if !liveCandidateRequest(req) {
			continue
		}
		if err := view.VisitNameCandidates(pageCtx, req.Key, req.Languages, func(n *graph.Node) error {
			return page.add(req, pos, n)
		}); err != nil {
			return stats, err
		}
	}
	if ref == nil {
		return page.finish(pageCtx, visit)
	}
	ref.LiveNS += time.Since(liveStarted).Nanoseconds()
	ref.StageNS += time.Since(begin).Nanoseconds()
	counts := make([]int, len(requests))
	started := time.Now()
	stats, err = page.finish(pageCtx, func(pos int, n *graph.Node) error { counts[pos]++; ref.Kinds[string(n.Kind)]++; return visit(pos, n) })
	ref.VisitNS += time.Since(started).Nanoseconds()
	for i, n := range counts {
		req := requests[i]
		family := "Q"
		if liveCandidateRequest(req) {
			family = "live"
		} else if req.Kind == LinkName {
			family = "A"
			if len(req.Languages) == 0 {
				family = "B"
			}
		}
		ref.PairsByFamily[family] += uint64(n)
		if n == 0 {
			ref.Misses++
		}
		ref.top(req, n)
	}
	return stats, err
}

func liveCandidateRequest(req LinkRequest) bool { return req.Kind == LinkName && req.AllRepos }

func splitCandidateRequests(requests []LinkRequest) ([]LinkRequest, []int, error) {
	immutable := make([]LinkRequest, 0, len(requests))
	positions := make([]int, 0, len(requests))
	var wire []byte
	remaining := linkFrameBytes
	for pos, req := range requests {
		if !req.valid() {
			return nil, nil, fmt.Errorf("invalid candidate request at position %d", pos)
		}
		// Enforce the same aggregate byte bound on both routes. Reuse only
		// one record's frame storage; the split copies no strings or lists.
		var err error
		wire, err = appendLinkRequest(wire[:0], req, pos, remaining)
		if err != nil {
			return nil, nil, fmt.Errorf("candidate request at position %d: %w", pos, err)
		}
		remaining -= len(wire)
		if !liveCandidateRequest(req) {
			immutable = append(immutable, req)
			positions = append(positions, pos)
		}
	}
	return immutable, positions, nil
}

func candidateOrderKey(req LinkRequest, pos int, n *graph.Node, ordinal uint64) []byte {
	key := binary.BigEndian.AppendUint32(nil, uint32(pos))
	if req.Kind == LinkName {
		if req.AllRepos {
			key = appendKeyString(key, n.RepoPrefix)
		}
		if len(req.Languages) > 0 {
			key = appendKeyString(key, n.Language)
		}
	}
	key = appendKeyString(key, n.ID)
	return binary.BigEndian.AppendUint64(key, ordinal)
}

type candidatePageOrder struct {
	obs   *CandidatePageObservation
	runs  sortedRuns
	stats CandidatePageStats
}

func (p *candidatePageOrder) add(req LinkRequest, pos int, n *graph.Node) error {
	// This tuple mirrors graph.resolverNameScopeSort and the P3 qualified
	// lookup's ID order. Keep source order for ties in the complete tuple.
	key := candidateOrderKey(req, pos, n, uint64(p.stats.ResultRows))
	value, err := encodeNode(n)
	if err != nil {
		return err
	}
	size := len(key) + len(value)
	if size > linkRecordBytes || p.stats.ResultRows >= linkResultRows || p.stats.ResultBytes+size > linkResultBytes {
		return errors.New("candidate order exceeds link record or page bound")
	}
	priorRows, priorRuns := len(p.runs.rows), len(p.runs.paths)
	if err := p.runs.add(key, value); err != nil {
		return err
	}
	if len(p.runs.paths) != priorRuns {
		p.stats.SpillRows += priorRows
	}
	p.stats.ResultRows++
	p.stats.ResultBytes += size
	if p.obs != nil {
		p.obs.PositionBytes[pos] += uint64(len(value) + 16)
	} // encoded node + record framing/overhead
	return nil
}

func (p *candidatePageOrder) finish(ctx context.Context, visit func(int, *graph.Node) error) (CandidatePageStats, error) {
	p.stats.SpillRuns = len(p.runs.paths)
	for _, path := range p.runs.paths {
		if err := ctx.Err(); err != nil {
			return CandidatePageStats{}, err
		}
		info, err := os.Stat(path)
		if err != nil {
			return CandidatePageStats{}, err
		}
		p.stats.SpillBytes += info.Size()
	}
	last, ordinal := -1, 0
	err := p.runs.merge(ctx, func(r row) error {
		n, err := decodeNode(r.value)
		if err != nil {
			return err
		}
		pos := int(binary.BigEndian.Uint32(r.key))
		if pos != last {
			last, ordinal = pos, 0
		}
		if p.obs != nil && p.obs.Trace != nil {
			p.obs.Trace(pos, ordinal, sha256.Sum256(r.value))
		}
		ordinal++
		return visit(pos, n)
	})
	if err != nil {
		return p.stats, err
	}
	p.stats.OrderSSTs, p.stats.OrderSSTBytes = len(p.runs.paths), p.stats.SpillBytes
	for _, path := range p.runs.paths[p.stats.SpillRuns:] {
		info, err := os.Stat(path)
		if err != nil {
			return CandidatePageStats{}, err
		}
		p.stats.OrderSSTBytes += info.Size()
	}
	return p.stats, nil
}
