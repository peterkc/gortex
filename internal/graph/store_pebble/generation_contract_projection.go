package store_pebble

import (
	"context"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func newContractProjection() graph.ContractFileProjection {
	return graph.ContractFileProjection{FileNodes: map[string][]*graph.Node{}, Targets: map[string]*graph.Node{}, SourceNodes: map[string]*graph.Node{}}
}
func projectionCharge(budget *int) error {
	if *budget == 0 {
		return graph.ErrContractProjectionLimit
	}
	*budget--
	return nil
}
func (r baseRows) projectionNodes(ctx context.Context, prefix []byte, budget *int, yield func(*graph.Node)) error {
	return r.visitNodeLocals(prefix, func(local uint64) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if err := projectionCharge(budget); err != nil {
			return false, err
		}
		n, err := r.node(local)
		if err == nil {
			yield(n)
		}
		return err == nil, err
	})
}
func (r baseRows) projectionOwnerRows(ctx context.Context, prefix []byte, budget *int, yield func(graph.RepoEdgeRow)) error {
	return r.visitEdgeLocals(prefix, func(eid uint64) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		summary, err := r.edgeSummary(eid)
		if err != nil {
			return false, err
		}
		if !contractOwnerKind(summary.Kind) {
			return true, nil
		}
		if err := projectionCharge(budget); err != nil {
			return false, err
		}
		e, err := r.edge(eid)
		if err != nil {
			return false, err
		}
		local, err := r.nodeLocal(e.From)
		if err != nil {
			return false, err
		}
		repo := ""
		if local != 0 {
			n, err := r.nodeSummary(local)
			if err != nil {
				return false, err
			}
			repo = n.RepoPrefix
		}
		yield(graph.RepoEdgeRow{RepoPrefix: repo, Edge: e})
		return true, nil
	})
}
func (s *store) LayerContractFileNodesContext(ctx context.Context, _ string, paths []string) (map[string][]*graph.Node, error) {
	out := map[string][]*graph.Node{}
	err := s.checkedRead(ctx, func(r baseRows) error {
		budget := graph.ContractProjectionRowLimit
		for _, path := range uniqueStrings(paths) {
			p, err := r.nodePrefix('P', path)
			if err != nil {
				return err
			}
			if err = r.projectionNodes(ctx, p, &budget, func(n *graph.Node) { out[n.FilePath] = append(out[n.FilePath], n) }); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
func (s *store) LayerContractFileProjectionContext(ctx context.Context, _ string, paths []string) (graph.ContractFileProjection, error) {
	out := newContractProjection()
	err := s.checkedRead(ctx, func(r baseRows) error {
		budget := graph.ContractProjectionRowLimit
		for _, path := range uniqueStrings(paths) {
			p, err := r.nodePrefix('P', path)
			if err != nil {
				return err
			}
			if err = r.projectionNodes(ctx, p, &budget, func(n *graph.Node) {
				out.FileNodes[n.FilePath] = append(out.FileNodes[n.FilePath], n)
				if n.Kind == graph.KindContract {
					out.ScalarNodes = append(out.ScalarNodes, n)
				}
			}); err != nil {
				return err
			}
			ep, err := r.fileEdgePrefix(path)
			if err != nil {
				return err
			}
			if err = r.projectionOwnerRows(ctx, ep, &budget, func(row graph.RepoEdgeRow) { out.OwnerRows = append(out.OwnerRows, row) }); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return graph.ContractFileProjection{}, err
	}
	return out, nil
}
func (s *store) LayerContractIDProjectionContext(ctx context.Context, ids []string) (graph.ContractFileProjection, error) {
	out := newContractProjection()
	err := s.checkedRead(ctx, func(r baseRows) error {
		budget := graph.ContractProjectionRowLimit
		for _, id := range uniqueStrings(ids) {
			if err := ctx.Err(); err != nil {
				return err
			}
			n, err := r.nodeByID(id)
			if err != nil {
				return err
			}
			if n != nil {
				if err := projectionCharge(&budget); err != nil {
					return err
				}
				out.SourceNodes[id] = n
				if n.Kind == graph.KindContract {
					out.Targets[id] = n
				}
			}
			for _, direction := range []byte{'I', 'O'} {
				p, err := r.edgePrefix(direction, id)
				if err != nil {
					return err
				}
				if err = r.projectionOwnerRows(ctx, p, &budget, func(row graph.RepoEdgeRow) {
					if direction == 'I' {
						out.OwnerRows = append(out.OwnerRows, row)
					} else {
						out.OutgoingOwnerRows = append(out.OutgoingOwnerRows, row)
					}
				}); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return graph.ContractFileProjection{}, err
	}
	return out, nil
}
func (s *store) LayerContractRepoOwnerProjectionContext(ctx context.Context, repo string) (graph.ContractFileProjection, error) {
	return s.contractRepoProjection(ctx, repo, false)
}
func (s *store) LayerContractRepoProjectionContext(ctx context.Context, repo string) (graph.ContractFileProjection, error) {
	return s.contractRepoProjection(ctx, repo, true)
}
func (s *store) contractRepoProjection(ctx context.Context, repo string, scalars bool) (graph.ContractFileProjection, error) {
	out := newContractProjection()
	err := s.checkedRead(ctx, func(r baseRows) error {
		budget := graph.ContractProjectionRowLimit
		p, err := r.nodePrefix('R', repo)
		if err != nil {
			return err
		}
		if err = r.visitNodeLocals(p, func(local uint64) (bool, error) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			n, err := r.nodeSummary(local)
			if err != nil {
				return false, err
			}
			if n.Kind != graph.KindContract {
				return true, nil
			}
			if err := projectionCharge(&budget); err != nil {
				return false, err
			}
			if scalars {
				n, err = r.node(local)
			} else {
				n = &graph.Node{ID: n.ID, Kind: graph.KindContract, FilePath: n.FilePath, RepoPrefix: repo}
			}
			if err == nil {
				out.ScalarNodes = append(out.ScalarNodes, n)
			}
			return err == nil, err
		}); err != nil {
			return err
		}
		for _, kind := range []graph.EdgeKind{graph.EdgeProvides, graph.EdgeConsumes, graph.EdgeHandlesRoute} {
			k, err := r.dictID(string(kind))
			if err != nil {
				return err
			}
			if k == 0 {
				continue
			}
			if err = r.visitEdgeLocals(numberKey('k', k), func(eid uint64) (bool, error) {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				e, err := r.edgeSummary(eid)
				if err != nil {
					return false, err
				}
				local, err := r.nodeLocal(e.From)
				if err != nil {
					return false, err
				}
				owner := ""
				if local != 0 {
					n, err := r.nodeSummary(local)
					if err != nil {
						return false, err
					}
					if n.RepoPrefix != repo {
						return true, nil
					}
					owner = n.RepoPrefix
				}
				if err := projectionCharge(&budget); err != nil {
					return false, err
				}
				e, err = r.edge(eid)
				if err != nil {
					return false, err
				}
				if explicit, ok := e.Meta["contract_owner_repo_prefix"].(string); ok {
					if explicit != repo {
						return true, nil
					}
					owner = explicit
				}
				out.OwnerRows = append(out.OwnerRows, graph.RepoEdgeRow{RepoPrefix: owner, Edge: e})
				return true, nil
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return graph.ContractFileProjection{}, err
	}
	return out, nil
}
func (s *store) ContractSeedEdgesContext(ctx context.Context, repo string) ([]*graph.Edge, error) {
	var out []*graph.Edge
	err := s.checkedRead(ctx, func(r baseRows) error {
		id, err := r.dictID(repo)
		if err != nil || id == 0 {
			return err
		}
		return r.visitEdgeLocals(numberKey('r', id), func(eid uint64) (bool, error) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			e, err := r.edgeSummary(eid)
			if err != nil {
				return false, err
			}
			if e.Kind != graph.EdgeProvides && e.Kind != graph.EdgeConsumes {
				return true, nil
			}
			e, err = r.edge(eid)
			if err == nil {
				out = append(out, e)
			}
			return err == nil, err
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
func (s *store) ContractSeedNodesContext(ctx context.Context, repo string) ([]*graph.Node, error) {
	var out []*graph.Node
	err := s.checkedRead(ctx, func(r baseRows) error {
		p, err := r.nodePrefix('R', repo)
		if err != nil {
			return err
		}
		return r.visitNodeLocals(p, func(local uint64) (bool, error) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			n, err := r.nodeSummary(local)
			if err != nil {
				return false, err
			}
			if n.Kind != graph.KindField && n.Kind != graph.KindType && n.Kind != graph.KindInterface && n.Kind != graph.KindMethod {
				return true, nil
			}
			n, err = r.node(local)
			if err != nil {
				return false, err
			}
			_, spring := n.Meta["spring_config_keys"]
			if spring || n.Kind == graph.KindMethod && n.Language == "java" {
				if len(out) == graph.ContractProjectionRowLimit {
					return false, graph.ErrContractProjectionLimit
				}
				out = append(out, n)
			}
			return true, nil
		})
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b *graph.Node) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}
func (s *store) CaptureContractProjectionClock(ctx context.Context) (storage.ContractProjectionCursor, error) {
	var out storage.ContractProjectionCursor
	err := s.checkedRead(ctx, func(baseRows) error {
		out = storage.NewContractProjectionCursor(s.identity.id, s.generation.revision.Load(), 0, 0, 0, s.ViewGeneration())
		return nil
	})
	return out, err
}
func (s *store) VisitContractBoundaryReceiptsContext(ctx context.Context, repo, actor string, files []string, visit func(graph.ContractBoundaryReceipt) error) error {
	return s.checkedRead(ctx, func(r baseRows) error {
		if visit == nil || len(files) > contractReceiptKeyLimit {
			return storage.ErrCatalogInvalidValue
		}
		for _, file := range files {
			if file == "" {
				return storage.ErrCatalogInvalidValue
			}
		}
		ordered := slices.Clone(files)
		slices.Sort(ordered)
		for _, file := range slices.Compact(ordered) {
			if err := ctx.Err(); err != nil {
				return err
			}
			row, found, err := sidecarValue[graph.ContractBoundaryReceipt](r, sidecarKey(contractReceiptNS, repo, actor, file))
			if err != nil {
				return err
			}
			if found {
				if err = visit(row); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

var _ graph.OverlayLayerContractRepoProjectionReader = (*store)(nil)
var _ graph.OverlayLayerContractRepoOwnerProjectionReader = (*store)(nil)

func (s *store) ContractRepoOwnerProjectionSource() any { return s }
