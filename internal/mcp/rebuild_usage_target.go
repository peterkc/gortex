package mcp

import (
	"context"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// The direct leg is always first, as in Native. The second leg is present
// only for a checked re-export node with a distinct terminal binding.
type rebuildUsageTargets struct {
	direct, delegate *graph.Node
}

func (r rebuildCallerRows) usageTargets(ctx context.Context, requested string) (rebuildUsageTargets, error) {
	walk := rebuildUsageAliasWalk{ctx: ctx, rows: r}
	ids := r.read.relationTargetIDs(requested)
	for _, id := range ids {
		direct := walk.GetNode(id)
		if walk.err != nil {
			return rebuildUsageTargets{}, walk.err
		}
		if direct != nil {
			result := rebuildUsageTargets{direct: direct}
			if isReExportNode(direct) {
				if canonical := walk.nodeCanonical(id, 0); canonical != nil && canonical.ID != id {
					result.delegate = canonical
				}
			}
			return result, walk.err
		}
	}
	// Native uses the file's relative barrel binding only when no exact node
	// matches. The fallback is another checked path, not a resolver call.
	for _, id := range ids {
		if direct := walk.fileCanonical(id, 0); direct != nil || walk.err != nil {
			return rebuildUsageTargets{direct: direct}, walk.err
		}
	}
	return rebuildUsageTargets{}, nil
}

type rebuildUsageAliasWalk struct {
	ctx  context.Context
	rows rebuildCallerRows
	err  error
}

func (w *rebuildUsageAliasWalk) GetNode(id string) *graph.Node {
	if w.err != nil {
		return nil
	}
	n, err := w.rows.read.snapshot.GetNodeContext(w.ctx, id)
	w.err = err
	if n == nil || n.RepoPrefix != w.rows.read.checkout.RepoPrefix {
		return nil
	}
	return n
}

// Visit a single checked outgoing prefix. Stop as soon as Native's first
// matching branch wins; D61 breaks equal line ties in stored key order.
func (w *rebuildUsageAliasWalk) first(from string, follow func(*graph.Edge) *graph.Node) *graph.Node {
	if w.err != nil {
		return nil
	}
	var node *graph.Node
	w.err = w.rows.read.snapshot.ScanProfileAdjacencyContext(w.ctx, from, graph.DirectionForward, nil, nil, func(e *graph.Edge, _ [16]byte) (bool, error) {
		if e.Kind != graph.EdgeReExports {
			return true, nil
		}
		node = follow(e)
		return node == nil && w.err == nil, w.err
	})
	return node
}

func (w *rebuildUsageAliasWalk) nodeCanonical(id string, depth int) *graph.Node {
	if depth > maxReExportChainDepth {
		return nil
	}
	return w.first(id, func(e *graph.Edge) *graph.Node {
		if e.To == "" || e.To == id || graph.IsUnresolvedTarget(e.To) {
			return nil
		}
		n := w.GetNode(e.To)
		if isReExportNode(n) {
			if canonical := w.nodeCanonical(n.ID, depth+1); canonical != nil {
				return canonical
			}
		}
		return n
	})
}

func (w *rebuildUsageAliasWalk) fileCanonical(id string, depth int) *graph.Node {
	file, name, ok := splitBarrelID(id)
	if !ok || depth > maxReExportChainDepth || !hasJSTSExt(file) || w.GetNode(file) == nil {
		return nil
	}
	return w.first(file, func(e *graph.Edge) *graph.Node {
		spec, original := parseReExportTarget(e.To)
		if spec == "" || !strings.HasPrefix(spec, ".") {
			return nil
		}
		if original == "" {
			if e.Alias != "" {
				return nil
			}
			original = name
		} else if alias := e.Alias; (alias != "" && alias != name) || (alias == "" && original != name) {
			return nil
		}
		other := probeRelativeModuleFile(w, file, spec)
		if other == "" {
			return nil
		}
		other += "::" + original
		if n := w.GetNode(other); n != nil {
			return n
		}
		return w.fileCanonical(other, depth+1)
	})
}
