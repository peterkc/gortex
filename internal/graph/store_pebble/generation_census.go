package store_pebble

import (
	"context"
	"slices"
	"strings"
	"unsafe"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func (s *store) RepoStatsContext(ctx context.Context) (map[string]graph.GraphStats, error) {
	out := map[string]graph.GraphStats{}
	err := s.checkedRead(ctx, func(r baseRows) error {
		if err := r.statsRows(func(repo, kind, lang string, count int) {
			if repo == "" {
				return
			}
			st, ok := out[repo]
			if !ok {
				st = emptyStats()
			}
			st.TotalNodes += count
			st.ByKind[kind] += count
			st.ByLanguage[lang] += count
			out[repo] = st
		}); err != nil {
			return err
		}
		return r.scan([]byte{'c'}, func(key, v []byte) (bool, error) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			category, err := keyWord(key, 1)
			if err != nil {
				return false, err
			}
			if category != 1 {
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
			if repo == "" {
				return true, nil
			}
			count, err := parseLocal(v)
			if err != nil {
				return false, err
			}
			st, ok := out[repo]
			if !ok {
				st = emptyStats()
			}
			st.TotalEdges = int(count)
			out[repo] = st
			return true, nil
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
func (s *store) ScanRepoMemoryEstimates(ctx context.Context) (map[string]graph.RepoMemoryEstimate, error) {
	out := map[string]graph.RepoMemoryEstimate{}
	err := s.checkedRead(ctx, func(r baseRows) error {
		return r.scan([]byte{'c'}, func(key, _ []byte) (bool, error) {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			id, err := keyWord(key, 0)
			if err != nil {
				return false, err
			}
			repo, err := r.text(id)
			if err != nil {
				return false, err
			}
			if repo == "" {
				return true, nil
			}
			if _, ok := out[repo]; ok {
				return true, nil
			}
			value, err := r.memoryEstimate(repo)
			if err == nil {
				out[repo] = value
			}
			return err == nil, err
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
func (s *store) RepoLanguageCountsContext(ctx context.Context, repos []string) (map[string]map[string]int, error) {
	out := map[string]map[string]int{}
	err := s.checkedRead(ctx, func(r baseRows) error {
		content, err := r.dictID("content")
		if err != nil {
			return err
		}
		doc, err := r.dictID(string(graph.KindDoc))
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, repo := range repos {
			if seen[repo] {
				continue
			}
			seen[repo] = true
			repoID, err := r.dictID(repo)
			if err != nil {
				return err
			}
			if repoID == 0 {
				continue
			}
			counts := map[string]int{}
			err = r.scan(numberKey('C', repoID), func(key, value []byte) (bool, error) {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				langID, err := keyWord(key, 2)
				if err != nil {
					return false, err
				}
				lang, err := r.text(langID)
				if err != nil {
					return false, err
				}
				count, err := parseLocal(value)
				if err != nil {
					return false, err
				}
				if lang != "" && count > 0 {
					counts[lang] += int(count)
				}
				return true, nil
			})
			if err != nil {
				return err
			}
			// C covers all nodes. Only content docs are excluded, so H restricts the
			// subtraction to content rows; their header supplies kind/language IDs.
			if content != 0 && doc != 0 {
				err = r.visitNodeLocals(numberKey('H', repoID, content), func(local uint64) (bool, error) {
					if err := ctx.Err(); err != nil {
						return false, err
					}
					raw, err := r.get(numberKey('N', local))
					if err != nil {
						return false, err
					}
					words, _, err := decodeFields(raw, 15, 3)
					if err != nil {
						return false, err
					}
					if words[5] != doc {
						return true, nil
					}
					lang, err := r.text(words[9])
					if err != nil {
						return false, err
					}
					if lang == "" {
						return true, nil
					}
					if counts[lang] <= 0 {
						return false, invalid("content language count mismatch")
					}
					counts[lang]--
					if counts[lang] == 0 {
						delete(counts, lang)
					}
					return true, nil
				})
				if err != nil {
					return err
				}
			}
			if len(counts) > 0 {
				out[repo] = counts
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
func (s *store) PublishedRepoLanguageCountsContext(ctx context.Context, repo string) (map[string]int, error) {
	out, err := s.RepoLanguageCountsContext(ctx, []string{repo})
	if err != nil {
		return nil, err
	}
	if out[repo] == nil {
		return map[string]int{}, nil
	}
	return out[repo], nil
}

// The native footprint is admitted in a counting pass over one snapshot before
// retaining any row arrays. All clocks use the conservative payload revision.
func (s *store) ContractProjectionFootprintContext(ctx context.Context, budgetBytes int64) (storage.ContractProjectionFootprint, error) {
	var out storage.ContractProjectionFootprint
	if s == nil || s.baseCore == nil || s.ViewGeneration() <= 0 || budgetBytes < 4096 || budgetBytes > 64<<20 {
		return out, storage.ErrCatalogInvalidValue
	}
	before, err := s.CaptureContractProjectionClock(ctx)
	if err != nil {
		return out, err
	}
	err = s.checkedRead(ctx, func(r baseRows) error {
		charged := int64(unsafe.Sizeof(out))
		total := 0
		charge := func(width uintptr, text ...string) error {
			total++
			if total > graph.ContractProjectionRowLimit {
				return graph.ErrContractProjectionLimit
			}
			charged += 2 * int64(width)
			for _, v := range text {
				charged += 16 + 2*int64(len(v))
			}
			if charged > budgetBytes {
				return graph.ErrContractProjectionLimit
			}
			return nil
		}
		// Both passes visit only the exact physical generation. No payload metadata
		// contributes a membership row or an unbounded retained allocation.
		for pass := 0; pass < 2; pass++ {
			if err := r.visitNodeLocals([]byte{'L'}, func(local uint64) (bool, error) {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				if local&terminalBit != 0 {
					return true, nil
				}
				n, err := r.nodeSummary(local)
				if err != nil {
					return false, err
				}
				row := storage.ContractProjectionDeclaration{ID: n.ID, Name: n.Name, Kind: string(n.Kind), FilePath: n.FilePath, RepoPrefix: n.RepoPrefix}
				if pass == 0 {
					err = charge(unsafe.Sizeof(row), row.ID, row.Name, row.Kind, row.FilePath, row.RepoPrefix)
				} else {
					out.Declarations = append(out.Declarations, row)
				}
				return err == nil, err
			}); err != nil {
				return err
			}
			if err := r.visitEdgeLocals([]byte{'E'}, func(eid uint64) (bool, error) {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				e, err := r.edgeSummary(eid)
				if err != nil {
					return false, err
				}
				row := storage.ContractProjectionEdge{From: e.From, To: e.To, Kind: string(e.Kind), FilePath: e.FilePath, Line: e.Line}
				if pass == 0 {
					err = charge(unsafe.Sizeof(row), row.From, row.To, row.Kind, row.FilePath)
				} else {
					out.Edges = append(out.Edges, row)
				}
				return err == nil, err
			}); err != nil {
				return err
			}
			if err := scanSidecars[graph.ScopedConstantValueRow](r, sidecarKey(constantNS), func(_ []string, c graph.ScopedConstantValueRow) (bool, error) {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				row := storage.ContractProjectionConstant{ID: c.NodeID, RepoPrefix: c.RepoPrefix, FilePath: c.FilePath}
				var err error
				if pass == 0 {
					err = charge(unsafe.Sizeof(row), row.ID, row.RepoPrefix, row.FilePath)
				} else {
					out.Constants = append(out.Constants, row)
				}
				return err == nil, err
			}); err != nil {
				return err
			}
			if err := scanSidecars[graph.SemanticBindingType](r, sidecarKey(bindingNS), func(_ []string, b graph.SemanticBindingType) (bool, error) {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				row := b.Site
				var err error
				if pass == 0 {
					err = charge(unsafe.Sizeof(row), row.RepoPrefix, row.FilePath, row.Name)
				} else {
					out.Bindings = append(out.Bindings, row)
				}
				return err == nil, err
			}); err != nil {
				return err
			}
			if err := scanSidecars[storage.ProducerCompleteness](r, sidecarKey(producerNS), func(_ []string, row storage.ProducerCompleteness) (bool, error) {
				if err := ctx.Err(); err != nil {
					return false, err
				}
				var err error
				if pass == 0 {
					err = charge(unsafe.Sizeof(row), row.Producer, string(row.State), row.Reason)
				} else {
					out.Producers = append(out.Producers, row)
				}
				return err == nil, err
			}); err != nil {
				return err
			}
		}
		out.RetainedBytes = charged
		return nil
	})
	if err != nil {
		return storage.ContractProjectionFootprint{}, err
	}
	after, err := s.CaptureContractProjectionClock(ctx)
	if err != nil {
		return storage.ContractProjectionFootprint{}, err
	}
	if before != after {
		return storage.ContractProjectionFootprint{}, graph.ErrContractProjectionStale
	}
	out.Cursor = after
	slices.SortFunc(out.Edges, func(a, b storage.ContractProjectionEdge) int {
		if d := strings.Compare(a.From, b.From); d != 0 {
			return d
		}
		if d := strings.Compare(a.To, b.To); d != 0 {
			return d
		}
		if d := strings.Compare(a.Kind, b.Kind); d != 0 {
			return d
		}
		if d := strings.Compare(a.FilePath, b.FilePath); d != 0 {
			return d
		}
		return a.Line - b.Line
	})
	slices.SortFunc(out.Constants, func(a, b storage.ContractProjectionConstant) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}
