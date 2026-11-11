package store_pebble

import (
	"fmt"
	"math"

	"github.com/zzet/gortex/internal/graph"
)

func (s *store) AppendAnalysisCommunities(rev uint64, id int64, rows []graph.AnalysisCommunitySummary) (bool, error) {
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
		if row.Size < 0 || !analysisFinite(row.Cohesion) {
			return false, invalid("invalid analysis community metrics")
		}
		if err := analysisUnique(row.Files); err != nil {
			return false, err
		}
	}
	if err := analysisUnique(ids); err != nil {
		return false, err
	}
	return s.changeAnalysis(rev, id, graph.AnalysisComponentCommunities, func(w *baseWrite, rec *analysisRecord) error {
		for _, row := range rows {
			if err := analysisPut(w, analysisKey(s.ViewGeneration(), id, 'C', row.ID), row); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *store) AppendAnalysisNodes(rev uint64, id int64, rows []graph.AnalysisNodeMetric) (bool, error) {
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.NodeID
		if row.RowID != 0 || !analysisFinite(row.PageRank, row.Authority, row.Hub) {
			return false, invalid("invalid analysis node metric")
		}
	}
	if err := analysisUnique(ids); err != nil {
		return false, err
	}
	return s.changeAnalysis(rev, id, graph.AnalysisComponentNodes, func(w *baseWrite, rec *analysisRecord) error {
		for _, row := range rows {
			if row.CommunityID != "" {
				if _, found, err := analysisGet[graph.AnalysisCommunitySummary](w.baseRows, analysisKey(s.ViewGeneration(), id, 'C', row.CommunityID)); err != nil {
					return err
				} else if !found {
					return invalid("analysis node references missing community")
				}
			}
			key := analysisKey(s.ViewGeneration(), id, 'N', row.NodeID)
			old, found, err := analysisGet[graph.AnalysisNodeMetric](w.baseRows, key)
			if err != nil {
				return err
			}
			if found {
				for _, metric := range analysisMetrics {
					if err = w.b.Delete(analysisScoreKey(s.ViewGeneration(), id, metric, old), nil); err != nil {
						return err
					}
				}
				row.RowID = old.RowID
				if err = w.b.Delete(analysisKey(s.ViewGeneration(), id, 'm', old.CommunityID, old.NodeID), nil); err != nil {
					return err
				}
			} else {
				rec.NextNode++
				row.RowID = rec.NextNode
			}
			if err = analysisPut(w, key, row); err != nil {
				return err
			}
			for _, metric := range analysisMetrics {
				if err = analysisPut(w, analysisScoreKey(s.ViewGeneration(), id, metric, row), row); err != nil {
					return err
				}
			}
			if err = analysisPut(w, analysisKey(s.ViewGeneration(), id, 'm', row.CommunityID, row.NodeID), row); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *store) AppendAnalysisProcesses(rev uint64, id int64, rows []graph.AnalysisProcessSummary, steps []graph.AnalysisProcessStep) (bool, error) {
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
		if row.StepCount < 0 || !analysisFinite(row.Score) {
			return false, invalid("invalid analysis process")
		}
		if err := analysisUnique(row.Files); err != nil {
			return false, err
		}
	}
	if err := analysisUnique(ids); err != nil {
		return false, err
	}
	keys := make([]string, len(steps))
	for i, step := range steps {
		if step.ProcessID == "" || step.NodeID == "" || step.Ordinal < 0 || step.Depth < 0 {
			return false, invalid("invalid analysis process step")
		}
		keys[i] = string(analysisKey(0, 0, 's', step.ProcessID, analysisOrdinal(step.Ordinal)))
	}
	if err := analysisUnique(keys); err != nil {
		return false, err
	}
	return s.changeAnalysis(rev, id, graph.AnalysisComponentProcesses, func(w *baseWrite, rec *analysisRecord) error {
		for _, row := range rows {
			if err := analysisPut(w, analysisKey(s.ViewGeneration(), id, 'P', row.ID), row); err != nil {
				return err
			}
		}
		for _, step := range steps {
			if _, found, err := analysisGet[graph.AnalysisProcessSummary](w.baseRows, analysisKey(s.ViewGeneration(), id, 'P', step.ProcessID)); err != nil {
				return err
			} else if !found {
				return invalid("analysis step references missing process")
			}
			if _, found, err := analysisGet[graph.AnalysisNodeMetric](w.baseRows, analysisKey(s.ViewGeneration(), id, 'N', step.NodeID)); err != nil {
				return err
			} else if !found {
				return invalid("analysis step references missing node")
			}
			key := analysisKey(s.ViewGeneration(), id, 's', step.ProcessID, analysisOrdinal(step.Ordinal))
			old, found, err := analysisGet[graph.AnalysisProcessStep](w.baseRows, key)
			if err != nil {
				return err
			}
			if found {
				if err = w.b.Delete(analysisKey(s.ViewGeneration(), id, 'u', old.NodeID, old.ProcessID, analysisOrdinal(old.Ordinal)), nil); err != nil {
					return err
				}
			}
			if err = analysisPut(w, key, step); err != nil {
				return err
			}
			if err = analysisPut(w, analysisKey(s.ViewGeneration(), id, 'u', step.NodeID, step.ProcessID, analysisOrdinal(step.Ordinal)), step); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *store) AppendAnalysisConcepts(rev uint64, id int64, rows []graph.AnalysisConcept, relations []graph.AnalysisConceptRelation) (bool, error) {
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.Token
	}
	if err := analysisUnique(ids); err != nil {
		return false, err
	}
	keys := make([]string, len(relations))
	for i, row := range relations {
		if row.Token == "" || row.RelatedToken == "" || row.Rank < 0 {
			return false, invalid("invalid analysis concept relation")
		}
		keys[i] = string(analysisKey(0, 0, 'r', row.Token, analysisOrdinal(row.Rank), row.RelatedToken))
	}
	if err := analysisUnique(keys); err != nil {
		return false, err
	}
	return s.changeAnalysis(rev, id, graph.AnalysisComponentConcepts, func(w *baseWrite, rec *analysisRecord) error {
		for _, row := range rows {
			if err := analysisPut(w, analysisKey(s.ViewGeneration(), id, 'T', row.Token), row); err != nil {
				return err
			}
		}
		for _, row := range relations {
			for _, token := range []string{row.Token, row.RelatedToken} {
				if _, found, err := analysisGet[graph.AnalysisConcept](w.baseRows, analysisKey(s.ViewGeneration(), id, 'T', token)); err != nil {
					return err
				} else if !found {
					return invalid("analysis relation references missing concept")
				}
			}
			if err := analysisPut(w, analysisKey(s.ViewGeneration(), id, 'r', row.Token, analysisOrdinal(row.Rank), row.RelatedToken), row); err != nil {
				return err
			}
			if err := analysisPut(w, analysisKey(s.ViewGeneration(), id, 'i', row.RelatedToken, analysisOrdinal(row.Rank), row.Token), row); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *store) PutAnalysisBlob(rev uint64, id int64, blob graph.AnalysisBlob) (bool, error) {
	if (blob.Component != graph.AnalysisBlobAdjacency && blob.Component != graph.AnalysisBlobLeiden) || len(blob.Payload) == 0 {
		return false, invalid("invalid analysis blob")
	}
	component := graph.AnalysisComponent(blob.Component)
	return s.changeAnalysis(rev, id, component, func(w *baseWrite, rec *analysisRecord) error {
		return analysisPut(w, analysisKey(s.ViewGeneration(), id, analysisKind(component)), blob.Payload)
	})
}
func (s *store) analysisComponentCount(r baseRows, id int64, c graph.AnalysisComponent, header graph.AnalysisGenerationHeader) (int, error) {
	kind := analysisKind(c)
	if kind == 0 {
		return 0, invalid("invalid analysis component")
	}
	count := 0
	err := r.scan(analysisKey(s.ViewGeneration(), id, kind), func(_, raw []byte) (bool, error) { count++; return true, nil })
	if err != nil {
		return 0, err
	}
	expected := 0
	switch c {
	case graph.AnalysisComponentNodes:
		expected = header.NodeCount
	case graph.AnalysisComponentCommunities:
		expected = header.CommunityCount
	case graph.AnalysisComponentProcesses:
		expected = header.ProcessCount
	case graph.AnalysisComponentConcepts:
		expected = header.ConceptCount
	default:
		expected = 1
	}
	if count != expected {
		return 0, fmt.Errorf("analysis %s count %d, manifest requires %d", c, count, expected)
	}
	if c == graph.AnalysisComponentAdjacency || c == graph.AnalysisComponentLeiden {
		blob, _, err := analysisGet[[]byte](r, analysisKey(s.ViewGeneration(), id, kind))
		if err != nil {
			return 0, err
		}
		if len(blob) == 0 {
			return 0, invalid("empty sealed analysis blob")
		}
	}
	if c == graph.AnalysisComponentProcesses {
		err = analysisScan[graph.AnalysisProcessSummary](r, analysisKey(s.ViewGeneration(), id, 'P'), func(p graph.AnalysisProcessSummary) (bool, error) {
			n := 0
			err := analysisScan[graph.AnalysisProcessStep](r, analysisKey(s.ViewGeneration(), id, 's', p.ID), func(step graph.AnalysisProcessStep) (bool, error) {
				if _, found, e := analysisGet[graph.AnalysisNodeMetric](r, analysisKey(s.ViewGeneration(), id, 'N', step.NodeID)); e != nil {
					return false, e
				} else if !found {
					return false, invalid("analysis step references missing node")
				}
				n++
				return true, nil
			})
			if err == nil && n != p.StepCount {
				err = invalid("analysis process step count differs from manifest")
			}
			return err == nil, err
		})
	}
	return count, err
}
func (s *store) SealAnalysisComponent(rev uint64, id int64, c graph.AnalysisComponent, expected int) (bool, error) {
	if analysisKind(c) == 0 || expected < 0 {
		return false, invalid("invalid analysis component seal")
	}
	return s.changeAnalysis(rev, id, "", func(w *baseWrite, rec *analysisRecord) error {
		count, err := s.analysisComponentCount(w.baseRows, id, c, rec.Header)
		if err != nil {
			return err
		}
		if count != expected {
			return invalid("analysis component count differs from expected rows")
		}
		return analysisPut(w, analysisKey(s.ViewGeneration(), id, 'S', string(c)), count)
	})
}
func (s *store) validateAnalysis(r baseRows, id int64, rec analysisRecord) error {
	for _, c := range analysisComponents {
		sealed, found, err := analysisGet[int](r, analysisKey(s.ViewGeneration(), id, 'S', string(c)))
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("analysis missing sealed component %s", c)
		}
		count, err := s.analysisComponentCount(r, id, c, rec.Header)
		if err != nil {
			return err
		}
		if count != sealed {
			return invalid("analysis component count differs from seal")
		}
	}
	return nil
}
func (s *store) ActivateAnalysisGeneration(rev uint64, id int64) (bool, error) {
	return s.changeAnalysis(rev, id, "", func(w *baseWrite, rec *analysisRecord) error {
		if err := s.validateAnalysis(w.baseRows, id, *rec); err != nil {
			return err
		}
		rec.State = analysisReady
		return analysisPut(w, analysisKey(s.ViewGeneration(), 0, 'A'), id)
	})
}

var analysisMetrics = [...]graph.AnalysisMetric{graph.AnalysisMetricPageRank, graph.AnalysisMetricAuthority, graph.AnalysisMetricHub}

func analysisMetricValue(row graph.AnalysisNodeMetric, metric graph.AnalysisMetric) float64 {
	switch metric {
	case graph.AnalysisMetricPageRank:
		return row.PageRank
	case graph.AnalysisMetricAuthority:
		return row.Authority
	default:
		return row.Hub
	}
}
func analysisScoreKey(view, id int64, metric graph.AnalysisMetric, row graph.AnalysisNodeMetric) []byte {
	score := analysisMetricValue(row, metric)
	if score == 0 {
		score = 0
	} // one ordering for positive and negative zero
	bits := math.Float64bits(score)
	if bits>>63 != 0 {
		bits = ^bits
	} else {
		bits ^= 1 << 63
	}
	key := analysisKey(view, id, 'q', string(metric))
	key = append(key, localBytes(^bits)...)
	return append(key, localBytes(uint64(row.RowID))...)
}
