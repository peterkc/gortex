package indexer

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unsafe"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/pathkey"
)

// A non-nil empty map proves the set was built. Values are the native
// contract-node paths that the overlay writes as each node's FilePath.
type rebuildEarlyContractIDs map[string]string

func (ids rebuildEarlyContractIDs) contains(id string) bool {
	_, ok := ids[id]
	return ok
}

type rebuildEarlyContractFacts struct {
	registry           *contracts.Registry
	receipts           rebuildContractReceiptReader
	routers            map[string]contracts.RouterFacts
	routerOverlapFiles []string
	ordered            []string
	budget             *rebuildEarlyBudget
	idBytes            uint64
}

func (f *rebuildEarlyContractFacts) add(c contracts.Contract) error {
	if err := f.budget.reserve("registry record", rebuildEarlyRecordBytes(c)); err != nil {
		return err
	}
	if err := f.registry.ReserveRebuildInsert(f.budget.reserve, c); err != nil {
		return err
	}
	f.registry.Add(rebuildEarlyDetach(c))
	f.budget.contracts++
	return nil
}

func (f *rebuildEarlyContractFacts) addRouter(path string, facts contracts.RouterFacts) error {
	b := f.budget
	scratch := contracts.RebuildCharge(b.reserve).Scope(b.release)
	defer scratch.Close()
	if err := scratch.Reserve("router path normalization", contracts.RebuildSum(1024, contracts.RebuildSize(64, uint64(len(path))))); err != nil {
		return err
	}
	key := pathkey.Normalize(path)
	n := uint64(len(f.routers))
	var indexBytes uint64
	if _, ok := f.routers[key]; !ok {
		indexBytes = contracts.RebuildMapBytes[string, contracts.RouterFacts](n+1) - contracts.RebuildMapBytes[string, contracts.RouterFacts](n)
	}
	if err := b.reserve("router facts", contracts.RebuildSum(indexBytes, rebuildEarlyStringBytes(key), rebuildEarlyRouterBytes(facts))); err != nil {
		return err
	}
	f.routers[strings.Clone(key)] = facts
	return nil
}

