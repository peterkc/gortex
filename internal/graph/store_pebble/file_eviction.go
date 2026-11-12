package store_pebble

import "github.com/zzet/gortex/internal/graph"

func contractOwnerKind(kind graph.EdgeKind) bool {
	return kind == graph.EdgeProvides || kind == graph.EdgeConsumes || kind == graph.EdgeHandlesRoute
}

// fileEvictionNodes follows only the original node frontier and its ownership
// targets. An edge's recording file alone does not put it in that frontier.
func (w *baseWrite) fileEvictionNodes(paths map[string]bool, original map[uint64]*graph.Node, removedEdges map[uint64]*graph.Edge) (map[uint64]*graph.Node, error) {
	doomed := make(map[uint64]*graph.Node)
	touched := make(map[uint64]*graph.Node)
	liveOwners := make(map[uint64]int)
	legacySurvives := make(map[uint64]bool)
	dependents := make(map[uint64][]uint64)
	var queue []uint64
	for local, n := range original {
		if n == nil {
			return nil, invalid("missing indexed node")
		}
		if n.Kind != graph.KindContract {
			doomed[local] = n
		}
	}
	touch := func(local uint64, n *graph.Node) error {
		if n == nil || n.Kind != graph.KindContract || touched[local] != nil {
			return nil
		}
		touched[local] = n
		removed, _ := n.Meta["contract_owner_removed"].(bool)
		backed, _ := n.Meta["contract_owner_record"].(bool)
		legacySurvives[local] = !paths[n.FilePath] && !removed && !backed
		// Resolve sources from this same indexed batch, before deleting anything.
		err := w.scan(numberKey('I', local), func(_, raw []byte) (bool, error) {
			eid, err := parseLocal(raw)
			if err != nil {
				return false, err
			}
			e, err := w.edge(eid)
			if err != nil {
				return false, err
			}
			if !contractOwnerKind(e.Kind) || paths[e.FilePath] {
				return true, nil
			}
			source, err := w.local(logicalKey(e.From))
			if err != nil {
				return false, err
			}
			if doomed[source] != nil {
				return true, nil
			}
			node, err := w.node(source)
			if err != nil {
				return false, err
			}
			if node == nil || paths[node.FilePath] {
				return true, nil
			}
			if repo, explicit := e.Meta["contract_owner_repo_prefix"].(string); explicit && repo != node.RepoPrefix {
				return true, nil
			}
			liveOwners[local]++
			dependents[source] = append(dependents[source], local)
			return true, nil
		})
		if err != nil {
			return err
		}
		if liveOwners[local] == 0 && !legacySurvives[local] {
			queue = append(queue, local)
		}
		return nil
	}
	touchTargets := func(local uint64) error {
		return w.scan(numberKey('O', local), func(_, raw []byte) (bool, error) {
			eid, err := parseLocal(raw)
			if err != nil {
				return false, err
			}
			e, err := w.edge(eid)
			if err != nil {
				return false, err
			}
			if !contractOwnerKind(e.Kind) {
				return true, nil
			}
			target, err := w.local(logicalKey(e.To))
			if err != nil {
				return false, err
			}
			node, err := w.node(target)
			if err != nil {
				return false, err
			}
			err = touch(target, node)
			return err == nil, err
		})
	}
	for local, n := range original {
		if err := touch(local, n); err != nil {
			return nil, err
		}
		if err := touchTargets(local); err != nil {
			return nil, err
		}
	}
	for next := 0; next < len(queue); next++ {
		local := queue[next]
		if doomed[local] != nil {
			continue
		}
		doomed[local] = touched[local]
		for _, target := range dependents[local] {
			liveOwners[target]--
			if liveOwners[target] == 0 && !legacySurvives[target] {
				queue = append(queue, target)
			}
		}
		if err := touchTargets(local); err != nil {
			return nil, err
		}
	}
	for local, n := range touched {
		if doomed[local] != nil {
			continue
		}
		removed, _ := n.Meta["contract_owner_removed"].(bool)
		backed, _ := n.Meta["contract_owner_record"].(bool)
		if paths[n.FilePath] && !removed && !backed {
			if n.Meta == nil {
				n.Meta = make(map[string]any)
			}
			n.Meta["contract_owner_removed"] = true
			if err := w.putNode(n); err != nil {
				return nil, err
			}
			w.receipt.incomplete("evict_contract_scalar")
		}
		if err := w.scan(numberKey('I', local), func(_, raw []byte) (bool, error) {
			eid, err := parseLocal(raw)
			if err != nil {
				return false, err
			}
			e, err := w.edge(eid)
			if err != nil {
				return false, err
			}
			if contractOwnerKind(e.Kind) && paths[e.FilePath] {
				removedEdges[eid] = e
			}
			return true, nil
		}); err != nil {
			return nil, err
		}
	}
	return doomed, nil
}
