package store_pebble

import (
	"reflect"

	"github.com/zzet/gortex/internal/graph"
)

var (
	_ graph.EdgePersister              = (*store)(nil)
	_ graph.EdgeMetaBatchPersister     = (*store)(nil)
	_ graph.EdgeTerminalStampPersister = (*store)(nil)
)

func (s *store) PersistEdgeAttributes(e *graph.Edge) {
	if e != nil {
		s.PersistEdgeAttributesBatch([]*graph.Edge{e})
	}
}
func (s *store) PersistEdgeAttributesBatch(edges []*graph.Edge) {
	if len(edges) == 0 {
		return
	}
	s.must(s.write(func(w *baseWrite) error {
		for _, e := range edges {
			if e == nil {
				continue
			}
			eid, err := w.lookupEdge(e)
			if err != nil {
				return err
			}
			if eid == 0 {
				continue
			}
			stored, err := w.edge(eid)
			if err != nil {
				return err
			}
			next := *stored
			next.Confidence, next.ConfidenceLabel = e.Confidence, e.ConfidenceLabel
			next.Origin, next.Tier, next.Meta = e.Origin, e.Tier, e.Meta
			if reflect.DeepEqual(stored, &next) {
				continue
			}
			if err := w.replaceEdgePayload(eid, &next); err != nil {
				return err
			}
		}
		return nil
	}))
}

// Terminal persistence changes exactly these two keys. Invalid or absent values
// remove their old stamp, matching the consumer's optional bool/string values.
func (s *store) PersistEdgeTerminalStamps(edges []*graph.Edge) {
	if len(edges) == 0 {
		return
	}
	s.must(s.write(func(w *baseWrite) error {
		for _, e := range edges {
			if e == nil {
				continue
			}
			eid, err := w.lookupEdge(e)
			if err != nil {
				return err
			}
			if eid == 0 {
				continue
			}
			stored, err := w.edge(eid)
			if err != nil {
				return err
			}
			if stored.Meta == nil {
				stored.Meta = make(map[string]any)
			}
			delete(stored.Meta, graph.EdgeMetaResolveTerminal)
			delete(stored.Meta, graph.EdgeMetaResolveTerminalReason)
			if terminal, ok := e.Meta[graph.EdgeMetaResolveTerminal].(bool); ok {
				stored.Meta[graph.EdgeMetaResolveTerminal] = terminal
			}
			if reason, ok := e.Meta[graph.EdgeMetaResolveTerminalReason].(string); ok {
				stored.Meta[graph.EdgeMetaResolveTerminalReason] = reason
			}
			if err := w.replaceEdgePayload(eid, stored); err != nil {
				return err
			}
		}
		return nil
	}))
}
func (w *baseWrite) replaceEdgePayload(eid uint64, e *graph.Edge) error {
	from, err := w.local(logicalKey(e.From))
	if err != nil {
		return err
	}
	to, err := w.local(logicalKey(e.To))
	if err != nil {
		return err
	}
	raw, err := encodeEdge(e, from, to, w.intern)
	if err != nil {
		return err
	}
	return w.b.Set(numberKey('E', eid), raw, nil)
}
