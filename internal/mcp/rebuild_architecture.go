package mcp

import (
	"context"
	"errors"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/analysis"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/graphpath"
)

func (s *Server) handleRebuildArchitecture(ctx context.Context, req mcp.CallToolRequest, read *rebuildRead) (*mcp.CallToolResult, error) {
	snap := read.snapshot
	if err := snap.RequireStage(store_pebble.StageFileGraph); err != nil {
		return nil, err
	}
	level, errMsg := architectureResolution(req.GetString("resolution", ""))
	if errMsg != "" {
		return mcp.NewToolResultError(errMsg), nil
	}
	resolved, refusal := s.resolveScope(ctx, req, toolIntentForName(req.Params.Name))
	if refusal != nil {
		return refusal, nil
	}
	lease := read.checkout
	owner := lease.RepoPrefix
	session, bound := s.sessionScopeOptions(ctx)
	admitted := rebuildFileScopeAllows(queryOptionsForResolvedScope(resolved), lease) &&
		(!bound || rebuildFileScopeAllows(session, lease))
	sections := map[string]string{
		"summary":     "available",
		"contracts":   "pending",
		"relations":   "pending",
		"communities": "unsupported",
		"hotspots":    "unsupported",
		"processes":   "unsupported",
	}
	out := map[string]any{"sections": sections}

	var coverage []string
	var pending *store_pebble.ErrStagePending
	var links *store_pebble.ErrLinksNotAvailable
	relationsErr := snap.RequireRelationCoverageContext(ctx, nil, nil)
	if relationsErr != nil && !errors.As(relationsErr, &pending) && !errors.As(relationsErr, &links) {
		return nil, relationsErr
	}
	if links != nil {
		coverage = append(coverage, links.Error())
	}

	contractErr := snap.RequireStage(store_pebble.StageContracts)
	if contractErr == nil && admitted {
		_, contractErr = snap.ContractCoverageContext(ctx, contracts.ReadScope{RepoPrefixes: []string{owner}}, true)
	}
	switch {
	case contractErr == nil:
		var registry *contracts.Registry
		if admitted {
			var err error
			registry, err = contracts.LoadRegistryFromGraphChecked(ctx, snap, contracts.RegistryLoadOptions{RepoPrefix: owner})
			if err != nil {
				return nil, err
			}
		}
		sections["contracts"] = "available"
		out["contracts"] = architectureContracts(registry)
	case read.architectureContractsRequired:
		return nil, contractErr
	case errors.As(contractErr, &pending):
		// A later stage without a Contracts witness is still pending.
	case errors.Is(contractErr, contracts.ErrContractCoverageIncomplete):
		sections["contracts"] = "contract_coverage_incomplete"
		coverage = append(coverage, contracts.ErrContractCoverageIncomplete.Error())
	default:
		return nil, contractErr
	}

	switch {
	case links != nil:
		sections["relations"] = "links_not_available"
	case relationsErr == nil:
		sections["relations"] = sections["contracts"]
	}
	if level != "" {
		sections["hierarchy"] = sections["relations"]
		if level == analysis.LevelService {
			sections["hierarchy"] = "unsupported"
		}
	}
	multiRepo := s.rebuildWorkspaceHasOtherRepo(lease)
	if multiRepo {
		coverage = append(coverage, rebuildCountCrossRepoCoverage)
	}

	selected := &rebuildCountGraph{Reader: snap, ctx: ctx, byID: make(map[string]*graph.Node)}
	inScope := make(map[string]bool)
	pathPrefix := strings.TrimSpace(req.GetString("path_prefix", ""))
	if admitted {
		for n := range snap.NodesLightInScopeSeq([]string{owner}, nil) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			selected.nodes = append(selected.nodes, n)
			selected.byID[n.ID] = n
			if graphpath.HasPrefix(n.FilePath, pathPrefix) {
				inScope[n.ID] = true
			}
		}
	}
	summary := architectureSummary(selected.nodes, inScope, len(inScope), selected)
	out["summary"] = summary

	if sections["relations"] == "available" {
		// Entry point selection is path-scoped; degree is lease-wide, as in
		// the native path filter. Totals and hierarchy have both endpoints
		// in the narrowed scope. Only a whole lease keeps node-free edges.
		rollup := rebuildArchitectureRollup{Reader: selected}
		withHierarchy := sections["hierarchy"] == "available"
		wholeLease := pathPrefix == "" && !bound
		total := 0
		for _, n := range selected.nodes {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if !inScope[n.ID] {
				continue
			}
			if withHierarchy {
				rollup.nodes = append(rollup.nodes, n)
			}
			for _, e := range selected.GetOutEdges(n.ID) {
				if inScope[e.To] {
					total++
					if withHierarchy {
						rollup.edges = append(rollup.edges, e)
					}
				} else if wholeLease {
					total++
				}
			}
			if wholeLease {
				for _, e := range selected.GetInEdges(n.ID) {
					if selected.byID[e.From] == nil {
						total++ // Node-free source; not counted via outgoing adjacency.
					}
				}
			}
		}
		summary["total_edges"] = total
		out["entry_points"] = architectureEntryPoints(inScope, selected, max(req.GetInt("top_entry_points", 10), 1))
		if !multiRepo {
			out["cross_repo"] = []crossRepoRow{}
		}
		if withHierarchy {
			out["hierarchy"] = architectureHierarchy(&rollup, nil, level)
		}
	}
	if err := errors.Join(ctx.Err(), snap.ReadError()); err != nil {
		return nil, err
	}
	read.partial = sections["relations"] != "available" || sections["contracts"] != "available" || multiRepo
	read.coverage = strings.Join(coverage, "; ")
	return s.respondJSONOrTOON(ctx, req, out)
}

// Only BuildHierarchy uses this projection. The leaf and edge slices have
// already been narrowed to the requested path in the leased graph.
type rebuildArchitectureRollup struct {
	graph.Reader
	nodes []*graph.Node
	edges []*graph.Edge
}

func (g *rebuildArchitectureRollup) AllNodes() []*graph.Node { return g.nodes }
func (g *rebuildArchitectureRollup) AllEdges() []*graph.Edge { return g.edges }
