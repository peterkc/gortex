// W3 supported K3 private queries. Disposable Product export only.
package store_pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"os"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
)

func (b *BuildStore) W3K3SupportedPrivate(ctx context.Context, cut string) error {
	if os.Getenv("W3_PRODUCT_CHILD") != "1" || os.Getenv("W3_SCOPE") != "supported" ||
		(cut != "pre-framework-1" && cut != "post-frameworks") {
		return nil
	}
	return W3ProductRows("k3-"+cut+"-queries.ndjson", false, func(enc *json.Encoder) error {
		return b.w3K3PrivateQueries(ctx, func(tag, key string, value any) error {
			return enc.Encode([]any{tag, key, value})
		})
	})
}

func (b *BuildStore) w3K3PrivateQueries(ctx context.Context, emit func(string, string, any) error) error {
	v := b.RebuildView()
	cohort := make(map[string]string)
	paths := make(map[string]bool)
	stats := graph.GraphStats{ByKind: make(map[string]int), ByLanguage: make(map[string]int)}
	if err := v.VisitNodes(ctx, func(n *graph.Node) error {
		stats.TotalNodes++
		stats.ByKind[string(n.Kind)]++
		if n.Language != "" {
			stats.ByLanguage[n.Language]++
		}
		if n.Kind == graph.KindContract {
			cohort[n.ID] = n.FilePath
			paths[n.FilePath] = true
		}
		return nil
	}); err != nil {
		return err
	}
	for id := range cohort {
		n, err := v.Node(ctx, id)
		if err != nil {
			return err
		}
		want, err := encodeNode(&graph.Node{ID: id, Name: id, FilePath: cohort[id], Kind: graph.KindContract, Language: "contract"})
		if err != nil {
			return err
		}
		if err := v.read(ctx, func(snap *pebble.Snapshot) error {
			raw, err := pendingGet(snap, pendingNodeKey(id), copyValue)
			if err != nil {
				return err
			}
			if !bytes.Equal(raw, want) {
				return invalid("W3 K3 overlay primary codec bytes")
			}
			return nil
		}); err != nil {
			return err
		}
		if err := emit("point", id, n); err != nil {
			return err
		}
		var names []*graph.Node
		if err := v.VisitNameCandidates(ctx, id, nil, func(n *graph.Node) error {
			names = append(names, n)
			return nil
		}); err != nil {
			return err
		}
		if err := emit("name", id, names); err != nil {
			return err
		}
		for _, side := range []struct {
			name string
			kind byte
		}{{"in", edgeIn}, {"out", edgeOut}} {
			var result []any
			prefix := keyStrings([]byte{familyEdge, side.kind}, id)
			if err := v.visit(ctx, prefix, func(snap *pebble.Snapshot, r row) error {
				key, val := r.key, r.value
				if side.kind == edgeIn {
					key = r.value
					var err error
					val, err = pendingGet(snap, key, copyValue)
					if err != nil {
						return err
					}
					if val == nil {
						return invalid("W3 K3 reverse query lost edge")
					}
				}
				e, err := decodeEdge(val)
				if err != nil {
					return err
				}
				if !bytes.Equal(key, pendingEdgeKey(e)) ||
					(side.kind == edgeIn && (!bytes.Equal(r.key, pendingReverseKey(e, key)) || e.To != id)) ||
					(side.kind == edgeOut && e.From != id) {
					return invalid("W3 K3 private adjacency identity")
				}
				result = append(result, []any{w3EdgeKey(e), w3ProductEdgeValue(e)})
				return nil
			}); err != nil {
				return err
			}
			if err := emit(side.name, id, result); err != nil {
				return err
			}
		}
	}
	for path := range paths {
		nodes, err := v.w3K3IndexedNodes(ctx, familyFile, path, "")
		if err != nil {
			return err
		}
		if err := emit("file", path, nodes); err != nil {
			return err
		}
	}
	nodes, err := v.w3K3IndexedNodes(ctx, familyRepo, "", "contract")
	if err != nil {
		return err
	}
	if err := emit("repo-language", "", nodes); err != nil {
		return err
	}
	if err := v.VisitEdges(ctx, func(_ *graph.Edge) error { stats.TotalEdges++; return nil }); err != nil {
		return err
	}
	if err := emit("stats", "", stats); err != nil { return err }
	n, err := v.Node(ctx, "w3-k3-negative::never-admitted")
	if err != nil { return err }
	if err := emit("missing", "w3-k3-negative::never-admitted", n); err != nil { return err }
	return emit("complete", "", map[string]int{"ids": len(cohort), "paths": len(paths)})
}

func (v RebuildView) w3K3IndexedNodes(ctx context.Context, family byte, scope, language string) ([]*graph.Node, error) {
	var nodes []*graph.Node
	prefix := keyStrings([]byte{family}, scope)
	err := v.visit(ctx, prefix, func(snap *pebble.Snapshot, r row) error {
		id := string(r.value)
		n, err := pendingGet(snap, pendingNodeKey(id), decodeNode)
		if err != nil { return err }
		if n == nil || n.ID != id || !bytes.Equal(r.key, keyStrings([]byte{family}, scope, id)) ||
			(family == familyFile && n.FilePath != scope) || (family == familyRepo && n.RepoPrefix != scope) {
			return invalid("W3 K3 private node index identity")
		}
		if language == "" || n.Language == language { nodes = append(nodes, n) }
		return nil
	})
	return nodes, err
}
