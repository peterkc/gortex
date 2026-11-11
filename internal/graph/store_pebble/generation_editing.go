package store_pebble

import (
	"context"

	"github.com/zzet/gortex/internal/graph"
)

type editingScopeKey struct{}
type editingReadScope struct {
	core   *baseCore
	rows   baseRows
	budget int
	err    error
	parent *editingReadScope
	active bool
}
type editingRows struct {
	ctx   context.Context
	scope *editingReadScope
	known map[string]bool
	nodes map[string]*graph.Node
}

func (s *store) WithFileEditingContextReader(ctx context.Context, fn func(context.Context, graph.FileEditingContextRows) error) error {
	if ctx == nil || s.IsNilGenerationHandle() || fn == nil {
		return graph.ErrFileEditingContextUnsupported
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	before := s.generation.revision.Load()
	head, _ := ctx.Value(editingScopeKey{}).(*editingReadScope)
	scope := head
	for scope != nil && scope.core != s.baseCore {
		scope = scope.parent
	}
	run := func(scope *editingReadScope) error {
		if !scope.active {
			return graph.ErrFileEditingContextUnsupported
		}
		rows := &editingRows{ctx: ctx, scope: scope, known: map[string]bool{}, nodes: map[string]*graph.Node{}}
		if err := fn(ctx, rows); err != nil {
			return err
		}
		if scope.err != nil {
			return scope.err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if before != s.generation.revision.Load() {
			return graph.ErrContractProjectionStale
		}
		return nil
	}
	if scope != nil {
		return run(scope)
	}
	return s.checkedRead(ctx, func(r baseRows) error {
		scope = &editingReadScope{core: s.baseCore, rows: r, budget: graph.ContractProjectionRowLimit, parent: head, active: true}
		defer func() { scope.active = false }()
		ctx = context.WithValue(ctx, editingScopeKey{}, scope)
		return run(scope)
	})
}
func (r *editingRows) available() bool {
	if !r.scope.active {
		r.scope.err = graph.ErrFileEditingContextUnsupported
	}
	if err := r.ctx.Err(); err != nil {
		r.scope.err = err
	}
	return r.scope.err == nil
}
func (r *editingRows) GetNodesByIDs(ids []string) map[string]*graph.Node {
	if !r.available() {
		return nil
	}
	out := map[string]*graph.Node{}
	for _, id := range uniqueStrings(ids) {
		if !r.known[id] {
			n, err := r.scope.rows.nodeByID(id)
			if err != nil {
				r.scope.err = err
				return nil
			}
			if n != nil {
				if err = projectionCharge(&r.scope.budget); err != nil {
					r.scope.err = err
					return nil
				}
				r.nodes[id] = n
			}
			r.known[id] = true
		}
		if n := r.nodes[id]; n != nil {
			out[id] = n
		}
	}
	return out
}
func (r *editingRows) GetNode(id string) *graph.Node { return r.GetNodesByIDs([]string{id})[id] }
func (r *editingRows) GetFileNodes(path string) []*graph.Node {
	if !r.available() {
		return nil
	}
	p, err := r.scope.rows.nodePrefix('P', path)
	if err != nil {
		r.scope.err = err
		return nil
	}
	var out []*graph.Node
	err = r.scope.rows.projectionNodes(r.ctx, p, &r.scope.budget, func(n *graph.Node) { out = append(out, n); r.nodes[n.ID] = n; r.known[n.ID] = true })
	if err != nil {
		r.scope.err = err
		return nil
	}
	return out
}
func (r *editingRows) edges(direction byte, ids []string) map[string][]*graph.Edge {
	if !r.available() {
		return nil
	}
	out := map[string][]*graph.Edge{}
	for _, id := range uniqueStrings(ids) {
		p, err := r.scope.rows.edgePrefix(direction, id)
		if err != nil {
			r.scope.err = err
			return nil
		}
		err = r.scope.rows.visitEdgeLocals(p, func(eid uint64) (bool, error) {
			if err := r.ctx.Err(); err != nil {
				return false, err
			}
			if err := projectionCharge(&r.scope.budget); err != nil {
				return false, err
			}
			e, err := r.scope.rows.edge(eid)
			if err == nil {
				out[id] = append(out[id], e)
			}
			return err == nil, err
		})
		if err != nil {
			r.scope.err = err
			return nil
		}
	}
	return out
}
func (r *editingRows) GetOutEdges(id string) []*graph.Edge {
	return r.GetOutEdgesByNodeIDs([]string{id})[id]
}
func (r *editingRows) GetOutEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	return r.edges('O', ids)
}
func (r *editingRows) GetInEdgesByNodeIDs(ids []string) map[string][]*graph.Edge {
	return r.edges('I', ids)
}
