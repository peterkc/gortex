package store_pebble

import (
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

func (s *store) count(key []byte) int {
	count := uint64(0)
	s.read(func(r baseRows) error { var err error; count, err = r.local(key); return err })
	return int(count)
}
func (s *store) NodeCount() int             { return s.count([]byte{'g', 'n'}) }
func (s *store) EdgeCount() int             { return s.count([]byte{'g', 'e'}) }
func (s *store) EdgeIdentityRevisions() int { return s.count([]byte{'g', 'v'}) }

// Proxy rows are volatile federation data, never part of a durable base.
func (s *store) ProxyNodeCountAtLeast(limit int) bool { return false }
func emptyStats() graph.GraphStats {
	return graph.GraphStats{ByKind: map[string]int{}, ByLanguage: map[string]int{}}
}
func (r baseRows) statsRows(visit func(string, string, string, int)) error {
	return r.scan([]byte{'C'}, func(key, v []byte) (bool, error) {
		repoID, err := keyWord(key, 0)
		if err != nil {
			return false, err
		}
		kindID, err := keyWord(key, 1)
		if err != nil {
			return false, err
		}
		langID, err := keyWord(key, 2)
		if err != nil {
			return false, err
		}
		repo, err := r.text(repoID)
		if err != nil {
			return false, err
		}
		kind, err := r.text(kindID)
		if err != nil {
			return false, err
		}
		language, err := r.text(langID)
		if err != nil {
			return false, err
		}
		count, err := parseLocal(v)
		if err != nil {
			return false, err
		}
		visit(repo, kind, language, int(count))
		return true, nil
	})
}
func (s *store) Stats() graph.GraphStats {
	out := emptyStats()
	s.read(func(r baseRows) error {
		err := r.statsRows(func(_, kind, language string, count int) {
			out.TotalNodes += count
			out.ByKind[kind] += count
			out.ByLanguage[language] += count
		})
		if err != nil {
			return err
		}
		count, err := r.local([]byte{'g', 'e'})
		out.TotalEdges = int(count)
		return err
	})
	return out
}
func (s *store) RepoStats() map[string]graph.GraphStats {
	out := make(map[string]graph.GraphStats)
	s.read(func(r baseRows) error {
		err := r.statsRows(func(repo, kind, language string, count int) {
			if repo == "" {
				return
			}
			st, ok := out[repo]
			if !ok {
				st = emptyStats()
			}
			st.TotalNodes += count
			st.ByKind[kind] += count
			st.ByLanguage[language] += count
			out[repo] = st
		})
		if err != nil {
			return err
		}
		for repo, st := range out {
			id, err := r.dictID(repo)
			if err != nil {
				return err
			}
			count, err := r.local(numberKey('c', id, 1))
			if err != nil {
				return err
			}
			st.TotalEdges = int(count)
			out[repo] = st
		}
		return nil
	})
	return out
}
func (s *store) RepoPrefixes() []string {
	var out []string
	s.read(func(r baseRows) error {
		return r.scan([]byte{'c'}, func(key, v []byte) (bool, error) {
			category, err := keyWord(key, 1)
			if err != nil {
				return false, err
			}
			if category != 0 {
				return true, nil
			}
			id, err := keyWord(key, 0)
			if err != nil {
				return false, err
			}
			repo, err := r.text(id)
			if err != nil {
				return false, err
			}
			if repo != "" {
				out = append(out, repo)
			}
			return true, nil
		})
	})
	slices.Sort(out)
	return out
}
func (r baseRows) memoryEstimate(repo string) (graph.RepoMemoryEstimate, error) {
	var out graph.RepoMemoryEstimate
	id, err := r.dictID(repo)
	if err != nil || id == 0 {
		return out, err
	}
	nodes, err := r.local(numberKey('c', id, 0))
	if err != nil {
		return out, err
	}
	edges, err := r.local(numberKey('c', id, 1))
	if err != nil {
		return out, err
	}
	// Advisory row estimates, as on the existing durable backend; not a byte ledger.
	out = graph.RepoMemoryEstimate{NodeCount: int(nodes), EdgeCount: int(edges), NodeBytes: nodes * 256, EdgeBytes: edges * 128}
	return out, nil
}
func (s *store) RepoMemoryEstimate(repo string) graph.RepoMemoryEstimate {
	var out graph.RepoMemoryEstimate
	s.read(func(r baseRows) error { var err error; out, err = r.memoryEstimate(repo); return err })
	return out
}
func (s *store) AllRepoMemoryEstimates() map[string]graph.RepoMemoryEstimate {
	out := make(map[string]graph.RepoMemoryEstimate)
	s.read(func(r baseRows) error {
		return r.scan([]byte{'c'}, func(key, _ []byte) (bool, error) {
			category, err := keyWord(key, 1)
			if err != nil {
				return false, err
			}
			if category != 0 {
				return true, nil
			}
			id, err := keyWord(key, 0)
			if err != nil {
				return false, err
			}
			repo, err := r.text(id)
			if err != nil {
				return false, err
			}
			estimate, err := r.memoryEstimate(repo)
			if err != nil {
				return false, err
			}
			out[repo] = estimate
			return true, nil
		})
	})
	return out
}

// Both adjacency directions refer to the same canonical edge row. No pointer
// identity invariant is required, unlike the in-memory graph.
func (s *store) VerifyEdgeIdentities() error { return s.Err() }
