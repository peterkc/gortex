package store_pebble

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
)

// AuditRebuildStructuralIntegrity checks the persisted structural-target
// diagnostics for the exact source owner. It reads the pinned primary rows,
// not process telemetry or a different generation's endpoints.
func (s *Snapshot) AuditRebuildStructuralIntegrity(ctx context.Context, owner string, limit int) (graph.StructuralIntegrityExactAudit, error) {
	if err := s.RequireStage(StageRelations); err != nil {
		return graph.StructuralIntegrityExactAudit{}, err
	}
	if limit <= 0 {
		limit = 20 // native persisted-audit default
	}
	limit = min(limit, 100)
	out := graph.StructuralIntegrityExactAudit{Status: graph.StructuralAuditSupported}
	groups := make(map[graph.StructuralIntegrityExactGroup]uint64)
	repo := owner
	if repo == "" {
		repo = "unknown"
	}
	for n := range s.NodesLightInScopeSeq([]string{owner}, nil) {
		prefix := keyStrings([]byte{familyEdge, edgeOut}, n.ID)
		if err := scan(ctx, s, prefix, func(key, raw []byte) (bool, error) {
			e, err := decodeEdge(raw)
			if err != nil {
				return false, err
			}
			if !bytes.Equal(key, outEdgeKey(e, edgeIdentity(e))) {
				return false, invalid("structural audit edge differs from its key")
			}
			if _, cross := graph.BaseKindForCrossRepo(e.Kind); cross || e.CrossRepo {
				return true, nil
			}
			event, match := graph.StructuralIntegrityEventForEdge(graph.StructuralDropRead, graph.StructuralPathUnknown, repo, e)
			if !match {
				return true, nil
			}
			origin := strings.ToLower(strings.TrimSpace(e.Origin))
			if origin == "" {
				origin = "unknown"
			}
			runes := []rune(origin)
			origin = string(runes[:min(len(runes), 48)])
			groups[graph.StructuralIntegrityExactGroup{Repo: repo, Kind: e.Kind, Reason: event.Reason, Origin: origin}]++
			out.TotalRows++
			sample := graph.StructuralIntegrityExactSample{Repo: repo, Kind: e.Kind, Reason: event.Reason, Origin: origin,
				From: e.From, To: e.To, FilePath: e.FilePath, Line: e.Line}
			i, _ := slices.BinarySearchFunc(out.Samples, sample, compareIntegritySample)
			if i < limit {
				out.Samples = slices.Insert(out.Samples, i, sample)
				if len(out.Samples) > limit {
					out.Samples = out.Samples[:limit]
				}
			}
			return true, nil
		}); err != nil {
			return graph.StructuralIntegrityExactAudit{}, err
		}
	}
	if err := errors.Join(ctx.Err(), s.ReadError()); err != nil {
		return graph.StructuralIntegrityExactAudit{}, err
	}
	for group, count := range groups {
		group.Count = count
		out.Groups = append(out.Groups, group)
	}
	slices.SortFunc(out.Groups, func(a, b graph.StructuralIntegrityExactGroup) int {
		return cmp.Or(cmp.Compare(a.Repo, b.Repo), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Reason, b.Reason), cmp.Compare(a.Origin, b.Origin))
	})
	out.Truncated = out.TotalRows > uint64(limit)
	return out, nil
}

func compareIntegritySample(a, b graph.StructuralIntegrityExactSample) int {
	return cmp.Or(cmp.Compare(a.Repo, b.Repo), cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Reason, b.Reason), cmp.Compare(a.Origin, b.Origin),
		cmp.Compare(a.From, b.From), cmp.Compare(a.To, b.To), cmp.Compare(a.FilePath, b.FilePath), cmp.Compare(a.Line, b.Line))
}
