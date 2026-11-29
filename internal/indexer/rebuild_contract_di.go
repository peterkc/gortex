package indexer

import (
	"context"
	"reflect"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

// visitRebuildSpringBeanCalls captures the native contract-era Call effects.
// Keep these rows as a private delta until Contracts validates its Calls.
func visitRebuildSpringBeanCalls(ctx context.Context, b *store_pebble.BuildStore, repo string, yield func(bean, call *graph.Edge, methods store_pebble.SpringBeanMethods) error) error {
	return b.VisitSpringBeanConsumers(ctx, repo,
		func(e *graph.Edge) string {
			bean, _ := springBeanFromEdge(e)
			return bean.typeName
		},
		func(n *graph.Node) (string, map[string]struct{}) {
			params, _ := n.Meta["params_src"].(string)
			return enclosingClassID(n), javaIdentifierSet(params)
		},
		func(class string, e *graph.Edge, methods store_pebble.SpringBeanMethods) error {
			bean, _ := springBeanFromEdge(e)
			return yield(e, springBeanCall(class, bean), methods)
		})
}

// appendRebuildDIContracts reads the native DI input. The Spring Call delta
// does not change Provides or Consumes.
func (idx *Indexer) appendRebuildDIContracts(records *store_pebble.RebuildContractRecords) error {
	return records.AppendDIContracts(idx.repoPrefix, func(e *graph.Edge) (contracts.Contract, bool) {
		c, ok := diContractFromEdge(e)
		if ok {
			c.RepoPrefix, c.WorkspaceID, c.ProjectID = idx.repoPrefix, idx.workspaceID, idx.projectID
		}
		return c, ok
	})
}

// captureRebuildSpringBeanCalls keeps the first native bean for each pair.
// Any checked consumer method in that class proves the same Call payload.
func (r rebuildContractReceiptReader) captureRebuildSpringBeanCalls(ctx context.Context, b *store_pebble.BuildStore,
	records *store_pebble.RebuildContractRecords, yield func(store_pebble.RebuildContractBatch) error,
) error {
	view := b.RebuildView()
	var previousBean graph.EdgeIdentity
	var beanProved bool
	return visitRebuildSpringBeanCalls(ctx, b, r.idx.repoPrefix, func(bean, call *graph.Edge, methods store_pebble.SpringBeanMethods) error {
		first, err := records.FirstOutputEdge(call)
		if err != nil || !first {
			// Native ignores an incumbent. Relations owns it, even if its
			// later D72 prune removes it before Contracts.
			return err
		}
		if identity := graph.EdgeIdentityFor(bean); identity != previousBean {
			previousBean = identity
			beanProved, err = r.proveSpringBeanEdge(ctx, view, bean)
			if err != nil {
				return err
			}
		}
		keep := beanProved
		if keep {
			keep, err = methods(func(method string) (bool, error) {
				return r.proveSpringBeanConsumer(ctx, view, method, call)
			})
			if err != nil {
				return err
			}
		}
		if !keep {
			c, _ := diContractFromEdge(bean)
			c = r.scopedRawContract(c)
			return yield(store_pebble.RebuildContractBatch{Omitted: []store_pebble.RebuildContractOmission{
				store_pebble.RebuildContractEdgeOmission(c.RepoPrefix, c.Type, c.ID, call),
			}})
		}
		return yield(store_pebble.RebuildContractBatch{Edges: []*graph.Edge{call}})
	})
}

// The DI projection includes the native bean Call's target, token and site.
// The elected DI contract and unused Provides payload cannot change that Call.
func (r rebuildContractReceiptReader) proveSpringBeanEdge(ctx context.Context, view store_pebble.RebuildView, bean *graph.Edge) (bool, error) {
	factory, err := view.Node(ctx, bean.To)
	if err != nil || factory == nil || r.extractorOf(bean.FilePath) == "" {
		return false, err
	}
	base, _, err := r.forGraphPath(ctx, bean.FilePath)
	if err != nil {
		return false, err
	}
	live, _ := diContractFromEdge(bean)
	for _, e := range base.Edges {
		if raw, ok := diContractFromEdge(e); ok && reflect.DeepEqual(raw, live) {
			return true, nil
		}
	}
	return false, nil
}

func (r rebuildContractReceiptReader) proveSpringBeanConsumer(ctx context.Context, view store_pebble.RebuildView, methodID string, call *graph.Edge) (bool, error) {
	method, err := view.Node(ctx, methodID)
	if err != nil || method == nil || r.extractorOf(method.FilePath) != "java" {
		return false, err
	}
	base, raw, err := r.springRawDeclaration(ctx, method)
	if err != nil || raw == nil {
		return false, err
	}
	rawParams, _ := raw.Meta["params_src"].(string)
	liveParams, _ := method.Meta["params_src"].(string)
	if rawParams != liveParams || enclosingClassID(raw) != call.From {
		return false, nil
	}
	class, err := view.Node(ctx, call.From)
	if err != nil || class == nil || class.FilePath != method.FilePath || (class.Kind != graph.KindType && class.Kind != graph.KindInterface) {
		return false, err
	}
	return class.RepoPrefix == method.RepoPrefix && springRawNode(base, class) != nil, nil
}
