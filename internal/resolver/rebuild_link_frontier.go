package resolver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

type rebuildLinkFrontier struct {
	diagnostic                    *RebuildMainRefusalReport // disposable evidence branch only
	candidateFamily               string
	candidatePositionFamilies     []string
	view                          store_pebble.RebuildView
	link                          *store_pebble.RebuildLink
	opts                          store_pebble.RebuildLinkOptions
	imports                       rebuildMainImportInputs
	providesFor                   map[string]map[string]struct{} // frozen at first original typed wildcard page
	importDirs                    *store_pebble.RebuildImportDirectories
	closeImportDirs               func() error
	pageReach                     map[string]map[string]struct{} // borrowed for one precommit page
	pageReachDirs, pageReachBytes int
}

// reachableDirectories returns the precommit direct-import set for one file.
func (f *rebuildLinkFrontier) reachableDirectories(ctx context.Context, file string) (map[string]struct{}, error) {
	if file == "" {
		return nil, nil
	}
	if dirs, ok := f.pageReach[file]; ok {
		return dirs, nil
	}
	// Bound the retained page independently of the per-file projection. It
	// contains only directory strings, never candidate or graph rows.
	if len(f.pageReach) >= resolvePendingPageRows {
		return nil, fmt.Errorf("%w: direct-import page file count", store_pebble.ErrRebuildLinkInputSize)
	}
	dirs, err := f.directImportDirectories(ctx, file)
	if err != nil {
		return nil, err
	}
	charge := len(file)
	for dir := range dirs {
		charge += len(dir)
	}
	if len(dirs) > 16384-f.pageReachDirs || charge > 16<<20-f.pageReachBytes {
		return nil, fmt.Errorf("%w: direct-import page directories", store_pebble.ErrRebuildLinkInputSize)
	}
	if f.pageReach == nil {
		f.pageReach = make(map[string]map[string]struct{})
	}
	f.pageReach[file] = dirs
	f.pageReachDirs += len(dirs)
	f.pageReachBytes += charge
	return dirs, nil
}

// candidates streams one bounded request page. Visits are tentative until it
// returns nil. The reducer must propagate errors and not retain the frontier.
func (f *rebuildLinkFrontier) candidates(ctx context.Context, requests []store_pebble.LinkRequest, visit func(int, *graph.Node) error) (stats store_pebble.CandidatePageStats, err error) {
	r := f.diagnostic
	if r == nil {
		return f.link.SelectCandidatePage(ctx, f.view, requests, f.opts.SpillBytes, visit)
	}
	var keys []string
	var allHit bool
	var observed *store_pebble.CandidatePageObservation
	if r.C != nil {
		keys, allHit, err = r.C.begin(requests)
		if err != nil {
			return stats, err
		}
		observed = &store_pebble.CandidatePageObservation{}
	}
	trace := r.pageTrace()
	if trace != nil {
		trace.start(requests)
		if observed == nil {
			observed = &store_pebble.CandidatePageObservation{}
		}
		observed.Trace = trace.visit
	}
	before := f.link.RequestProgress()
	family := r.Families[f.candidateFamily]
	family.Calls++
	family.Positions += uint64(len(requests))
	for i, req := range requests {
		if diagnosticLive(req) {
			family.LivePositions++
		}
		name := f.candidateFamily
		if len(f.candidatePositionFamilies) == len(requests) {
			name = f.candidatePositionFamilies[i]
		}
		r.PositionFamilies[name]++
	}
	r.CandidateCalls++
	r.CandidateRequestsSubmitted += uint64(len(requests))
	started := time.Now()
	stats, err = f.link.SelectCandidatePageObserved(ctx, f.view, requests, f.opts.SpillBytes, visit, observed)
	r.CandidateElapsedNS += time.Since(started).Nanoseconds()
	if trace != nil {
		trace.end(err)
	}
	p := f.link.RequestProgress()
	r.CandidateRequestsSent, r.ChildFramesSent, r.ChildRoundTrips = p.RequestsSent, p.FramesSent, p.RoundTrips
	r.ChildSSTs, r.ChildSSTBytes = f.link.CandidateSSTProgress()
	family.Frames += p.FramesSent - before.FramesSent
	family.Replies += p.RoundTrips - before.RoundTrips
	r.Families[f.candidateFamily] = family
	if err == nil {
		if len(requests) != 0 {
			if f.opts.V3Budget == 0 {
				r.CandidateDirs++
			}
			r.OrderSSTs += uint64(stats.OrderSSTs)
			r.OrderSSTBytes += uint64(stats.OrderSSTBytes)
		}
		if r.C != nil {
			r.C.finish(requests, keys, allHit, *observed)
		}
	}
	return stats, err
}

