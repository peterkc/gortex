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
func (f *rebuildLinkFrontier) candidates(ctx context.Context, requests []store_pebble.LinkRequest, visit func(int, *graph.Node) error) (store_pebble.CandidatePageStats, error) {
	r := f.diagnostic
	if r == nil {
		return f.link.SelectCandidatePage(ctx, f.view, requests, f.opts.SpillBytes, visit)
	}
	family := r.Families[f.candidateFamily]
	family.Calls++
	family.Positions += uint64(len(requests))
	for i, req := range requests {
		if req.Kind == store_pebble.LinkName && req.AllRepos {
			family.LivePositions++
		}
		name := f.candidateFamily
		if len(f.candidatePositionFamilies) == len(requests) {
			name = f.candidatePositionFamilies[i]
		}
		r.PositionFamilies[name]++
	}
	r.Families[f.candidateFamily] = family
	r.CandidateCalls++
	r.CandidateRequestsSubmitted += uint64(len(requests))
	started := time.Now()
	stats, err := f.link.SelectCandidatePage(ctx, f.view, requests, f.opts.SpillBytes, visit)
	r.CandidateElapsedNS += time.Since(started).Nanoseconds()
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
// the candidate pass. The ordered file freezes the entire working node view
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
	f := rebuildLinkFrontier{view: build.RebuildView().WithCallerPageCache(), opts: opts, diagnostic: diagnostic}
	scratchCheck := func(closed bool) error {
		started := time.Now()
		defer func() { diagnostic.Extra.ScratchCheckNS += time.Since(started).Nanoseconds() }()
		return f.link.CheckDiagnosticScratch(closed)
	}
	callerReset := func() error {
		if diagnostic != nil {
			started := time.Now()
			defer func() { diagnostic.Extra.CallerResetNS += time.Since(started).Nanoseconds() }()
		}
		return f.view.ResetCallerPage()
	}
	if diagnostic != nil {
		f.view = f.view.WithDiagnosticCallerStats(diagnostic.OtherWork)
	}
	defer func() {
		if f.closeImportDirs != nil {
			err = errors.Join(err, f.closeImportDirs())
		}
		if f.link != nil {
			if diagnostic != nil {
				var e error
				err = errors.Join(err, scratchCheck(false))
				if diagnostic.CandidateCalls != f.link.RequestProgress().CandidateCalls {
					err = errors.Join(err, errors.New("diagnostic candidate calls differ from product progress"))
				}
				diagnostic.V3BeforeClose, e = json.Marshal(f.link.V3Stats())
				err = errors.Join(err, e)
			}
			err = errors.Join(err, f.link.Close())
			if diagnostic != nil {
				var e error
				err = errors.Join(err, scratchCheck(true))
				diagnostic.V3AfterClose, e = json.Marshal(f.link.V3Stats())
				err = errors.Join(err, e)
			}
		}
		err = errors.Join(err, callerReset())
	}()
	pageApplied := func() error {
		if diagnostic != nil {
			var stats *store_pebble.V3CandidateStats
			if f.link != nil {
				stats = f.link.V3Stats()
			}
			diagnostic.recordGuardBoundary(build)
			if err := diagnostic.recordPageTiming(stats); err != nil {
				return err
			}
		}
		return diagnostic.pageApplied()
	}
	var pagerStarted time.Time
	if diagnostic != nil {
		pagerStarted = time.Now()
	}
	err = f.view.VisitLinkPendingPages(ctx, resolvePendingPageRows, resolvePendingPageBytes, func(page []*graph.Edge) error {
		if diagnostic != nil {
			diagnostic.Extra.PagerNS += time.Since(pagerStarted).Nanoseconds()
			defer func() { pagerStarted = time.Now() }()
		}
		if selectCallers != nil {
			selected, err := selectCallers(page)
			if err != nil {
				return err
			}
			if len(selected) == 0 {
				diagnostic.sampleTraceMemory()
				return pageApplied()
			}
			page = selected
		}
		if f.link == nil {
			view := build.RebuildView()
			source := func(yield func(*graph.Node) error) error { return view.VisitNodes(ctx, yield) }
			link, err := store_pebble.StartRebuildLink(ctx, opts, view, source)
			if err != nil {
				return err
			}
			f.link = link
			diagnostic.sampleTraceMemory()
			if diagnostic != nil {
				if err := scratchCheck(false); err != nil {
					return err
				}
			}
		}
		if err := reduce(&f, page); err != nil {
			return err
		}
		f.pageReach = nil
		f.pageReachDirs, f.pageReachBytes = 0, 0
		diagnostic.sampleTraceMemory()
		if diagnostic != nil {
			started := time.Now()
			f.link.ResetCandidatePage()
			diagnostic.Extra.CandidateResetNS += time.Since(started).Nanoseconds()
		} else {
			f.link.ResetCandidatePage()
		}
		if err := callerReset(); err != nil {
			return err
		}
		if diagnostic != nil {
			if err := scratchCheck(false); err != nil {
				return err
			}
		}
		return pageApplied()
	})
	if diagnostic != nil {
		diagnostic.Extra.PagerNS += time.Since(pagerStarted).Nanoseconds()
	}
	return err
}
