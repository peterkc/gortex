package mcp

import (
	"context"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/query"
)

// usageNodesScan follows Native's direct, delegate, then newly introduced
// candidate-node order. The only retained duplicates set is candidate-sized.
type usageNodesScan func(func(*graph.Node) error) error

func appendUsageCandidateNodes(nodes usageNodesScan, extra []*graph.Node) usageNodesScan {
	if len(extra) == 0 {
		return nodes
	}
	return func(yield func(*graph.Node) error) error {
		already := make(map[string]bool, len(extra))
		for _, n := range extra {
			already[n.ID] = false
		}
		if err := nodes(func(n *graph.Node) error {
			if _, tracked := already[n.ID]; tracked {
				already[n.ID] = true
			}
			return yield(n)
		}); err != nil {
			return err
		}
		for _, n := range extra {
			if !already[n.ID] {
				if err := yield(n); err != nil {
					return err
				}
			}
		}
		return nil
	}
}

// Node membership after suppression and flavor requires incident rows, not
// just the From endpoint of the final page. Replay rows against bounded windows.
func pruneUsageNodes(ctx context.Context, nodes usageNodesScan, rows rebuildUsageScan, keepID string) usageNodesScan {
	return func(yield func(*graph.Node) error) error {
		const window = 256
		pending := make([]*graph.Node, 0, window)
		keep := make(map[string]bool, window)
		flush := func() error {
			if len(pending) == 0 {
				return nil
			}
			if err := rows(func(e *graph.Edge, _ *graph.Node) error {
				if _, ok := keep[e.From]; ok {
					keep[e.From] = true
				}
				if _, ok := keep[e.To]; ok {
					keep[e.To] = true
				}
				return ctx.Err()
			}); err != nil {
				return err
			}
			for _, n := range pending {
				if keep[n.ID] {
					if err := yield(n); err != nil {
						return err
					}
				}
			}
			clear(keep)
			clear(pending)
			pending = pending[:0]
			return nil
		}
		if err := nodes(func(n *graph.Node) error {
			pending = append(pending, n)
			keep[n.ID] = n.ID == keepID
			if len(pending) == window {
				return flush()
			}
			return ctx.Err()
		}); err != nil {
			return err
		}
		return flush()
	}
}

func (w *rebuildUsageAliasWalk) annotateRows(req mcp.CallToolRequest, bound rebuildUsageScan, candidates query.NameOnlyCandidates) rebuildUsageScan {
	contextFilter := strings.ToLower(strings.TrimSpace(req.GetString("context", "")))
	returnFilter := strings.ToLower(strings.TrimSpace(req.GetString("return_usage", "")))
	flavors := splitFlavors(req.GetString("flavor", ""))
	return func(yield func(*graph.Edge, *graph.Node) error) error {
		annotate := func(e *graph.Edge, from *graph.Node) error {
			var kind graph.NodeKind
			if from != nil {
				kind = from.Kind
			}
			edge := *e
			enrichUsageEdge(&edge)
			edge.Context = graph.RefContextOf(&edge, kind)
			edge.ReturnUsage = graph.ReturnUsageOf(&edge)
			if contextFilter != "" && contextFilter != edge.Context || returnFilter != "" && returnFilter != edge.ReturnUsage {
				return w.ctx.Err()
			}
			if len(flavors) != 0 {
				tf, uc := usageFromFlavor(w, edge.From, from)
				if w.err != nil || !flavorMatchesResolved(tf, uc, flavors) {
					return w.err
				}
			}
			return yield(&edge, from)
		}
		if err := bound(annotate); err != nil {
			return err
		}
		for _, e := range candidates.Edges {
			from := w.GetNode(e.From)
			if w.err != nil {
				return w.err
			}
			if err := annotate(e, from); err != nil {
				return err
			}
		}
		return w.ctx.Err()
	}
}
