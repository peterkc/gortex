// W3 disposable Product publication reader. Never copy to the source branch.
package store_pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"

	"github.com/zzet/gortex/internal/graph"
)

// W3K3PublicationRead checks the already-open old and terminal snapshots.
func W3K3PublicationRead(ctx context.Context, old, current *Snapshot, beforeRaw []byte) (map[string]any, error) {
	before, err := decodeWitness(beforeRaw)
	if err != nil || before.Stage != StageRelations {
		return nil, fmt.Errorf("invalid K3 pinned Relations witness (stage %v): %v", before.Stage, err)
	}
	after, err := old.Publication()
	if err != nil {
		return nil, err
	}
	afterRaw, err := encodeWitness(after)
	if err != nil || !bytes.Equal(beforeRaw, afterRaw) {
		return nil, fmt.Errorf("K3 pinned Relations witness changed: %v", err)
	}
	var pending *ErrStagePending
	if err := old.RequireStage(StageContracts); !errors.As(err, &pending) || pending.Need != StageContracts || pending.Published != StageRelations {
		return nil, fmt.Errorf("K3 old Contracts check did not return typed Relations pending: %v", err)
	}
	w, err := current.Publication()
	if err != nil {
		return nil, err
	}
	if w.Stage != StageSearch || w.Version() != before.Version() {
		return nil, fmt.Errorf("K3 terminal witness does not match pinned input: %s", w.Stage)
	}
	if err := current.RequireStage(StageContracts); err != nil {
		return nil, err
	}
	nodes := make([][3]any, 0)
	for node := range current.NodesByKind(graph.KindContract) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		nodes = append(nodes, [3]any{"N", node.ID, node})
	}
	if err := current.ReadError(); err != nil {
		return nil, err
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i][1].(string) < nodes[j][1].(string) })
	// The normal rank reader returns no hits for a missing stats key. Require
	// the actual built stats row so missing cannot look like built-empty.
	stats, err := point(current, searchKey("stats"), func(raw []byte) (*searchStats, error) {
		s, err := searchReadStats(raw)
		return &s, err
	})
	if err != nil {
		return nil, err
	}
	if stats == nil {
		return nil, fmt.Errorf("K3 terminal Search stats missing")
	}
	search := make([][3]any, 0, 5)
	for _, query := range []string{"main", "OverlayFile", "GET", "POST", "http"} {
		hits, err := current.SearchSymbolsRepoScopedContext(ctx, query, nil, 50)
		if err != nil {
			return nil, err
		}
		bits := make([][2]any, len(hits))
		for i, hit := range hits {
			bits[i] = [2]any{hit.NodeID, math.Float64bits(hit.Score)}
		}
		search = append(search, [3]any{"hits", query, bits})
	}
	if err := current.ReadError(); err != nil {
		return nil, err
	}
	return map[string]any{
		"old_before": before, "old_after": after, "current": w,
		"old_pending": map[string]string{"requested": "Contracts", "available": "Relations", "kind": "ErrStagePending"},
		"contracts":   map[string]any{"state": "built", "rows": nodes},
		"search":      map[string]any{"state": "built", "rows": search},
	}, nil
}

// W3K3PinnedWitness returns the actual canonical witness from the same view
// the driver will retain until the terminal read.
func (s *Snapshot) W3K3PinnedWitness() ([]byte, error) {
	w, err := s.Publication()
	if err != nil {
		return nil, err
	}
	return encodeWitness(w)
}

func W3K3WritePublication(ctx context.Context, old, current *Snapshot, before []byte) error {
	row, err := W3K3PublicationRead(ctx, old, current, before)
	if err != nil {
		return err
	}
	return W3ProductRows("k3-publication-read.ndjson", false, func(enc *json.Encoder) error { return enc.Encode(row) })
}

// W3K3PublicationCoverage observes the actual D72 request boundary on a
// snapshot already opened by the Product publisher. Refusal is not parity.
func (s *Snapshot) W3K3PublicationCoverage(ctx context.Context) (map[string]any, error) {
	w, err := s.Publication()
	if err != nil {
		return nil, err
	}
	if w.Stage != StageRelations && w.Stage != StageContracts && w.Stage != StageSearch {
		return nil, fmt.Errorf("unexpected D72 coverage stage: %s", w.Stage)
	}
	held := []string{"gitignore", "json", "yaml"}
	if w.Relations == nil || !w.Relations.IsolationChecked || !slices.Equal(w.Relations.DeferredLanguages, held) || len(w.Relations.IsolationDependencies) != 0 {
		return nil, fmt.Errorf("D72 coverage witness does not declare the exact checked held census")
	}
	var partial *ErrLinksNotAvailable
	if err := s.RequireRelationCoverageContext(ctx, nil, nil); !errors.As(err, &partial) || !slices.Equal(partial.Languages, held) || len(partial.Affected) != 0 {
		return nil, fmt.Errorf("D72 all-language request did not return the exact typed refusal: %v", err)
	}
	selected := []string{"go", "javascript", "typescript"}
	if err := s.RequireRelationCoverageContext(ctx, selected, nil); err != nil {
		return nil, fmt.Errorf("D72 selected-language request refused: %w", err)
	}
	return map[string]any{
		"witness": w,
		"all": map[string]any{
			"request_languages": []string{}, "complete": false,
			"error_type": "ErrLinksNotAvailable", "languages": partial.Languages,
			"message": partial.Error(), "affected": []RebuildIsolationAffectedScope{},
		},
		"selected": map[string]any{"request_languages": selected, "complete": true},
	}, nil
}
