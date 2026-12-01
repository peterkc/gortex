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
	repo, workspace string, available map[string]contracts.RouterFacts,
) ([]string, error) {
	if w3K3ProductEnabled() {
		buckets:=make(map[string][]contracts.Contract)
		for _, c := range reg.All() { buckets[c.ID]=reg.ByID(c.ID) }
		if err:=w3K3ProductEvidence("mount-before", "all", map[string]any{"enabled":routerPrefixScanEnabled(reg),"records":reg.All(),"buckets":buckets}); err!=nil { return nil,err }
	}
	if !routerPrefixScanEnabled(reg) {
		if err:=w3K3ProductEvidence("mount-cohort", "all", map[string]any{"scan":false,"selected":map[string]contracts.RouterFacts{},"missing":[]string{}}); err!=nil { return nil,err }
		return nil, nil
	}
	selected := make(map[string]contracts.RouterFacts)
	for _, c := range reg.All() {
		if contracts.RouterContractSource(c) {
			if f, ok := available[c.FilePath]; ok {
				selected[c.FilePath] = f
			}
		}
	}
	var missingCensus []string
	var scanFiles []string
	var scan bool
	if err := view.VisitFileIdentities(ctx, func(path, language, nodeRepo, nodeWorkspace string) error {
		if nodeRepo != repo || workspace != "" && nodeWorkspace != workspace ||
			!contracts.RouterFileCensus(strings.ToLower(path), strings.ToLower(language)) {
			return nil
		}
		scan = true
		if w3K3ProductEnabled() { scanFiles=append(scanFiles,path) }
		if f, ok := available[path]; ok {
			selected[path] = f
		} else {
			missingCensus = append(missingCensus, path)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if err:=w3K3ProductEvidence("mount-cohort", "all", map[string]any{"scan":scan,"scan_files":scanFiles,"selected":selected,"missing":missingCensus}); err!=nil { return nil,err }
	if !scan {
		return nil, nil
	}
	overlapFiles, missing := contracts.JoinRebuildRouterPrefixFacts(reg, selected, missingCensus)
	if missing != "" {
		return nil, fmt.Errorf("%w: %q", errRebuildRouterFactsMissing, missing)
	}
	return overlapFiles, ctx.Err()
}