// readRebuildEarlyContractFacts runs at the post-parse, pre-main cut. It
// answers endpoint questions from the selected parse graph and constant
// sidecar, not from a graph that main has changed.
func (idx *Indexer) readRebuildEarlyContractFacts(ctx context.Context, view store_pebble.RebuildView,
	job rebuildFileStages, store rebuildParseStore, census *rebuildExtractorCensus,
	rootDeps []string, markIsolationAffected func(string, contracts.ContractType, string) error, budget *rebuildEarlyBudget,
) (*rebuildEarlyContractFacts, error) {
	reader := rebuildContractReceiptReader{idx: idx, job: job, store: store, census: census, linkView: view, markIsolationAffected: markIsolationAffected}
	if err := budget.reserve("inventory owner", contracts.RebuildSum(
		uint64(unsafe.Sizeof(rebuildEarlyContractFacts{}))+uint64(unsafe.Sizeof(contracts.Registry{})),
		5*contracts.RebuildMapBytes[string, []contracts.Contract](0), contracts.RebuildMapBytes[string, contracts.RouterFacts](0),
	)); err != nil {
		return nil, err
	}
	out := &rebuildEarlyContractFacts{registry: contracts.NewRegistry(), receipts: reader, routers: make(map[string]contracts.RouterFacts), budget: budget}
	if err := reader.visitFilesAtParseCut(ctx, view, func(path string, records []contracts.Contract, facts *contracts.FileFacts) error {
		for _, c := range records {
			c.RepoPrefix = idx.repoPrefix
			if c.WorkspaceID == "" {
				c.WorkspaceID = idx.workspaceID
			}
			if c.ProjectID == "" {
				c.ProjectID = idx.projectID
			}
			if err := out.add(c); err != nil {
				return err
			}
		}
		if facts.Router != nil {
			return out.addRouter(path, *facts.Router)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	// The checked root fact contains precisely GoModExtractor's IDs for the
	// admitted empty tracked-repo set, regardless of which IDs seed a row.
	for _, module := range rootDeps {
		if err := budget.reserve("root dependency identity", contracts.RebuildSum(21, uint64(len(module)))); err != nil {
			return nil, err
		}
		c := contracts.Contract{ID: "dep::" + module, Type: contracts.ContractDependency, Role: contracts.RoleConsumer, FilePath: "go.mod"}
		if err := out.registry.ReserveRebuildInsert(budget.reserve, c); err != nil {
			return nil, err
		}
		out.registry.Add(c)
		budget.contracts++
	}
	return out, ctx.Err()
}

type rebuildEndpointConstants struct {
	ctx             context.Context
	view            store_pebble.RebuildView
	err             error
	sameFileDecided bool // result of the most recent lookup
}

// lookup streams the native name group without retaining its declarations.
// Read errors and limit excess are sticky, not absent constant answers.
func (s *rebuildEndpointConstants) lookup(name, file, repo string) string {
	s.sameFileDecided = false
	name = strings.TrimSpace(name)
	if name == "" || s.err != nil {
		return ""
	}
	var values contracts.EndpointConstantValues
	count := 0
	prefix := repo + "/"
	s.err = s.view.VisitNameCandidates(s.ctx, name, nil, func(n *graph.Node) error {
		// Native charges every exact-name candidate before kind and repo filters.
		count++
		if count > graph.ContractProjectionRowLimit {
			return graph.ErrContractProjectionLimit
		}
		if n.Kind != graph.KindConstant || repo != "" && !strings.HasPrefix(n.ID, prefix) && !strings.HasPrefix(n.FilePath, prefix) {
			return nil
		}
		row, err := s.view.ConstantValue(s.ctx, n.ID)
		if err != nil || row == nil {
			return err
		}
		sameFile := file != "" && n.FilePath == file
		values.Add(row.Value, sameFile)
		// A same-file value either wins there or conflicts with another
		// same-file value. A conflict also makes the repo-wide tier miss.
		s.sameFileDecided = s.sameFileDecided || sameFile && row.Value != ""
		return nil
	})
	if s.err != nil {
		return ""
	}
	value, _ := values.Value()
	return value
}

// finish runs after main. Collect only native DI records, without running
// the Spring linkage writer, and let the native join rewrite route IDs.
func (f *rebuildEarlyContractFacts) finish(ctx context.Context, view store_pebble.RebuildView, repo, workspace, project string) (rebuildEarlyContractIDs, error) {
	if err := view.VisitDIContractEdges(ctx, repo, func(e *graph.Edge) error {
		return f.addDI(e, repo, workspace, project)
	}); err != nil {
		return nil, err
	}
	if err := f.bindRouterHandlerIDs(ctx, view); err != nil {
		return nil, err
	}
	overlapFiles, err := joinRebuildRouterPrefixes(ctx, view, f.registry, repo, workspace, f.routers, f.budget)
	if err != nil {
		return nil, err
	}
	f.routerOverlapFiles = overlapFiles
	return f.finishIDs(ctx)
}

func (f *rebuildEarlyContractFacts) addDI(e *graph.Edge, repo, workspace, project string) error {
	b := f.budget
	c, ok, err := diContractFromEdgeChecked(e, func(token, binding, target string) error {
		return b.reserve("DI record", contracts.RebuildSum(192, uint64(len(token)),
			rebuildEarlyStringBytes(e.From, e.FilePath, binding, target, repo, workspace, project), contracts.RebuildMapBytes[string, any](2)))
	})
	if err != nil || !ok {
		return err
	}
	c.RepoPrefix, c.WorkspaceID, c.ProjectID = repo, workspace, project
	if err := f.registry.ReserveRebuildInsert(b.reserve, c); err != nil {
		return err
	}
	f.registry.Add(c)
	b.contracts++
	return nil
}

func (f *rebuildEarlyContractFacts) finishIDs(ctx context.Context) (rebuildEarlyContractIDs, error) {
	b := f.budget
	snapshot := contracts.RebuildCharge(b.reserve).Scope(b.release)
	defer snapshot.Close()
	all, err := f.registry.RebuildAll(snapshot.Reserve)
	if err != nil {
		return nil, err
	}
	start := b.used
	if err := b.reserve("ID map", contracts.RebuildMapBytes[string, string](0)); err != nil {
		return nil, err
	}
	ids := make(rebuildEarlyContractIDs)
	for _, c := range all {
		// contractGraphRows sorts by file path first within each ID.
		if prior, ok := ids[c.ID]; !ok || c.FilePath < prior {
			n := uint64(len(ids))
			var slots uint64
			if !ok {
				slots = contracts.RebuildMapBytes[string, string](n+1) - contracts.RebuildMapBytes[string, string](n)
			}
			// Go may replace the key header even for an existing key.
			if err := b.reserve("ID election", contracts.RebuildSum(slots, rebuildEarlyStringBytes(c.ID, c.FilePath))); err != nil {
				return nil, err
			}
			ids[strings.Clone(c.ID)] = strings.Clone(c.FilePath)
		}
	}
	if err := b.reserve("sorted ID vector", contracts.RebuildSize(uint64(len(ids)), 16)); err != nil {
		return nil, err
	}
	f.ordered = make([]string, 0, len(ids))
	for id := range ids {
		f.ordered = append(f.ordered, id)
	}
	slices.Sort(f.ordered)
	f.idBytes = b.used - start
	return ids, ctx.Err()
}

// bindRouterHandlerIDs replays the symbol moves that can change the native
// Registry.All doors for the router join. Body enrichment and bare type
// upgrades change schema metadata, not the router fields or registry keys.
func (f *rebuildEarlyContractFacts) bindRouterHandlerIDs(ctx context.Context, view store_pebble.RebuildView) error {
	// Freeze the representative tasks before changing any live bucket.
	pass := f.receipts.handlerPass()
	snapshot := contracts.RebuildCharge(f.budget.reserve).Scope(f.budget.release)
	defer snapshot.Close()
	all, err := f.registry.RebuildAll(snapshot.Reserve)
	if err != nil {
		return err
	}
	for _, task := range all {
		trail, fallback, _ := contracts.ProviderHandlerHints(task)
		if trail == "" && fallback == "" {
			continue
		}
		if err := f.bindRouterHandler(ctx, view, pass, task); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (f *rebuildEarlyContractFacts) bindRouterHandler(ctx context.Context, view store_pebble.RebuildView, pass *rebuildHandlerPass, task contracts.Contract) error {
	bucket := contracts.RebuildCharge(f.budget.reserve).Scope(f.budget.release)
	defer bucket.Close()
	items, err := f.registry.RebuildByID(bucket.Reserve, task.ID)
	if err != nil {
		return err
	}
	var routerBucket bool
	for _, c := range items {
		if contracts.RouterContractSource(c) {
			routerBucket = true
			break
		}
	}
	if !routerBucket {
		return nil
	}
	winner, err := pass.providerHandler(ctx, view, task)
	if err != nil {
		return err
	}
	if winner == nil || winner.ID == task.SymbolID {
		return nil
	}
	// Native moves the symbol only when it can read the handler source.
	// The early capture already checked every admitted receipt. The ID
	// move does not use a body range or any body-derived schema value.
	origin := f.receipts.census.originByGraphPath[winner.FilePath]
	if f.receipts.census.byPath[origin] == "" && !f.receipts.sizeSkippedContractSource(winner.FilePath) {
		return fmt.Errorf("%w: no admitted router handler source for %q", graph.ErrContractProjectionStale, winner.ID)
	}
	if err := f.budget.reserve("handler symbol", rebuildEarlyStringBytes(winner.ID)); err != nil {
		return err
	}
	if err := f.registry.ReserveRebuildReplace(f.budget.reserve, items); err != nil {
		return err
	}
	symbol := strings.Clone(winner.ID)
	for i, c := range items {
		if c.Role == contracts.RoleProvider && c.RepoPrefix == task.RepoPrefix && c.FilePath == task.FilePath &&
			c.SymbolID == task.SymbolID && c.Line == task.Line {
			items[i].SymbolID = symbol
		}
	}
	f.registry.ReplaceByID(task.ID, items)
	return nil
}
