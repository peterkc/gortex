package indexer

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

var errRebuildRouterFactsMissing = errors.New("rebuild router facts are missing")

// joinRebuildRouterPrefixes reuses the native rewrite over the same file
// census. available contains only checked answers, including proved-empty
// answers. A selected file with no answer is not a proved-empty mount.
func joinRebuildRouterPrefixes(ctx context.Context, view store_pebble.RebuildView, reg *contracts.Registry,
	repo, workspace string, available map[string]contracts.RouterFacts, budget *rebuildEarlyBudget,
) ([]string, error) {
	work := contracts.RebuildCharge(budget.reserve).Scope(budget.release)
	defer work.Close()
	all, err := reg.RebuildAll(work.Reserve)
	if err != nil || !routerPrefixScanEnabledFor(all) {
		return nil, err
	}
	if err := work.Reserve("selected router facts", contracts.RebuildMapBytes[string, contracts.RouterFacts](uint64(len(available)))); err != nil {
		return nil, err
	}
	selected := make(map[string]contracts.RouterFacts)
	for _, c := range all {
		if contracts.RouterContractSource(c) {
			if f, ok := available[c.FilePath]; ok {
				selected[c.FilePath] = f
			}
		}
	}
	var missingCensus []string
	var scan bool
	if err := view.VisitFileIdentities(ctx, func(path, language, nodeRepo, nodeWorkspace string) error {
		if nodeRepo != repo || workspace != "" && nodeWorkspace != workspace {
			return nil
		}
		casing := contracts.RebuildSize(8, rebuildEarlyStringBytes(path, language))
		if err := budget.reserve("router census casing", casing); err != nil {
			return err
		}
		eligible := contracts.RouterFileCensus(strings.ToLower(path), strings.ToLower(language))
		budget.release(casing)
		if !eligible {
			return nil
		}
		scan = true
		if f, ok := available[path]; ok {
			if err := work.Reserve("selected router path", rebuildEarlyStringBytes(path)); err != nil {
				return err
			}
			selected[path] = f
		} else {
			if err := work.Reserve("missing router census", contracts.RebuildSum(contracts.RebuildAppendBytes[string](1), rebuildEarlyStringBytes(path))); err != nil {
				return err
			}
			missingCensus = append(missingCensus, path)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if !scan {
		return nil, nil
	}
	overlapFiles, missing, err := contracts.JoinRebuildRouterPrefixFactsChecked(reg, all, selected, missingCensus, budget.reserve, budget.release)
	if err != nil {
		return nil, err
	}
	if missing != "" {
		return nil, fmt.Errorf("%w: %q", errRebuildRouterFactsMissing, missing)
	}
	return overlapFiles, ctx.Err()
}
