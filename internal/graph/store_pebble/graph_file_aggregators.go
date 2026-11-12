package store_pebble

import (
	"cmp"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

var (
	_ graph.FileImporters            = (*store)(nil)
	_ graph.NodesInFilesByKindFinder = (*store)(nil)
	_ graph.FileImportAggregator     = (*store)(nil)
	_ graph.FileSymbolNamesByPaths   = (*store)(nil)
)

func (s *store) NodesInFilesByKind(files []string, kinds []graph.NodeKind) []*graph.Node {
	if len(files) == 0 || len(kinds) == 0 {
		return nil
	}
	selected := make(map[graph.NodeKind]bool, len(kinds))
	for _, kind := range kinds {
		if kind != "" {
			selected[kind] = true
		}
	}
	var out []*graph.Node
	s.read(func(r baseRows) error {
		for _, file := range uniqueStrings(files) {
			if file == "" {
				continue
			}
			nodes, err := r.nodeLookup('P', file)
			if err != nil {
				return err
			}
			for _, n := range nodes {
				if selected[n.Kind] {
					out = append(out, n)
				}
			}
		}
		return nil
	})
	slices.SortFunc(out, func(a, b *graph.Node) int { return cmp.Compare(a.ID, b.ID) })
	return out
}
func (s *store) FileSymbolNamesByPaths(paths []string, kinds []graph.NodeKind) []graph.FileSymbolNameRow {
	seen := map[[2]string]bool{}
	var out []graph.FileSymbolNameRow
	for _, n := range s.NodesInFilesByKind(paths, kinds) {
		key := [2]string{n.FilePath, n.Name}
		if !seen[key] {
			seen[key] = true
			out = append(out, graph.FileSymbolNameRow{FilePath: n.FilePath, Name: n.Name})
		}
	}
	slices.SortFunc(out, func(a, b graph.FileSymbolNameRow) int {
		if n := cmp.Compare(a.FilePath, b.FilePath); n != 0 {
			return n
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return out
}
func (s *store) FileImporters(file string) []graph.FileImporterRow {
	if file == "" {
		return nil
	}
	var out []graph.FileImporterRow
	s.read(func(r baseRows) error {
		targets := map[uint64]bool{}
		fileID, err := r.dictID(file)
		if err != nil {
			return err
		}
		if fileID != 0 {
			if err := r.visitNodeLocals(numberKey('P', fileID), func(local uint64) (bool, error) { targets[local] = true; return true, nil }); err != nil {
				return err
			}
		}
		local, err := r.nodeLocal(file)
		if err != nil {
			return err
		}
		if local != 0 {
			targets[local] = true
		}
		kind, err := r.dictID(string(graph.EdgeImports))
		if err != nil || kind == 0 {
			return err
		}
		var ids []uint64
		for target := range targets {
			if err := r.visitEdgeLocals(numberKey('I', target, kind), func(id uint64) (bool, error) { ids = append(ids, id); return true, nil }); err != nil {
				return err
			}
		}
		slices.Sort(ids)
		for _, id := range ids {
			edge, err := r.edgeSummary(id)
			if err != nil {
				return err
			}
			local, err := r.nodeLocal(edge.From)
			if err != nil {
				return err
			}
			if local == 0 {
				continue
			}
			n, err := r.nodeSummary(local)
			if err != nil {
				return err
			}
			if n != nil {
				out = append(out, graph.FileImporterRow{FromFile: n.FilePath, FromID: n.ID, FromName: n.Name, FromKind: n.Kind})
			}
		}
		return nil
	})
	slices.SortStableFunc(out, func(a, b graph.FileImporterRow) int { return cmp.Compare(a.FromFile, b.FromFile) })
	return out
}
func (s *store) FileImportCounts(scope []string) []graph.FileImportCountRow {
	if scope != nil && len(scope) == 0 {
		return nil
	}
	allowed := map[string]bool{}
	for _, id := range scope {
		if id != "" {
			allowed[id] = true
		}
	}
	if scope != nil && len(allowed) == 0 {
		return nil
	}
	counts := map[string]int{}
	s.read(func(r baseRows) error {
		if scope != nil {
			kind, err := r.dictID(string(graph.EdgeImports))
			if err != nil || kind == 0 {
				return err
			}
			for id := range allowed {
				local, err := r.nodeLocal(id)
				if err != nil {
					return err
				}
				if local == 0 {
					continue
				}
				n, err := r.nodeSummary(local)
				if err != nil {
					return err
				}
				if n == nil {
					continue
				}
				count, _, err := r.adjacentCounts(numberKey('I', local, kind), nil)
				if err != nil {
					return err
				}
				if count != 0 {
					file := n.FilePath
					if file == "" {
						file = n.ID
					}
					counts[file] += count
				}
			}
			return nil
		}
		ids, err := r.edgeKindLocals([]graph.EdgeKind{graph.EdgeImports})
		if err != nil {
			return err
		}
		for _, id := range ids {
			edge, err := r.edgeSummary(id)
			if err != nil {
				return err
			}
			local, err := r.nodeLocal(edge.To)
			if err != nil {
				return err
			}
			if local == 0 {
				continue
			}
			n, err := r.nodeSummary(local)
			if err != nil {
				return err
			}
			if n == nil {
				continue
			}
			file := n.FilePath
			if file == "" {
				file = n.ID
			}
			counts[file]++
		}
		return nil
	})
	var out []graph.FileImportCountRow
	for path, count := range counts {
		out = append(out, graph.FileImportCountRow{FilePath: path, Count: count})
	}
	slices.SortFunc(out, func(a, b graph.FileImportCountRow) int { return cmp.Compare(a.FilePath, b.FilePath) })
	return out
}