// importDirectories borrows the census for the rest of the serial frontier.
// Pull suspends WithImportDirectories inside its callback; closing the borrow
// resumes it through cleanup. Main page moves only edit edges, so a lazy
// census sees the same file identities as at candidate pass startup. Only
// reducers that leave the node rows unchanged may use this borrow.
func (f *rebuildLinkFrontier) importDirectories(ctx context.Context) (*store_pebble.RebuildImportDirectories, error) {
	if f.importDirs != nil {
		return f.importDirs, nil
	}
	var censusErr error
	next, stop := iter.Pull(func(yield func(*store_pebble.RebuildImportDirectories) bool) {
		_, censusErr = f.view.WithImportDirectories(ctx, f.opts.ScratchParent, f.opts.SpillBytes, func(dirs *store_pebble.RebuildImportDirectories) error {
			yield(dirs)
			return nil
		})
	})
	dirs, ok := next()
	if !ok {
		stop()
		return nil, censusErr
	}
	f.importDirs = dirs
	f.closeImportDirs = func() error {
		stop()
		return censusErr
	}
	return dirs, nil
}

// runRebuildLinkFrontier selects from each original pending page before starting
// the candidate pass. Candidate partitions freeze the entire working node view
// before the first reducer call. Only the private AllRepos name lookup sees
// intervening writes.
// The owner must discard its private work on any scan, reducer or close error.
func runRebuildLinkFrontier(ctx context.Context, build *store_pebble.BuildStore, opts store_pebble.RebuildLinkOptions,
	selectCallers func([]*graph.Edge) ([]*graph.Edge, error), reduce func(*rebuildLinkFrontier, []*graph.Edge) error,
) (err error) {
	return runRebuildLinkFrontierWithReport(ctx, build, opts, selectCallers, reduce, nil)
}

func runRebuildLinkFrontierWithReport(ctx context.Context, build *store_pebble.BuildStore, opts store_pebble.RebuildLinkOptions,
	selectCallers func([]*graph.Edge) ([]*graph.Edge, error), reduce func(*rebuildLinkFrontier, []*graph.Edge) error, diagnostic *RebuildMainRefusalReport,
) (err error) {
	if opts.V3Budget != 0 {
		opts.V3View = build.RebuildView() // uncached raw admission index source
	}
	f := rebuildLinkFrontier{view: build.RebuildView(), opts: opts, diagnostic: diagnostic}
	if diagnostic != nil && diagnostic.OtherWork != nil {
		f.view = f.view.WithDiagnosticCallerCache(diagnostic.OtherWork, opts.V3Budget != 0)
	}
	defer func() {
		if f.closeImportDirs != nil {
			err = errors.Join(err, f.closeImportDirs())
		}
		if f.link != nil {
			snapshot := func() (json.RawMessage, error) {
				if opts.V3Budget == 0 {
					return json.Marshal(f.link.V3ReferenceStats())
				}
				return json.Marshal(f.link.V3Stats())
			}
			if diagnostic != nil && (opts.V3Budget != 0 || diagnostic.TraceArm == "reference") {
				var marshalErr error
				diagnostic.V3BeforeClose, marshalErr = snapshot()
				err = errors.Join(err, marshalErr)
			}
			err = errors.Join(err, f.link.Close())
			if diagnostic != nil && (opts.V3Budget != 0 || diagnostic.TraceArm == "reference") {
				var marshalErr error
				diagnostic.V3AfterClose, marshalErr = snapshot()
				err = errors.Join(err, marshalErr)
			}
		}
		if resetErr := f.view.ResetDiagnosticCallerPage(); resetErr != nil {
			err = errors.Join(err, resetErr)
		}
	}()
	pageApplied := func() error {
		if diagnostic != nil && diagnostic.FullTrace {
			var stats *store_pebble.V3CandidateStats
			if f.link != nil {
				stats = f.link.V3Stats()
			}
			diagnostic.recordPageTiming(stats)
		}
		return diagnostic.pageApplied()
	}
	return f.view.VisitLinkPendingPagesUntil(ctx, resolvePendingPageRows, resolvePendingPageBytes, func(page []*graph.Edge) error {
		if selectCallers != nil {
			selected, err := selectCallers(page)
			if err != nil {
				return err
			}
			if len(selected) == 0 {
				return pageApplied()
			}
			page = selected
		}
		if f.link == nil {
			link, err := store_pebble.StartRebuildLink(ctx, opts, func(yield func(*graph.Node) error) error {
				return f.view.VisitNodes(ctx, yield)
			})
			if err != nil {
				return err
			}
			f.link = link
		}
		// All main resolutions in a page see the committed pre-page graph.
		// A subsequent page must read imports changed by the previous apply.
		f.pageReach = nil
		f.pageReachDirs, f.pageReachBytes = 0, 0
		if err := reduce(&f, page); err != nil {
			return err
		}
		diagnostic.sampleTraceMemory()
		resetErr := f.view.ResetDiagnosticCallerPage()
		if diagnostic != nil {
			diagnostic.heldCandidateBytes = 0 // the complete reducer page is gone
		}
		if opts.V3Budget != 0 {
			f.pageReach = nil
			f.pageReachDirs, f.pageReachBytes = 0, 0
			resetErr = errors.Join(resetErr, f.link.V3ResetPage())
		}
		if resetErr != nil {
			return errors.Join(resetErr, pageApplied())
		}
		return pageApplied()
	}, func() bool { return diagnostic.prefixReached() })
}
