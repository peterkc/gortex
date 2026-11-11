package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

var _ graph.AnalysisQueryStore = (*store)(nil)

func (s *store) analysisRead(ctx context.Context, id int64, visit func(baseRows) error) error {
	s.identity.writeMu.Lock()
	defer s.identity.writeMu.Unlock()
	if err := s.analysisAdmission(ctx); err != nil {
		return err
	}
	return s.catalog.primary.readContext(ctx, func(r baseRows) error {
		active, found, err := analysisGet[int64](r, analysisKey(s.ViewGeneration(), 0, 'A'))
		if err != nil {
			return err
		}
		if !found || id <= 0 || active != id {
			return graph.ErrAnalysisGenerationInactive
		}
		rec, err := s.analysisRecord(r, id)
		if err != nil {
			return err
		}
		if rec.State != analysisReady {
			return graph.ErrAnalysisGenerationInactive
		}
		return visit(r)
	})
}
func (s *store) LoadActiveAnalysisHeader(format uint32) (header graph.AnalysisGenerationHeader, found bool, err error) {
	s.identity.writeMu.Lock()
	defer s.identity.writeMu.Unlock()
	if err = s.analysisAdmission(s.analysisContext()); err != nil {
		return header, false, err
	}
	var corrupt error
	err = s.analysisBatch(s.analysisContext(), func(w *baseWrite) error {
		id, present, e := analysisGet[int64](w.baseRows, analysisKey(s.ViewGeneration(), 0, 'A'))
		if e != nil {
			return e
		}
		if !present {
			return nil
		}
		rec, e := s.analysisRecord(w.baseRows, id)
		if e == nil && rec.State == analysisReady && rec.Header.FormatVersion != format {
			return nil
		}
		if e == nil && rec.State != analysisReady {
			e = graph.ErrAnalysisGenerationInactive
		}
		if e == nil {
			e = s.validateAnalysis(w.baseRows, id, rec)
		}
		if e != nil {
			corrupt = e
			return w.b.Delete(analysisKey(s.ViewGeneration(), 0, 'A'), nil)
		}
		header, found = rec.Header, true
		header.GraphRevision = s.AnalysisMutationRevision()
		return nil
	})
	if err != nil {
		return graph.AnalysisGenerationHeader{}, false, err
	}
	if corrupt != nil {
		return graph.AnalysisGenerationHeader{}, false, errors.Join(graph.ErrAnalysisGenerationCorrupt, corrupt)
	}
	return header, found, nil
}
func analysisLimit(limit int) (int, error) {
	if limit == 0 {
		return 100, nil
	}
	if limit < 0 || limit > 1000 {
		return 0, invalid("analysis limit outside 1..1000")
	}
	return limit, nil
}
func analysisIDs(ids []string) ([]string, error) {
	if err := analysisUnique(ids); err != nil {
		return nil, err
	}
	out := slices.Clone(ids)
	slices.Sort(out)
	return out, nil
}
func (s *store) AnalysisNodeMetrics(id int64, ids []string) (out []graph.AnalysisNodeMetric, err error) {
	ids, err = analysisIDs(ids)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	err = s.analysisRead(s.analysisContext(), id, func(r baseRows) error {
		for _, nodeID := range ids {
			row, found, e := analysisGet[graph.AnalysisNodeMetric](r, analysisKey(s.ViewGeneration(), id, 'N', nodeID))
			if e != nil {
				return e
			}
			if found {
				out = append(out, row)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
func analysisPage[T any](r baseRows, prefix, after []byte, limit int) (out []T, more bool, err error) {
	lower := prefix
	if after != nil {
		lower = prefixEnd(after)
	}
	err = r.scanRange(lower, prefixEnd(prefix), func(_, raw []byte) (bool, error) {
		if len(out) == limit {
			more = true
			return false, nil
		}
		var row T
		if e := json.Unmarshal(raw, &row); e != nil {
			return false, e
		}
		out = append(out, row)
		return true, nil
	})
	return out, more, err
}
func (s *store) ListAnalysisNodeMetrics(id int64, limit int, cursor string) (out []graph.AnalysisNodeMetric, next string, err error) {
	limit, err = analysisLimit(limit)
	if err != nil {
		return nil, "", err
	}
	err = s.analysisRead(s.analysisContext(), id, func(r baseRows) error {
		prefix := analysisKey(s.ViewGeneration(), id, 'N')
		var after []byte
		if cursor != "" {
			after = analysisKey(s.ViewGeneration(), id, 'N', cursor)
		}
		var more bool
		var e error
		out, more, e = analysisPage[graph.AnalysisNodeMetric](r, prefix, after, limit)
		if more {
			next = out[len(out)-1].NodeID
		}
		return e
	})
	if err != nil {
		return nil, "", err
	}
	return out, next, nil
}
func (s *store) TopAnalysisNodeMetrics(id int64, metric graph.AnalysisMetric, limit int, cursor *graph.AnalysisMetricCursor) (out []graph.AnalysisNodeMetric, next *graph.AnalysisMetricCursor, err error) {
	if !slices.Contains(analysisMetrics[:], metric) {
		return nil, nil, invalid("invalid analysis metric")
	}
	limit, err = analysisLimit(limit)
	if err != nil {
		return nil, nil, err
	}
	if cursor != nil && (!analysisFinite(cursor.Score) || cursor.RowID <= 0) {
		return nil, nil, invalid("invalid analysis metric cursor")
	}
	err = s.analysisRead(s.analysisContext(), id, func(r baseRows) error {
		prefix := analysisKey(s.ViewGeneration(), id, 'q', string(metric))
		var after []byte
		if cursor != nil {
			row := graph.AnalysisNodeMetric{RowID: cursor.RowID, PageRank: cursor.Score, Authority: cursor.Score, Hub: cursor.Score}
			after = analysisScoreKey(s.ViewGeneration(), id, metric, row)
		}
		var more bool
		var e error
		out, more, e = analysisPage[graph.AnalysisNodeMetric](r, prefix, after, limit)
		if more {
			last := out[len(out)-1]
			next = &graph.AnalysisMetricCursor{Score: analysisMetricValue(last, metric), RowID: last.RowID}
		}
		return e
	})
	if err != nil {
		return nil, nil, err
	}
	return out, next, nil
}
func (s *store) ListAnalysisCommunitySummaries(id int64, limit int, cursor string) (out []graph.AnalysisCommunitySummary, next string, err error) {
	limit, err = analysisLimit(limit)
	if err != nil {
		return nil, "", err
	}
	err = s.analysisRead(s.analysisContext(), id, func(r baseRows) error {
		prefix := analysisKey(s.ViewGeneration(), id, 'C')
		var after []byte
		if cursor != "" {
			after = analysisKey(s.ViewGeneration(), id, 'C', cursor)
		}
		var more bool
		var e error
		out, more, e = analysisPage[graph.AnalysisCommunitySummary](r, prefix, after, limit)
		if more {
			next = out[len(out)-1].ID
		}
		return e
	})
	if err != nil {
		return nil, "", err
	}
	return out, next, nil
}
func (s *store) AnalysisCommunityMembers(id int64, community string, limit int, cursor string) (out []graph.AnalysisNodeMetric, next string, err error) {
	limit, err = analysisLimit(limit)
	if err != nil {
		return nil, "", err
	}
	if community == "" {
		return nil, "", invalid("empty analysis community id")
	}
	err = s.analysisRead(s.analysisContext(), id, func(r baseRows) error {
		prefix := analysisKey(s.ViewGeneration(), id, 'm', community)
		var after []byte
		if cursor != "" {
			after = analysisKey(s.ViewGeneration(), id, 'm', community, cursor)
		}
		var more bool
		var e error
		out, more, e = analysisPage[graph.AnalysisNodeMetric](r, prefix, after, limit)
		if more {
			next = out[len(out)-1].NodeID
		}
		return e
	})
	if err != nil {
		return nil, "", err
	}
	return out, next, nil
}
func (s *store) ListAnalysisProcessSummaries(id int64, limit int, cursor string) (out []graph.AnalysisProcessSummary, next string, err error) {
	limit, err = analysisLimit(limit)
	if err != nil {
		return nil, "", err
	}
	err = s.analysisRead(s.analysisContext(), id, func(r baseRows) error {
		prefix := analysisKey(s.ViewGeneration(), id, 'P')
		var after []byte
		if cursor != "" {
			after = analysisKey(s.ViewGeneration(), id, 'P', cursor)
		}
		var more bool
		var e error
		out, more, e = analysisPage[graph.AnalysisProcessSummary](r, prefix, after, limit)
		if more {
			next = out[len(out)-1].ID
		}
		return e
	})
	if err != nil {
		return nil, "", err
	}
	return out, next, nil
}
func (s *store) AnalysisProcessSteps(id int64, process string, limit int, cursor int) (out []graph.AnalysisProcessStep, next int, err error) {
	if process == "" || cursor < -1 {
		return nil, cursor, invalid("invalid analysis process cursor")
	}
	limit, err = analysisLimit(limit)
	if err != nil {
		return nil, cursor, err
	}
	next = -1
	err = s.analysisRead(s.analysisContext(), id, func(r baseRows) error {
		prefix := analysisKey(s.ViewGeneration(), id, 's', process)
		var after []byte
		if cursor >= 0 {
			after = analysisKey(s.ViewGeneration(), id, 's', process, analysisOrdinal(cursor))
		}
		var more bool
		var e error
		out, more, e = analysisPage[graph.AnalysisProcessStep](r, prefix, after, limit)
		if more {
			next = out[len(out)-1].Ordinal
		}
		return e
	})
	if err != nil {
		return nil, cursor, err
	}
	return out, next, nil
}
func (s *store) AnalysisMembershipsContext(ctx context.Context, id int64, ids []string) (out []graph.AnalysisMembership, err error) {
	if err = contextError(ctx, "analysis membership", versionRef{}); err != nil {
		return nil, err
	}
	ids, err = analysisIDs(ids)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	err = s.analysisRead(ctx, id, func(r baseRows) error {
		for _, nodeID := range ids {
			row, found, e := analysisGet[graph.AnalysisNodeMetric](r, analysisKey(s.ViewGeneration(), id, 'N', nodeID))
			if e != nil {
				return e
			}
			if !found {
				continue
			}
			count := 0
			e = analysisScan[graph.AnalysisProcessStep](r, analysisKey(s.ViewGeneration(), id, 'u', nodeID), func(step graph.AnalysisProcessStep) (bool, error) {
				count++
				out = append(out, graph.AnalysisMembership{NodeID: nodeID, CommunityID: row.CommunityID, ProcessID: step.ProcessID})
				return true, ctx.Err()
			})
			if e != nil {
				return e
			}
			if count == 0 {
				out = append(out, graph.AnalysisMembership{NodeID: nodeID, CommunityID: row.CommunityID})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
func (s *store) AnalysisProcessesForNodes(id int64, ids []string) (out []graph.AnalysisProcessMembership, err error) {
	memberships, err := s.AnalysisMembershipsContext(s.analysisContext(), id, ids)
	if err != nil {
		return nil, err
	}
	for _, row := range memberships {
		if row.ProcessID == "" {
			continue
		}
		m := graph.AnalysisProcessMembership{NodeID: row.NodeID, ProcessID: row.ProcessID}
		if len(out) == 0 || out[len(out)-1] != m {
			out = append(out, m)
		}
	}
	return out, nil
}
func (s *store) analysisConcepts(r baseRows, id int64, tokens []string, direction graph.AnalysisConceptDirection) (out graph.AnalysisConceptQueryResult, err error) {
	kind := byte('r')
	if direction == graph.AnalysisConceptReverse {
		kind = 'i'
	}
	for _, token := range tokens {
		concept, found, e := analysisGet[graph.AnalysisConcept](r, analysisKey(s.ViewGeneration(), id, 'T', token))
		if e != nil {
			return out, e
		}
		if !found {
			concept = graph.AnalysisConcept{Token: token}
		}
		out.Concepts = append(out.Concepts, concept)
		e = analysisScan[graph.AnalysisConceptRelation](r, analysisKey(s.ViewGeneration(), id, kind, token), func(row graph.AnalysisConceptRelation) (bool, error) {
			out.Relations = append(out.Relations, row)
			return true, nil
		})
		if e != nil {
			return out, e
		}
	}
	slices.SortFunc(out.Relations, func(a, b graph.AnalysisConceptRelation) int {
		if n := strings.Compare(a.Token, b.Token); n != 0 {
			return n
		}
		if a.Rank < b.Rank {
			return -1
		}
		if a.Rank > b.Rank {
			return 1
		}
		return strings.Compare(a.RelatedToken, b.RelatedToken)
	})
	return out, nil
}
func (s *store) AnalysisConcepts(id int64, tokens []string, direction graph.AnalysisConceptDirection) (out graph.AnalysisConceptQueryResult, err error) {
	if direction != graph.AnalysisConceptForward && direction != graph.AnalysisConceptReverse {
		return out, invalid("invalid analysis concept direction")
	}
	tokens, err = analysisIDs(tokens)
	if err != nil || len(tokens) == 0 {
		return out, err
	}
	err = s.analysisRead(s.analysisContext(), id, func(r baseRows) error { var e error; out, e = s.analysisConcepts(r, id, tokens, direction); return e })
	if err != nil {
		return graph.AnalysisConceptQueryResult{}, err
	}
	return out, nil
}
func (s *store) ListAnalysisConcepts(id int64, limit int, cursor string) (out graph.AnalysisConceptQueryResult, next string, err error) {
	limit, err = analysisLimit(limit)
	if err != nil {
		return out, "", err
	}
	err = s.analysisRead(s.analysisContext(), id, func(r baseRows) error {
		prefix := analysisKey(s.ViewGeneration(), id, 'T')
		var after []byte
		if cursor != "" {
			after = analysisKey(s.ViewGeneration(), id, 'T', cursor)
		}
		rows, more, e := analysisPage[graph.AnalysisConcept](r, prefix, after, limit)
		if e != nil {
			return e
		}
		if more {
			next = rows[len(rows)-1].Token
		}
		tokens := make([]string, len(rows))
		for i, row := range rows {
			tokens[i] = row.Token
		}
		out, e = s.analysisConcepts(r, id, tokens, graph.AnalysisConceptForward)
		return e
	})
	if err != nil {
		return graph.AnalysisConceptQueryResult{}, "", err
	}
	return out, next, nil
}
func (s *store) LoadAnalysisBlob(id int64, c graph.AnalysisBlobComponent) (out []byte, found bool, err error) {
	if c != graph.AnalysisBlobAdjacency && c != graph.AnalysisBlobLeiden {
		return nil, false, invalid("invalid analysis blob component")
	}
	err = s.analysisRead(s.analysisContext(), id, func(r baseRows) error {
		var e error
		out, found, e = analysisGet[[]byte](r, analysisKey(s.ViewGeneration(), id, analysisKind(graph.AnalysisComponent(c))))
		return e
	})
	if err != nil {
		return nil, false, err
	}
	return out, found, nil
}
