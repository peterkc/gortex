package resolver

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

var errRebuildMainRule = errors.New("rebuild main resolution rule not implemented")

// RebuildMainInputs supplies the receipt selection and frozen import facts.
// Callbacks must not change the private node view.
type RebuildMainInputs struct {
	// SelectCallers must return an order-preserving subset of each pending
	// page. The page and its edges are borrowed: do not modify or retain them.
	SelectCallers func([]*graph.Edge) ([]*graph.Edge, error)
	// PathAlias maps a caller path and module to a graph stem. RewriteNpm
	// maps a caller path and raw import payload to a new payload. An empty
	// result with no error means a proved miss. Both are required at use.
	PathAlias, RewriteNpm func(string, string) (string, error)
	// GoOwnership supplies ownership evidence when a Go import needs it.
	GoOwnership func(GoImportCandidate) (GoPackageOwnershipResult, error)
	// CheckGoExtern proves empty tracked-module input and a checked root
	// with no applicable local replacement. A nil callback proves neither.
	CheckGoExtern func(importPath string) error
	// WorkspaceMembership returns the package-manager member of a graph file.
	// An empty result with no error proves no membership. This is not Node.WorkspaceID.
	WorkspaceMembership func(file string) (string, error)
	// ExternalNpmDependency uses the graph caller path and effective module
	// specifier without its export suffix. False with no error is a proved negative.
	ExternalNpmDependency func(caller, specifier string) (bool, error)
	// DependencyContractsReady certifies that all dependency contracts from
	// the frozen root go.mod input were seeded before the frontier opened.
	DependencyContractsReady bool
	// SkipPlaceholderSources carries the frozen native reconciliation setting.
	SkipPlaceholderSources bool
}

// RunRebuildMain resolves selected pending edges in a private build using
// frozen import facts, then reconciles placeholder sources unless disabled
// and checks weak cross-package bindings. A nonempty original frontier also
// enables Go receiver, bare-name scope, dataflow callee, generic parameter,
// Go builtin, and Go external-call attribution. It does not publish.
// SelectCallers is required. On error the owner must discard the private build.
func RunRebuildMain(ctx context.Context, build *store_pebble.BuildStore, opts store_pebble.RebuildLinkOptions, in RebuildMainInputs) error {
	if in.SelectCallers == nil {
		return errors.New("run rebuild main: missing caller selector")
	}
	return runRebuildMain(ctx, build, opts, !in.SkipPlaceholderSources, in)
}

// runRebuildMain consumes the cold resolver frontier and applies complete old
// keys in page order. Any error invalidates the entire private build,
// including earlier pages. This path does not install an LSP helper or
// retry queue, and later attribution passes are not yet dispatched.
func runRebuildMain(ctx context.Context, build *store_pebble.BuildStore, opts store_pebble.RebuildLinkOptions,
	reconcileSources bool, in RebuildMainInputs,
) error {
	return runRebuildMainWithReport(ctx, build, opts, reconcileSources, in, nil)
}

