package store_pebble

import (
	"context"
	"slices"

	"github.com/zzet/gortex/internal/graph"
)

// MarkRebuildSQLCallsiteIsolation compares the unique SQL function vote with
// and without held rows. A non-SQL function with the same name is not a vote.
func (b *BuildStore) MarkRebuildSQLCallsiteIsolation(ctx context.Context, language func(string) string, function func(*graph.Edge) string) error {
	p := rebuildFrameworkIsolation{b: b, language: language, cause: "sql-callsite"}
	view := b.RebuildView()
	return view.VisitEdges(ctx, func(e *graph.Edge) error {
		if e.Kind != graph.EdgeCalls {
			return nil
		}
		name := function(e)
		if name == "" {
			return nil
		}
		var held, live int
		var deferred []string
		if err := view.VisitRebuildHeldNameIDs(ctx, name, graph.KindFunction, func(id string) error {
			n, err := b.rebuildHeldNodeCapture(id)
			if err != nil || n == nil || !rebuildSQLCallsiteCandidate(n) {
				return err
			}
			held++
			lang, err := rebuildHeldLanguage(b.pending, id)
			if err == nil && !slices.Contains(deferred, lang) {
				deferred = append(deferred, lang)
			}
			return err
		}); err != nil || held == 0 {
			return err
		}
		var selected *graph.Node
		if err := view.VisitNameCandidates(ctx, name, []string{"sql"}, func(n *graph.Node) error {
			if rebuildSQLCallsiteCandidate(n) {
				live++
				selected = n
			}
			return nil
		}); err != nil {
			return err
		}
		if live > 1 || live == 0 && held > 1 {
			return nil // both votes leave the placeholder in place
		}
		for _, lang := range deferred {
			cause := "held-endpoint"
			if selected != nil {
				cause = p.cause // the held namesake takes away this live target
				if err := p.mark(ctx, selected.FilePath, lang, cause, cause); err != nil {
					return err
				}
			}
			if err := p.markEdge(ctx, e, lang, cause); err != nil {
				return err
			}
		}
		return nil
	})
}

// MarkRebuildEventChannelIsolation labels only live sites sharing a native
// topic ID with a dropped emitter or listener. Do not filter a held emitter
// by its workspace or transport: it still counts against fan-out and can
// supply the first transport, before the native pair's workspace check.
func (b *BuildStore) MarkRebuildEventChannelIsolation(ctx context.Context, language func(string) string, topic func(string) bool) error {
	p := rebuildFrameworkIsolation{b: b, language: language, cause: "event-channel"}
	return b.RebuildView().VisitEdges(ctx, func(e *graph.Edge) error {
		if e.Kind != graph.EdgeEmits && e.Kind != graph.EdgeListensOn || e.From == "" || !topic(e.To) {
			return nil
		}
		prefix := keyStrings(rebuildHoldoutKey('t', nil), e.To)
		return pendingVisit(ctx, b.pending, prefix, func(r row) error {
			lang, rest, err := readKeyString(r.key[len(prefix):])
			if err != nil || len(rest) != 0 {
				return invalid("framework held topic key")
			}
			if err := p.mark(ctx, e.FilePath, lang, p.cause, p.cause); err != nil {
				return err
			}
			n, err := b.RebuildView().Node(ctx, e.From)
			if err != nil || n == nil {
				return err
			}
			return p.mark(ctx, n.FilePath, lang, p.cause, p.cause)
		})
	})
}

// MarkRebuildVuexDispatchIsolation elects the target of a dropped marker in
// coverage scratch. Match the native kind, namespace, workspace, binding and
// same-file order, without inserting the held marker or action in the graph.
func (b *BuildStore) MarkRebuildVuexDispatchIsolation(ctx context.Context, language func(string) string, rules RebuildVuexDispatchRules) error {
	p := rebuildFrameworkIsolation{b: b, language: language, cause: "vuex-dispatch"}
	vote := rebuildStoreFactoryPass{rebuildCallMoves: rebuildCallMoves{
		b: b, prefix: rebuildVuexDispatchPrefix, rowBytes: rebuildStoreFactoryRowBytes, label: p.cause,
	}}
	return p.scratch(ctx, vote.prefix, func() error {
		visitMarkers := func(visit func(string, *graph.Edge, rebuildStoreDispatchCall) error) error {
			prefix := rebuildHoldoutKey('v', nil)
			return pendingVisit(ctx, b.pending, prefix, func(r row) error {
				lang, _, err := readKeyString(r.key[len(prefix):])
				if err != nil {
					return err
				}
				e, err := decodeEdge(r.value)
				if err != nil {
					return err
				}
				kind, member, _ := rules.Stub(e)
				if kind == "" {
					return nil
				}
				getter, _ := e.Meta["store_binding"].(string)
				return visit(lang, e, rebuildStoreDispatchCall{group: kind, member: member, getter: getter})
			})
		}
		if err := visitMarkers(func(_ string, _ *graph.Edge, call rebuildStoreDispatchCall) error {
			if call.getter != "" {
				if err := vote.put(vote.key('b', call.getter), nil); err != nil {
					return err
				}
			}
			return vote.put(vote.key('u', call.group, call.member), nil)
		}); err != nil {
			return err
		}
		offer := func(n *graph.Node) error {
			if rebuildStoreFactoryGetterKind(n.Kind) && n.Name != "" && n.FilePath != "" && rules.Getter(n, n.Name) {
				wanted, err := vote.present(vote.key('b', n.Name))
				if err != nil {
					return err
				}
				if wanted {
					if err := vote.addUnique(vote.key('t', n.Name), n.FilePath); err != nil {
						return err
					}
				}
			}
			if n.Kind != graph.KindFunction && n.Kind != graph.KindMethod {
				return nil
			}
			kind, member := rules.Action(n)
			if kind == "" {
				return nil
			}
			cohort := vote.key('u', kind, member)
			wanted, err := vote.present(cohort)
			if err != nil || !wanted {
				return err
			}
			for _, key := range rebuildStoreScopeKeys(cohort, len(vote.prefix), 'a', n) {
				if err := vote.addUnique(key, n.ID); err != nil {
					return err
				}
			}
			return nil
		}
		if err := b.RebuildView().VisitNodes(ctx, offer); err != nil {
			return err
		}
		if err := b.visitRebuildHeldNodes(ctx, func(n *graph.Node, _ string, _ []byte) error { return offer(n) }); err != nil {
			return err
		}
		return visitMarkers(func(lang string, e *graph.Edge, call rebuildStoreDispatchCall) error {
			pick, err := vote.electWithCaller(call, true, func() (*graph.Node, error) {
				n, err := b.rebuildHeldNodeCapture(e.From)
				if err != nil || n != nil {
					return n, err
				}
				return b.RebuildView().Node(ctx, e.From)
			})
			if err != nil || pick.target == "" || pick.target == e.To {
				return err
			}
			target, err := b.RebuildView().Node(ctx, pick.target)
			if err != nil || target == nil {
				return err
			}
			// The held marker has no live predecessor/receipt proof at this
			// turn. Label the elected target file once, not a claimed edge key.
			return p.mark(ctx, target.FilePath, lang, p.cause, p.cause)
		})
	})
}