func runRebuildMainWithReport(ctx context.Context, build *store_pebble.BuildStore, opts store_pebble.RebuildLinkOptions,
	reconcileSources bool, in RebuildMainInputs, diagnostic *RebuildMainRefusalReport,
) (err error) {
	imports := rebuildMainImportInputs{
		jsts:                     rebuildJSTSImportInputs{pathAlias: in.PathAlias, rewriteNpm: in.RewriteNpm},
		goOwnership:              in.GoOwnership,
		checkGoExtern:            in.CheckGoExtern,
		workspaceMembership:      in.WorkspaceMembership,
		externalNpmDependency:    in.ExternalNpmDependency,
		dependencyContractsReady: in.DependencyContractsReady,
	}
	guard := newRebuildCrossPackageGuard(opts.ScratchParent, opts.SpillBytes)
	var guardWork *store_pebble.RebuildGuardDiagnostic
	if diagnostic != nil && diagnostic.TraceArm != "" {
		guardWork = &diagnostic.guardPage
		guard.spool.diagnostic = guardWork
	}
	var placeholder *store_pebble.RebuildPlaceholderSources
	defer func() {
		err = errors.Join(err, guard.Close())
		if placeholder != nil {
			err = errors.Join(err, placeholder.Close())
		}
	}()
	hadPending := false
	var providesProof error
	var providesFor map[string]map[string]struct{}
	view := build.RebuildView()
	selectCallers := func(page []*graph.Edge) ([]*graph.Edge, error) {
		if diagnostic != nil {
			started := time.Now()
			prior := diagnostic.Extra
			defer func() {
				diagnostic.Extra.SelectorNS += time.Since(started).Nanoseconds() - (diagnostic.Extra.DigestNS - prior.DigestNS) - (diagnostic.Extra.CheckpointNS - prior.CheckpointNS)
			}()
		}
		if diagnostic != nil {
			diagnostic.Visited += uint64(len(page))
			if err := diagnostic.recordRows(diagnostic.originalHash, page); err != nil {
				return nil, err
			}
			if err := diagnostic.checkpoint(!hadPending); err != nil {
				return nil, err
			}
		}
		// Prove the projection stable across native and private page order
		// before any main move. Only the first original wildcard needs the
		// proof or the census, including pages receipt selection empties.
		if !hadPending {
			providesProof = checkRebuildProvidesStationarity(ctx, view)
			if diagnostic != nil && providesProof != nil {
				return nil, providesProof // stationarity is never a row skip
			}
		}
		if providesFor == nil && pendingNeedsProvidesIndex(page) {
			if providesProof != nil {
				return nil, providesProof
			}
			var err error
			providesFor, err = captureRebuildProvides(ctx, view)
			if err != nil {
				return nil, err
			}
		}
		// Native's cold tail is enabled by the original pending stream,
		// even if receipt selection keeps nothing or main moves no rows.
		hadPending = true
		if in.SelectCallers == nil {
			return page, nil
		}
		selected, err := in.SelectCallers(page)
		if diagnostic != nil && err == nil {
			diagnostic.Selected += uint64(len(selected))
			if err := diagnostic.recordRows(diagnostic.selectedHash, selected); err != nil {
				return nil, err
			}
			if err := diagnostic.checkpoint(diagnostic.Visited == uint64(len(page))); err != nil {
				return nil, err
			}
		}
		return selected, err
	}
	err = runRebuildLinkFrontierWithReport(ctx, build, opts, selectCallers, func(f *rebuildLinkFrontier, page []*graph.Edge) error {
		f.imports = imports
		f.providesFor = providesFor
		moves, err := reduceRebuildMainPage(ctx, f, page)
		if err != nil || len(moves) == 0 {
			return err
		}
		var applyStarted time.Time
		if diagnostic != nil && diagnostic.TraceArm != "" {
			applyStarted = time.Now()
		}
		err = build.ApplyLinkReindexes(ctx, moves)
		if !applyStarted.IsZero() {
			diagnostic.ApplyCalls++
			diagnostic.ApplyRows += uint64(len(moves))
			diagnostic.ApplyElapsedNS += time.Since(applyStarted).Nanoseconds()
		}
		if err != nil {
			return err
		}
		if diagnostic != nil {
			if err := diagnostic.recordMoves(moves); err != nil {
				return err
			}
		}
		if diagnostic != nil {
			started := time.Now()
			defer func() { diagnostic.Extra.GuardPlaceholderNS += time.Since(started).Nanoseconds() }()
		}
		if reconcileSources {
			// Native's lazy census sees the first successful commit, including
			// any kind promotion. It must not be refreshed between pages.
			if placeholder == nil {
				placeholder, err = build.CapturePlaceholderSourcesWithDiagnostic(ctx, opts.SpillBytes, guardWork)
				if err != nil {
					return err
				}
			}
			if err := placeholder.Record(ctx, moves); err != nil {
				return err
			}
		}
		return guard.Append(ctx, moves)
	}, diagnostic)
	if err != nil {
		return err
	}
	if diagnostic != nil {
		// Read all scratch rows after the main frontier and before Close.
		// The diagnostic still never calls placeholder Apply or any tail.
		if placeholder != nil && diagnostic.TraceArm != "" {
			snapshot, err := placeholder.DiagnosticPlaceholder(ctx)
			if err != nil {
				return err
			}
			diagnostic.Placeholder = &snapshot
		}
		return nil
	}
	if placeholder != nil {
		if _, err := placeholder.Apply(ctx); err != nil {
			return err
		}
		if err := placeholder.Close(); err != nil {
			return err
		}
	}
	// Keep native order: the guard sees settled imports and source repoints.
	if _, err := guard.Apply(ctx, build, reconcileSources, nil); err != nil {
		return err
	}
	if !hadPending {
		return nil
	}
	if _, err := build.RebuildGoMethodReceivers(ctx); err != nil {
		return err
	}
	if _, err := build.RebuildBareNameScope(ctx); err != nil {
		return err
	}
	if _, err := build.RebuildDataflowCallees(ctx); err != nil {
		return err
	}
	if _, err := build.RebuildGenericParams(ctx); err != nil {
		return err
	}
	if err := runRebuildGoBuiltins(ctx, build, reconcileSources, opts.SpillBytes); err != nil {
		return err
	}
	return runRebuildGoExternalCalls(ctx, build)
}

func rebuildMainTarget(edge *graph.Edge) string {
	target := graph.UnresolvedName(edge.To)
	if target == "" {
		target = strings.TrimPrefix(edge.To, unresolvedPrefix)
	}
	return target
}

// Only the unconditional type branches of the existing dispatch. Hierarchy
// precedes wildcard; reference/instantiation follows wildcard and Vue.
func rebuildMainTypePrimary(edge *graph.Edge, target string) (primary, allowFunction bool) {
	if resolutionExempt(edge) || strings.HasPrefix(target, "grpc::") || strings.HasPrefix(target, "pyrel::") ||
		strings.HasPrefix(target, "import::") || strings.HasPrefix(target, "extern::") {
		return false, false
	}
	switch edge.Kind {
	case graph.EdgeExtends, graph.EdgeImplements, graph.EdgeComposes, graph.EdgeReturns, graph.EdgeTypedAs:
		return true, false
	case graph.EdgeInstantiates, graph.EdgeReferences:
		if strings.HasPrefix(target, "*.") || (edge.Kind == graph.EdgeReferences && strings.HasSuffix(edge.FilePath, ".vue") && edge.Meta["template"] == true) {
			return false, false
		}
		return true, true
	}
	return false, false
}

func reduceRebuildMainPage(ctx context.Context, f *rebuildLinkFrontier, page []*graph.Edge) ([]graph.EdgeReindex, error) {
	type tokenSite struct {
		index   int
		to      string
		sameDir bool
	}
	var requests []store_pebble.LinkRequest
	var tokens []tokenSite
	var typeQueries []rebuildTypeQuery
	var batch []rebuildMainPrepared
	var carry *rebuildMainPrepared
	batchEnd := 0
	updates := make([]*graph.Edge, len(page))
	for i, edge := range page {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if f.diagnostic != nil {
			if err := f.diagnostic.checkpoint(false); err != nil {
				return nil, err
			}
			f.diagnostic.Processed++
		}
		if resolutionExempt(edge) {
			continue
		}
		target := rebuildMainTarget(edge)
		if i >= batchEnd && rebuildMainBatchFamily(edge, target) != "" {
			var err error
			batch, batchEnd, carry, err = prepareRebuildMainBatch(ctx, f, page, i, carry)
			if err != nil {
				return nil, err
			}
		}
		if len(batch) > 0 && batch[0].index == i {
			p := batch[0]
			batch[0] = rebuildMainPrepared{}
			batch = batch[1:]
			f.candidateFamily = p.family
			refusalFamily := p.family
			if p.family == "member" {
				refusalFamily = "wildcard_member"
			}
			if p.err != nil {
				if err := f.diagnostic.reject(refusalFamily, edge, p.err); err != nil {
					return nil, err
				}
				continue
			}
			if err := p.query.finishRow(); err != nil {
				if err := f.diagnostic.reject(refusalFamily, edge, err); err != nil {
					return nil, err
				}
				continue
			}
			updates[i] = p.edge
			continue
		}
		primaryType, allowFunction := rebuildMainTypePrimary(edge, target)
		switch {
		case edge.Kind == graph.EdgeCalls && phpEdgeMetaString(edge, "eloquent_model") != "":
			// The declared-static branch precedes even the tail-owned stubs.
			err := RebuildMainDiagnosticSemantic(fmt.Errorf("%w: PHP declared static", errRebuildMainRule))
			if err := f.diagnostic.reject("php_declared_static", edge, err); err != nil {
				return nil, err
			}
			continue
		case strings.HasPrefix(target, "grpc::"), strings.HasPrefix(target, "pyrel::"):
			continue
		case strings.HasPrefix(target, "import::"):
			f.candidateFamily = "import"
			e := *edge
			if err := resolveRebuildImport(ctx, f, &e, strings.TrimPrefix(target, "import::")); err != nil {
				if err := f.diagnostic.reject("import", edge, err); err != nil {
					return nil, err
				}
				continue
			}
			updates[i] = &e
		case strings.HasPrefix(target, "extern::"):
			f.candidateFamily = "extern"
			e := *edge
			if err := resolveRebuildExtern(ctx, f, &e, strings.TrimPrefix(target, "extern::")); err != nil {
				if err := f.diagnostic.reject("extern", edge, err); err != nil {
					return nil, err
				}
				continue
			}
			updates[i] = &e
		case primaryType:
			f.candidateFamily = "type"
			// Same H94 first-use batch and per-row finish; preparation /
			// transport errors remain hard and never become row skips.
			if typeQueries == nil {
				var err error
				typeQueries, err = resolveRebuildTypePage(ctx, f, page)
				if err != nil {
					return nil, err
				}
			}
			e := *edge
			if err := typeQueries[i].finish(&e); err != nil {
				family := "hierarchy_type"
				if allowFunction {
					family = "type_or_function"
				}
				if err := f.diagnostic.reject(family, edge, err); err != nil {
					return nil, err
				}
				continue
			}
			updates[i] = &e
		case strings.HasPrefix(target, "*."):
			f.candidateFamily = "member"
			e := *edge
			if err := resolveRebuildMember(ctx, f, &e, strings.TrimPrefix(target, "*.")); err != nil {
				if err := f.diagnostic.reject("wildcard_member", edge, err); err != nil {
					return nil, err
				}
				continue
			}
			updates[i] = &e
		case edge.Kind == graph.EdgeProvides || edge.Kind == graph.EdgeConsumes:
			if target == "" {
				continue
			}
			source, err := f.view.Node(ctx, edge.From)
			if err != nil {
				return nil, err
			}
			req := store_pebble.LinkRequest{Kind: store_pebble.LinkName, Key: target}
			if source != nil {
				req.RepoPrefix = source.RepoPrefix
				_, req.Languages = resolverCompatibleLanguages(source.Language)
			}
			requests = append(requests, req)
			tokens = append(tokens, tokenSite{index: i})
		case edge.Kind == graph.EdgeRendersChild ||
			(edge.Kind == graph.EdgeReferences && strings.HasSuffix(edge.FilePath, ".vue") && edge.Meta["template"] == true):
			f.candidateFamily = "vue"
			e := *edge
			if err := resolveRebuildVue(ctx, f, &e, target); err != nil {
				if err := f.diagnostic.reject("vue", edge, err); err != nil {
					return nil, err
				}
				continue
			}
			updates[i] = &e
		default:
			f.candidateFamily = "function"
			rustPath, _ := edge.Meta["rust_path"].(string)
			if strings.Contains(rustPath, "::") {
				continue // native leaves this call for the Rust scope pass
			}
			e := *edge
			if err := resolveRebuildFunction(ctx, f, &e, target); err != nil {
				if err := f.diagnostic.reject("function", edge, err); err != nil {
					return nil, err
				}
				continue
			}
			updates[i] = &e
		}
	}
	if len(requests) > 0 {
		f.candidateFamily = "token"
		if _, err := f.candidates(ctx, requests, func(i int, n *graph.Node) error {
			site := &tokens[i]
			if site.sameDir {
				return nil
			}
			edge := page[site.index]
			one := [1]*graph.Node{n}
			if len(genericInstantiationOnly(edge, withoutAttributedTerminals(one[:]))) == 0 {
				return nil
			}
			if filePathDir(n.FilePath) == filePathDir(edge.FilePath) {
				site.to, site.sameDir = n.ID, true
			} else if site.to == "" {
				site.to = n.ID
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	for _, site := range tokens {
		if site.to == "" {
			continue
		}
		e := *page[site.index]
		e.To, e.Confidence = site.to, 0.7
		if site.sameDir {
			e.Confidence = 0.9
		}
		updates[site.index] = &e
	}
	var moves []graph.EdgeReindex
	for i, e := range updates {
		old := page[i]
		if e == nil || e.To == old.To {
			continue
		}
		if !graph.IsUnresolvedTarget(e.To) {
			e.Meta = maps.Clone(e.Meta)
			clearEdgeTerminal(e)
		}
		moves = append(moves, graph.EdgeReindex{Edge: e, OldTo: old.To, OldKind: old.Kind})
	}
	return moves, nil
}
