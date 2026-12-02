package resolver

import (
	"errors"
	"iter"

	"github.com/zzet/gortex/internal/graph"
)

// Function-as-value callback gate.
//
// A large class of real call relationships is wired by passing a function as a
// *value* — registering a handler (`router.Get("/x", handler)`), a callback
// (`list.forEach(process)`), an observer (`signal.connect(onChange)`) — rather
// than calling it directly. The per-language extractors capture each such
// value-position identifier as a placeholder reference edge
// (To = "unresolved::fnvalue::<name>", Meta via="callback_candidate",
// fn_value_name=<name>); see EmitFnValueCandidates in the languages package.
//
// Capture alone floods: every bare identifier in a value position is a
// candidate, and most are locals, parameters, or builtins, not functions. This
// gate is the other half of the pair — it binds each candidate to a real
// function/method in the SAME FILE and drops the rest, so an unbound identifier
// never becomes an edge.
//
// Beat: the landed edge rides a provenance TIER (OriginASTInferred — a
// scope-bound name resolution, strictly above text_matched) so callback edges
// are min_tier-filterable like every other Gortex edge, instead of carrying a
// single flat heuristic flag. The per-language value-position capture lands on
// top of this skeleton.
const (
	// SynthFnValueCallback is the provenance tag for a bound callback edge.
	SynthFnValueCallback = "fn-value-callback"

	// fnValueCandidateVia marks an extractor-emitted placeholder awaiting the
	// gate; fnValueRegistrationVia marks the bound edge the gate lands.
	fnValueCandidateVia    = "callback_candidate"
	fnValueRegistrationVia = "callback_registration"

	// metaFnValueName carries the captured bare identifier on both the
	// placeholder and the bound edge.
	metaFnValueName = "fn_value_name"
)

// ResolveFnValueCallbacks binds each captured function-as-value placeholder to a
// same-file function/method and lands a tiered callback-registration reference
// edge, dropping any candidate that does not resolve to a real function. It is a
// full-recompute, idempotent synthesizer: graph.AddEdge dedupes and
// graph.EvictFile drops the edges on reindex. Returns the number of edges
// landed.
func ResolveFnValueCallbacks(g graph.Store) int { return resolveFnValueCallbacks(g, nil) }

// ResolveFnValueCallbacksScoped is the incremental counterpart of
// ResolveFnValueCallbacks: it gates only the callback candidates that originate
// in the given changed repos, leaving an unchanged repo's already-bound
// registrations on disk (they were never dropped). A nil scope gates the whole
// graph, so ResolveFnValueCallbacks and the whole-index path stay identical.
//
// Only the CANDIDATE scan is scoped. A candidate placeholder lives in (is
// emitted from) the repo that declared the registration, so a changed repo owns
// exactly the candidates whose binding its reindex dropped. RESOLUTION stays
// whole-graph — the resolve helpers below scan the entire graph by name — so a
// changed-repo callback still binds to a handler that lives in an unchanged repo.
func ResolveFnValueCallbacksScoped(g graph.Store, scope map[string]bool) int {
	return resolveFnValueCallbacks(g, scope)
}

func resolveFnValueCallbacks(g graph.Store, scope map[string]bool) int {
	return resolveFnValueCallbacksWithPrior(g, scope, nil)
}

// resolveFnValueCallbacksWithPrior is resolveFnValueCallbacks that republishes
// the prior registrations of every candidate a save cannot have moved
// (FnValuePrior) instead of resolving it again.
func resolveFnValueCallbacksWithPrior(g graph.Store, scope map[string]bool, prior *FnValuePrior) int {
	if g == nil {
		return 0
	}

	window := graph.R51ElectionWindow()
	election := newR51FnValueElection(g, window)
	var revision uint64
	if election != nil {
		revision = election.revision
	}
	versioned := election != nil && election.currentRevision != nil
	graph.R51Observe("fn-value", "scan-begin", func() map[string]any {
		return map[string]any{"repo_scope": scope, "window": window, "revision": revision, "versioned": versioned}
	})

	// Finish the candidate cursor before opening the callable projection or
	// writing synthesized edges. Besides avoiding store re-entry, this lets the
	// same candidate order feed both the compact and compatibility paths.
	var candidates []*graph.Edge
	scanOrdinal := 0
	collect := func(edge *graph.Edge) {
		ordinal := scanOrdinal
		scanOrdinal++
		graph.R51Observe("fn-value", "scan-input", func() map[string]any {
			return map[string]any{"window": window, "scan_ordinal": ordinal, "input": graph.R51Edge(edge)}
		})
		if edge == nil || edge.Meta == nil {
			return
		}
		if via, _ := edge.Meta["via"].(string); via != fnValueCandidateVia {
			return
		}
		name, _ := edge.Meta[metaFnValueName].(string)
		if name == "" || isFnValueNonTarget(name) {
			graph.R51Observe("fn-value", "scan-no-offer", func() map[string]any {
				return map[string]any{
					"input": graph.R51Edge(edge), "outcome": "excluded-name", "next_candidate_ordinal": len(candidates),
				}
			})
			return
		}
		graph.R51Observe("fn-value", "scan-kept", func() map[string]any {
			return map[string]any{"window": window, "scan_ordinal": ordinal, "candidate_ordinal": len(candidates)}
		})
		candidates = append(candidates, edge)
	}
	if scope == nil {
		// The gate needs only the placeholders parked in the fn-value namespace,
		// not every reference edge. The Meta predicate remains in collect because
		// a non-candidate edge can share that namespace.
		edges := g.EdgesByKind(graph.EdgeReferences)
		if fp, ok := g.(graph.FnValuePlaceholderScanner); ok {
			edges = fp.FnValuePlaceholderEdges()
			if observed, ok := g.(interface { R51FnValuePlaceholderEdges(uint64) iter.Seq[*graph.Edge] }); window != 0 && ok {
				edges = observed.R51FnValuePlaceholderEdges(window)
			}
		}
		for edge := range edges {
			collect(edge)
		}
	} else {
		// Scoped: walk only changed repositories' source-owned edges.
		for prefix := range scope {
			if prefix == "" {
				continue
			}
			for _, edge := range g.GetRepoEdges(prefix) {
				if edge != nil && edge.Kind == graph.EdgeReferences {
					collect(edge)
				}
			}
		}
	}
	quiet := election.quiet()
	graph.R51Observe("fn-value", "scan-closed", func() map[string]any {
		return map[string]any{"window": window, "scan_count": scanOrdinal, "candidates": len(candidates), "cold_unscoped": scope == nil && prior == nil, "quiet": quiet, "revision": revision}
	})
	return resolveFnValueCandidatesWindow(g, candidates, prior, election)
}

// resolveFnValueCandidatesWindow gates collected candidates and lands their registrations.
func resolveFnValueCandidatesWindow(g graph.Store, candidates []*graph.Edge, prior *FnValuePrior, election *r51FnValueElection) int {
	var window uint64
	if election != nil {
		window = election.window
	}
	graph.R51Observe("fn-value", "gate-begin", func() map[string]any {
		_, batched := g.(*frameworkEdgeBatchStore)
		_, scoped := r51FnValueUnbatch(g).(*frameworkScopedStore)
		return map[string]any{"window": window, "candidates": len(candidates), "incremental_prior": prior != nil, "framework_batch": batched, "framework_scoped": scoped}
	})
	if len(candidates) == 0 {
		election.requireQuiet()
		graph.R51Observe("fn-value", "gate-end", func() map[string]any {
			return map[string]any{"window": window, "offers": 0}
		})
		return 0
	}

	var landed []*graph.Edge
	var resolveOrdinals []int
	if prior != nil {
		changed := prior.changedNames(g, election)
		resolve := candidates[:0:0]
		for ordinal, edge := range candidates {
			name, _ := edge.Meta[metaFnValueName].(string)
			if election != nil {
				election.candidate = ordinal
				election.observe("prior-input", func() map[string]any {
					return map[string]any{"input": graph.R51Edge(edge), "name": name}
				})
			}
			regs, ok := prior.reusable(edge, name, changed, election)
			if !ok {
				resolve = append(resolve, edge)
				if election != nil {
					resolveOrdinals = append(resolveOrdinals, ordinal)
				}
				continue
			}
			seenTarget := make(map[string]struct{}, len(regs))
			for row, reg := range regs {
				if _, dup := seenTarget[reg.To]; dup || reg.To == edge.From {
					election.priorRow(row, reg, "duplicate-or-self-target", -1)
					continue
				}
				seenTarget[reg.To] = struct{}{}
				election.priorRow(row, reg, "republished", len(landed))
				landed = append(landed, republishFnValueRegistration(reg, edge))
			}
			election.observe("prior-closed", func() map[string]any {
				return map[string]any{"examined_count": len(regs), "skipped_count": 0}
			})
		}
		fnValueReused.Add(int64(len(candidates) - len(resolve)))
		candidates = resolve
	}
	fnValueResolved.Add(int64(len(candidates)))

	sameFileTarget := newFnValueSameFileTargetLookupWindow(g, candidates, window)
	// Resolve global names lazily. Most candidates bind within their file, so a
	// pass-wide FindNodesByNames prefetch decodes and retains a much larger node
	// set than the gate uses. The memo still collapses repeated positive and
	// negative lookups to one bounded store query per distinct global name.
	nameMemo := make(map[string][]*graph.Node)
	prefetchCertainFnValueNames(g, candidates, nameMemo, election)
	for ordinal, edge := range candidates {
		if resolveOrdinals != nil {
			ordinal = resolveOrdinals[ordinal]
		}
		if election != nil {
			election.candidate = ordinal
		}
		name, _ := edge.Meta[metaFnValueName].(string)
		// Resolution scope depends on the captured form. A special form's
		// receiver hint (`<self>` / a concrete type) binds the member against
		// that type's methods; a plain candidate binds same-file.
		recvHint, _ := edge.Meta["fn_ref_recv_hint"].(string)
		ungated, _ := edge.Meta["fn_value_ungated"].(bool)
		skipGate, _ := edge.Meta["skip_gate"].(bool)
		graph.R51Observe("fn-value", "candidate", func() map[string]any {
			return map[string]any{
				"window": window, "candidate_ordinal": ordinal, "input": graph.R51Edge(edge), "name": name,
				"receiver_hint": recvHint, "ungated": ungated, "skip_gate": skipGate,
			}
		})
		var targets []string
		r51Branch := "same-file"
		sameFileConsulted := false
		w3SameFileTarget := ""
		conf := 0.6
		origin := graph.OriginASTInferred
		switch {
		case skipGate:
			r51Branch = "skip-gate"
			target := ""
			if recvHint != "" {
				target = resolveMemberByTypeMemo(g, recvHint, name, nameMemo, election)
			}
			if target == "" {
				target = uniqueFnValueMatchMemo(g, name, nil, nameMemo, election)
			}
			targets, conf = appendTarget(nil, target), 0.5
		case recvHint == "<self>":
			r51Branch = "receiver-self"
			if targets = resolveFnValueSelfMembersMemo(g, edge.From, name, nameMemo, election); len(targets) > 0 {
				conf, origin = 0.85, graph.OriginASTResolved
			} else {
				sameFileConsulted = true
				w3SameFileTarget = sameFileTarget(edge.FilePath, name)
				targets = appendTarget(nil, w3SameFileTarget)
			}
		case recvHint != "":
			r51Branch = "receiver-all"
			if targets = resolveMembersByTypeMemo(g, recvHint, name, nameMemo, election); len(targets) > 0 {
				conf, origin = 0.85, graph.OriginASTResolved
			} else if ungated {
				r51Branch = "receiver-cross-module-fallback"
				targets = appendTarget(nil, resolveFnValueCrossModuleMemo(g, name, nameMemo, election))
				conf = 0.45
			}
		default:
			sameFileConsulted = true
			w3SameFileTarget = sameFileTarget(edge.FilePath, name)
			targets = appendTarget(nil, w3SameFileTarget)
			if len(targets) == 0 && ungated {
				r51Branch = "same-file-cross-module-fallback"
				targets = appendTarget(nil, resolveFnValueCrossModuleMemo(g, name, nameMemo, election))
				conf = 0.45
			}
		}
		// An overload set is a genuine ambiguity — exactly one member is the
		// real target and the graph cannot say which — so each edge in the set
		// rides the inferred tier at reduced confidence rather than claiming
		// the resolved-match certainty a lone hit earns.
		if len(targets) > 1 {
			conf, origin = 0.6, graph.OriginASTInferred
		}
		graph.R51Observe("fn-value", "candidate-election", func() map[string]any {
			return map[string]any{
				"window": window, "candidate_ordinal": ordinal, "elected_targets": targets, "branch": r51Branch, "same_file_target": w3SameFileTarget,
				"no_target": len(targets) == 0, "same_file_consulted": sameFileConsulted,
			}
		})
		for targetOrdinal, target := range targets {
			if target == "" || target == edge.From {
				graph.R51Observe("fn-value", "candidate-no-offer", func() map[string]any {
					return map[string]any{
						"window": window, "candidate_ordinal": ordinal, "target_ordinal": targetOrdinal, "target": target,
						"outcome": "empty-or-self-target",
					}
				})
				continue
			}
			meta := map[string]any{
				"via":             fnValueRegistrationVia,
				metaFnValueName:   name,
				MetaSynthesizedBy: SynthFnValueCallback,
				MetaProvenance:    ProvenanceHeuristic,
			}
			if form, _ := edge.Meta["fn_ref_form"].(string); form != "" {
				meta["fn_ref_form"] = form
			}
			if len(targets) > 1 {
				meta["overload_set"] = len(targets)
			}
			graph.R51Observe("fn-value", "candidate-offer", func() map[string]any {
				return map[string]any{
					"window": window, "candidate_ordinal": ordinal, "target_ordinal": targetOrdinal, "target": target,
					"offer_ordinal": len(landed),
				}
			})
			landed = append(landed, &graph.Edge{
				From:            edge.From,
				To:              target,
				Kind:            graph.EdgeReferences,
				FilePath:        edge.FilePath,
				Line:            edge.Line,
				Confidence:      conf,
				ConfidenceLabel: graph.ConfidenceLabelFor(graph.EdgeReferences, conf),
				Origin:          origin,
				Meta:            meta,
			})
			if graph.W3NativeOrder != nil && w3SameFileTarget == target {
				graph.W3NativeOrder("#47", "registration", [2]string{edge.FilePath, name}, map[string]any{
					"placeholder": graph.W3NativeOrderEdge(edge), "registration": graph.W3NativeOrderEdge(landed[len(landed)-1]), "receiver_hint": recvHint,
				})
			}
		}
	}

	// One bounded AddBatch per chunk instead of an AddEdge per edge: on a
	// disk-backed store the per-edge form is one ACID round-trip each.
	if election != nil {
		quiet := election.quiet()
		graph.R51Observe("fn-value", "pre-write", func() map[string]any {
			return map[string]any{"window": window, "scan_revision": election.revision, "quiet": quiet}
		})
		if !quiet {
			graph.R51Abort(errors.New("R51 callback election: no quiet mutation revision"))
		}
	}
	const fnValueAddBatchChunk = 4096
	for start := 0; start < len(landed); start += fnValueAddBatchChunk {
		end := start + fnValueAddBatchChunk
		if end > len(landed) {
			end = len(landed)
		}
		batch := graph.R51ElectionWindow()
		graph.R51Observe("fn-value", "add-batch", func() map[string]any {
			offers := make([]any, 0, end-start)
			for _, edge := range landed[start:end] {
				offers = append(offers, graph.R51Edge(edge))
			}
			return map[string]any{"window": window, "batch": batch, "first_offer_ordinal": start, "offers": offers}
		})
		graph.R51AddBatch(g, batch, nil, landed[start:end])
	}
	graph.R51Observe("fn-value", "gate-end", func() map[string]any {
		return map[string]any{"window": window, "offers": len(landed)}
	})
	return len(landed)
}

type fnValueFileName struct {
	file string
	name string
}

// newFnValueSameFileTargetLookup indexes only the (file,name) pairs requested
// by this pass through the existing metadata-free callable projection. A pair
// with more than one callable falls back to the legacy GetFileNodes order, so
// overloads and malformed duplicate declarations remain byte-identical.
func newFnValueSameFileTargetLookup(g graph.Store, candidates []*graph.Edge) func(string, string) string {
	return newFnValueSameFileTargetLookupWindow(g, candidates, graph.R51ElectionWindow())
}

func newFnValueSameFileTargetLookupWindow(g graph.Store, candidates []*graph.Edge, window uint64) func(string, string) string {
	var revision func() uint64
	var initial uint64
	if window != 0 {
		if revision = r51FnValueRevision(g); revision != nil {
			initial = revision()
		}
	}
	quiet := func() bool { return revision != nil && revision() == initial }
	fileNodes := map[string][]*graph.Node{}
	var w3Recorded map[fnValueFileName]bool
	if graph.W3NativeOrder != nil { w3Recorded = make(map[fnValueFileName]bool) }
	legacy := func(filePath, name string) string {
		graph.R51Observe("fn-value", "lookup", func() map[string]any {
			return map[string]any{"window": window, "scope": "same-file-legacy", "file": filePath, "name": name}
		})
		nodes, ok := fileNodes[filePath]
		if !ok {
			nodes = g.GetFileNodes(filePath)
			fileNodes[filePath] = nodes
		}
		selected, examined := resolveFnValueNameOccurrence(nodes, name)
		stable := quiet()
		graph.R51Observe("fn-value", "legacy-closed", func() map[string]any {
			rows := make([]map[string]any, 0)
			for i, n := range nodes {
				rows = append(rows, map[string]any{"ordinal": i, "node": graph.R51Node(n)})
			}
			return map[string]any{"window": window, "file": filePath, "name": name, "candidates": rows,
				"selected": selected, "examined_count": examined, "skipped_count": len(nodes)-examined, "cached": ok, "revision": initial, "quiet": stable}
		})
		key := fnValueFileName{file: filePath, name: name}
		if w3Recorded != nil && !w3Recorded[key] && selected != "" {
			w3Recorded[key] = true
			var w3Candidates []*graph.Node
			for _, n := range nodes {
				if n != nil && n.Name == name && (n.Kind == graph.KindFunction || n.Kind == graph.KindMethod) {
					w3Candidates = append(w3Candidates, n)
				}
			}
			if len(w3Candidates) > 1 {
				graph.W3NativeOrder("#47", "same-file-lookup", [2]string{filePath, name},
					map[string]any{"candidates": w3Candidates, "selected": selected, "plan": graph.W3NativeOrderLookup(g, "file", []string{filePath})})
			}
		}
		return selected
	}

	sequencer, ok := g.(graph.CallableBindingNodeSequencer)
	if !ok {
		return legacy
	}
	wanted := make(map[fnValueFileName]struct{}, len(candidates))
	for _, edge := range candidates {
		if edge == nil || edge.Meta == nil {
			continue
		}
		recvHint, _ := edge.Meta["fn_ref_recv_hint"].(string)
		skipGate, _ := edge.Meta["skip_gate"].(bool)
		if skipGate || (recvHint != "" && recvHint != "<self>") {
			continue
		}
		name, _ := edge.Meta[metaFnValueName].(string)
		wanted[fnValueFileName{file: edge.FilePath, name: name}] = struct{}{}
	}

	targets := make(map[fnValueFileName]string, len(wanted))
	ambiguous := make(map[fnValueFileName]struct{})
	seq := sequencer.CallableBindingNodesSeq(graph.KindFunction, graph.KindMethod)
	witnessed := false
	if probe, ok := r51FnValueUnbatch(g).(graph.R51CallableProbe); window != 0 && ok {
		keys := make(map[[2]string]struct{}, len(wanted))
		for key := range wanted { keys[[2]string{key.file, key.name}] = struct{}{} }
		seq = probe.R51CallableBindingNodesSeq(window, keys, graph.KindFunction, graph.KindMethod)
		witnessed = true
	}
	ordinal := 0
	var counts map[fnValueFileName]int
	if window != 0 { counts = make(map[fnValueFileName]int, len(wanted)) }
	for node := range seq {
		nativeOrdinal := ordinal
		ordinal++
		key := fnValueFileName{file: node.FilePath, name: node.Name}
		if _, requested := wanted[key]; !requested {
			continue
		}
		if window != 0 { counts[key]++ }
		prior, found := targets[key]
		_, wasAmbiguous := ambiguous[key]
		graph.R51Observe("fn-value", "projection-candidate", func() map[string]any {
			return map[string]any{"window": window, "ordinal": nativeOrdinal, "node_projection": node,
				"pair_ordinal": counts[key]-1, "became_ambiguous": found && prior != node.ID && !wasAmbiguous}
		})
		if found && prior != node.ID {
			ambiguous[key] = struct{}{}
		} else if !found {
			targets[key] = node.ID
		}
	}
	if window != 0 {
		stable := quiet()
		for key := range wanted {
			_, ambig := ambiguous[key]
			graph.R51Observe("fn-value", "projection-pair-closed", func() map[string]any {
				return map[string]any{"window": window, "file": key.file, "name": key.name, "count": counts[key],
					"ambiguous": ambig, "first_id": targets[key], "native_count": ordinal, "witnessed": witnessed,
					"revision": initial, "quiet": stable}
			})
		}
	}
	return func(filePath, name string) string {
		key := fnValueFileName{file: filePath, name: name}
		if _, needsLegacyOrder := ambiguous[key]; needsLegacyOrder {
			return legacy(filePath, name)
		}
		selected := targets[key]
		stable := quiet()
		graph.R51Observe("fn-value", "projection-result", func() map[string]any {
			return map[string]any{"window": window, "file": filePath, "name": name, "selected": selected, "revision": initial, "quiet": stable}
		})
		return selected
	}
}

// resolveFnValueName returns the ID of a function or method named name among
// fileNodes (the caller's already-fetched same-file node list), or "" when
// none exists. Same-file scope is the conservative default; per-language
// capture extends the gate with imported-symbol and C-family file-scope
// rules on top of this skeleton.
func resolveFnValueName(fileNodes []*graph.Node, name string) string {
	selected, _ := resolveFnValueNameOccurrence(fileNodes, name)
	return selected
}

func resolveFnValueNameOccurrence(fileNodes []*graph.Node, name string) (string, int) {
	if name == "" {
		return "", 0
	}
	for i, n := range fileNodes {
		if n == nil {
			continue
		}
		if n.Name != name {
			continue
		}
		if n.Kind == graph.KindFunction || n.Kind == graph.KindMethod {
			r51FnValueCallable("selected-first", n)
			return n.ID, i+1
		}
	}
	graph.R51Observe("fn-value", "lookup-empty", func() map[string]any {
		return map[string]any{"name": name}
	})
	return "", len(fileNodes)
}

func r51FnValueCallable(outcome string, n *graph.Node) {
	graph.R51Observe("fn-value", "callable", func() map[string]any {
		return map[string]any{"outcome": outcome, "node": graph.R51Node(n)}
	})
}

// resolveUniqueFnValue returns the ID of the sole function/method named name in
// the repo, or "" when none or more than one exists (unique-or-drop). The
// shared repo-wide resolution rule for qualified-path and gate-skipping
// (curated-HOF string) function values. Prototype declarations of the name
// never make it ambiguous — see uniqueFnValueMatchMemo.
func resolveUniqueFnValue(g graph.Store, name string) string {
	return uniqueFnValueMatchMemo(g, name, nil, nil, nil)
}

// resolveFnValueCrossModuleMemo binds a function value to a uniquely-named
// function/method anywhere in the repo, skipping any candidate with file-local
// linkage (a C/C++ `static` function, stamped scope_static): such a definition
// is invisible outside its translation unit, so a cross-module reference can
// never target it, and a same-named static in an unrelated file must not make
// the name look ambiguous. The same-file path is preferred by the caller; this
// is the cross-module fallback. A shared per-pass FindNodesByName memo collapses
// repeated lookups of the same name (nil disables memoization).
func resolveFnValueCrossModuleMemo(g graph.Store, name string, memo map[string][]*graph.Node, election *r51FnValueElection) string {
	return uniqueFnValueMatchMemo(g, name, isFileLocalLinkage, memo, election)
}

// findNodesByNameMemo wraps g.FindNodesByName with an optional per-pass cache.
// The gate calls it for the same registration names many times; caching the
// result collapses those to one backend lookup per distinct name. Safe only
// within a pass that does not add or remove nodes between lookups. A nil memo
// forwards straight through, so non-pass callers see identical behaviour.
func findNodesByNameMemo(g graph.Store, name string, memo map[string][]*graph.Node, election *r51FnValueElection, scope, receiver string) []*graph.Node {
	nodes, cached := memo[name]
	if !cached {
		nodes = g.FindNodesByName(name)
		if memo != nil {
			memo[name] = nodes
		}
	}
	if election != nil {
		if !cached {
			election.recordNameRead(graph.R51ElectionWindow(), "FindNodesByName", name, 0, true, nodes)
		}
		read, ok := election.nameReads[name]
		if !ok {
			graph.R51Abort(errors.New("R51 callback election: unbound name memo"))
		}
		election.observe("name-lookup", func() map[string]any {
			return map[string]any{"scope": scope, "receiver": receiver, "name": name, "read": read, "memo_hit": cached, "returned_count": len(nodes)}
		})
	}
	return nodes
}

// uniqueFnValueMatchMemo is the shared unique-or-drop scan over every
// function/method named name, with an optional per-node exclusion and a shared
// per-pass FindNodesByName memo (nil disables memoization).
//
// A C-family forward declaration (`void strlenCommand(client *c);` in a
// header, stamped Meta["prototype"]) names the SAME extern symbol as its
// definition, not a competitor — C has one flat namespace per linked program.
// Counting it as a distinct candidate made every prototyped function
// permanently ambiguous (definition + header declaration = two nodes), which
// silently dropped the entire generated-command-table reference surface: a
// codebase that declares its handlers in a shared header is exactly the
// codebase that wires them through a table. Definitions therefore win:
// prototypes are consulted only when no definition matches at all (the
// definition's translation unit isn't indexed), and then under the same
// unique-or-drop rule.
func uniqueFnValueMatchMemo(g graph.Store, name string, exclude func(*graph.Node) bool, memo map[string][]*graph.Node, election *r51FnValueElection) string {
	scope := "global-unique"
	if exclude != nil {
		scope = "cross-module-unique"
	}
	def, proto := "", ""
	nodes := findNodesByNameMemo(g, name, memo, election, scope, "")
	for i, n := range nodes {
		if n == nil {
			election.nameRow(scope, i, "nil")
			continue
		}
		if n.Kind != graph.KindFunction && n.Kind != graph.KindMethod {
			election.nameRow(scope, i, "not-callable")
			continue
		}
		if exclude != nil && exclude(n) {
			election.nameRow(scope, i, "excluded-linkage")
			continue
		}
		if isPrototypeDecl(n) {
			election.nameRow(scope, i, "prototype")
			if proto != "" && proto != n.ID {
				proto = ambiguousFnValue
			} else {
				proto = n.ID
			}
			continue
		}
		if def != "" && def != n.ID {
			election.nameRow(scope, i, "ambiguous-definition")
			election.lookupClosed(scope, len(nodes), i+1, "ambiguous-definition", "")
			return "" // two real definitions — genuinely ambiguous
		}
		election.nameRow(scope, i, "definition")
		def = n.ID
	}
	if def != "" {
		election.lookupClosed(scope, len(nodes), len(nodes), "exhausted-definition", def)
		return def
	}
	if proto == ambiguousFnValue {
		election.lookupClosed(scope, len(nodes), len(nodes), "exhausted-ambiguous-prototype", "")
		return ""
	}
	election.lookupClosed(scope, len(nodes), len(nodes), "exhausted", proto)
	return proto
}

// ambiguousFnValue is a sentinel marking a name matched by more than one
// prototype declaration; it can never collide with a real node ID because the
// ID convention is "<file>::<name>".
const ambiguousFnValue = "\x00ambiguous"

// isPrototypeDecl reports whether a node is a C-family forward declaration
// (stamped Meta["prototype"] by the extractor) rather than a definition.
func isPrototypeDecl(n *graph.Node) bool {
	if n.Meta == nil {
		return false
	}
	v, _ := n.Meta["prototype"].(bool)
	return v
}

// isFileLocalLinkage reports whether a node was stamped with translation-unit
// (C/C++ static) linkage, so it cannot be the target of a cross-module value
// reference.
func isFileLocalLinkage(n *graph.Node) bool {
	if n.Meta == nil {
		return false
	}
	v, _ := n.Meta["scope_static"].(bool)
	return v
}

// resolveMemberByType binds member to a uniquely-named method of typeName
// (matched via Meta["receiver"]), or "" when none or more than one matches.
// Shared scope rule for `Foo::bar`-style references and self-member resolution.
func resolveMemberByType(g graph.Store, typeName, member string) string {
	return resolveMemberByTypeMemo(g, typeName, member, nil, nil)
}

// resolveMemberByTypeMemo is resolveMemberByType with a shared per-pass
// FindNodesByName memo (nil disables memoization).
func resolveMemberByTypeMemo(g graph.Store, typeName, member string, memo map[string][]*graph.Node, election *r51FnValueElection) string {
	const scope = "receiver-unique"
	if typeName == "" || member == "" {
		election.lookupClosed(scope, 0, 0, "missing-receiver-or-name", "")
		return ""
	}
	match := ""
	nodes := findNodesByNameMemo(g, member, memo, election, scope, typeName)
	for i, n := range nodes {
		if n == nil || n.Kind != graph.KindMethod {
			election.nameRow(scope, i, "not-method")
			continue
		}
		if recv, _ := n.Meta["receiver"].(string); recv != typeName {
			election.nameRow(scope, i, "wrong-receiver")
			continue
		}
		if match != "" && match != n.ID {
			election.nameRow(scope, i, "ambiguous-receiver-member")
			election.lookupClosed(scope, len(nodes), i+1, "ambiguous-receiver-member", "")
			return "" // ambiguous within the type — drop
		}
		election.nameRow(scope, i, "member")
		match = n.ID
	}
	election.lookupClosed(scope, len(nodes), len(nodes), "exhausted", match)
	return match
}

// resolveMembersByTypeMemo returns every method of typeName named member —
// the complete overload set, not the unique-or-drop single match
// resolveMemberByTypeMemo yields.
//
// In Java (and C#, Kotlin, C++) a type may declare one name several times, and
// a method reference such as `Type::handle` names the whole set: which overload
// applies is decided by the target functional interface's shape, which the
// graph does not model. Unique-or-drop therefore discarded the reference
// outright the moment a target was overloaded, leaving every overload with no
// incoming reference at all — so an overloaded method reached only through a
// method reference was reported dead. Binding the set keeps each overload
// reachable; the caller reduces confidence to mark the ambiguity.
func resolveMembersByTypeMemo(g graph.Store, typeName, member string, memo map[string][]*graph.Node, election *r51FnValueElection) []string {
	const scope = "receiver-all"
	if typeName == "" || member == "" {
		election.lookupClosed(scope, 0, 0, "missing-receiver-or-name", nil)
		return nil
	}
	var out []string
	seen := map[string]bool{}
	nodes := findNodesByNameMemo(g, member, memo, election, scope, typeName)
	for i, n := range nodes {
		if n == nil || n.Kind != graph.KindMethod {
			election.nameRow(scope, i, "not-method")
			continue
		}
		if recv, _ := n.Meta["receiver"].(string); recv != typeName {
			election.nameRow(scope, i, "wrong-receiver")
			continue
		}
		if seen[n.ID] {
			election.nameRow(scope, i, "duplicate-member")
			continue
		}
		election.nameRow(scope, i, "selected-member")
		seen[n.ID] = true
		out = append(out, n.ID)
	}
	election.lookupClosed(scope, len(nodes), len(nodes), "exhausted", out)
	return out
}

// resolveFnValueSelfMembersMemo binds a `this.m` / `self.m` member reference
// against the methods of the registration site's enclosing type, so it can
// never bind a coincidentally-named top-level function. Returns the full
// overload set. A shared per-pass FindNodesByName memo collapses repeated
// lookups (nil disables memoization).
func resolveFnValueSelfMembersMemo(g graph.Store, fromID, member string, memo map[string][]*graph.Node, election *r51FnValueElection) []string {
	from, cached := election.registrarNode(g, fromID)
	var recv string
	if from != nil && from.Meta != nil {
		recv, _ = from.Meta["receiver"].(string)
	}
	election.observe("self-receiver", func() map[string]any {
		return map[string]any{"registrar": fromID, "name": member, "node": graph.R51Node(from), "cached": cached, "receiver": recv}
	})
	if cached {
		// A scoped seed or remembered node predates this window; the current
		// revision cannot attest to the load that produced it.
		graph.R51Abort(errors.New("R51 callback election: unbound scoped registrar cache"))
	}
	if recv == "" {
		return nil
	}
	return resolveMembersByTypeMemo(g, recv, member, memo, election)
}

// appendTarget appends a resolved target ID to a list, skipping the empty
// "unresolved" sentinel so single-match paths compose with the set-valued ones.
func appendTarget(dst []string, target string) []string {
	if target == "" {
		return dst
	}
	return append(dst, target)
}

// isFnValueNonTarget reports whether name is a literal/keyword/builtin that
// can never be a captured function value, so the gate skips it before the
// same-file lookup. The set is deliberately small and language-agnostic; the
// per-language capture passes refine it with isGoBuiltinOrKeyword-style checks.
func isFnValueNonTarget(name string) bool {
	switch name {
	case "true", "false", "nil", "null", "none", "None", "undefined",
		"this", "self", "super", "new", "delete", "typeof", "void":
		return true
	}
	return false
}

// prefetchCertainFnValueNames reads, in one batch, the names the gate is
// certain to look up across the repository: a gate-skipping value and a
// member of a named receiver type. Every other candidate binds in its own
// file first and reads its name lazily only if that fails (an ungated
// fallback, a self member), so the batch holds exactly the rows the per-name
// reads would have decoded, in one round trip instead of one per name.
func prefetchCertainFnValueNames(g graph.Store, candidates []*graph.Edge, memo map[string][]*graph.Node, election *r51FnValueElection) {
	var names []string
	seen := make(map[string]struct{})
	for _, edge := range candidates {
		name, _ := edge.Meta[metaFnValueName].(string)
		if name == "" {
			continue
		}
		recvHint, _ := edge.Meta["fn_ref_recv_hint"].(string)
		skipGate, _ := edge.Meta["skip_gate"].(bool)
		if !skipGate && (recvHint == "" || recvHint == "<self>") {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	if len(names) == 0 {
		return
	}
	found := g.FindNodesByNames(names)
	var read uint64
	if election != nil {
		read = graph.R51ElectionWindow()
	}
	returnedKeys := 0
	for i, name := range names {
		nodes, present := found[name]
		memo[name] = nodes
		if election != nil {
			election.recordNameRead(read, "FindNodesByNames", name, i, present, nodes)
			if present {
				returnedKeys++
			}
		}
	}
	if election != nil {
		graph.R51Observe("fn-value", "prefetch-closed", func() map[string]any {
			return map[string]any{"window": election.window, "read": read, "requested_count": len(names), "returned_key_count": len(found), "revision": election.revision}
		})
		if returnedKeys != len(found) {
			graph.R51Abort(errors.New("R51 callback election: unrequested name in batch return"))
		}
	}
}

// The read token identifies one real name lookup (or the shared batch), not a
// consultation. Consultations join the frozen return by token and name and
// use their candidate ordinal and scope to close just the prefix they used.
type r51FnValueElection struct {
	window          uint64
	candidate       int
	revision        uint64
	currentRevision func() uint64
	nameReads       map[string]uint64
}

func newR51FnValueElection(g graph.Store, window uint64) *r51FnValueElection {
	if window == 0 {
		return nil
	}
	e := &r51FnValueElection{window: window, currentRevision: r51FnValueRevision(g), nameReads: make(map[string]uint64)}
	if e.currentRevision != nil {
		e.revision = e.currentRevision()
	}
	return e
}

func r51FnValueUnbatch(g graph.Store) graph.Store {
	for {
		batch, ok := g.(*frameworkEdgeBatchStore)
		if !ok {
			return g
		}
		g = batch.Store
	}
}

// Read the revision of the backend without changing Store method sets or the
// wrapper used for native reads. A scoped cache hit needs separate evidence.
func r51FnValueRevision(g graph.Store) func() uint64 {
	for {
		g = r51FnValueUnbatch(g)
		if scoped, ok := g.(*frameworkScopedStore); ok {
			g = scoped.Store
			continue
		}
		if versioned, ok := g.(interface{ MutationRevision() uint64 }); ok {
			return versioned.MutationRevision
		}
		return nil
	}
}

func (e *r51FnValueElection) quiet() bool {
	return e != nil && e.currentRevision != nil && e.currentRevision() == e.revision
}

func (e *r51FnValueElection) requireQuiet() {
	if e != nil && !e.quiet() {
		graph.R51Abort(errors.New("R51 callback election: no quiet mutation revision"))
	}
}

func (e *r51FnValueElection) registrarNode(g graph.Store, id string) (*graph.Node, bool) {
	if e != nil {
		if scoped, ok := r51FnValueUnbatch(g).(*frameworkScopedStore); ok {
			return scoped.getNode(id) // Same read as the wrapper, with its cache-hit bit.
		}
	}
	return g.GetNode(id), false
}

func (e *r51FnValueElection) observe(op string, data func() map[string]any) {
	if e == nil {
		return
	}
	graph.R51Observe("fn-value", op, func() map[string]any {
		row := data()
		row["window"], row["candidate_ordinal"] = e.window, e.candidate
		return row
	})
}

func (e *r51FnValueElection) recordNameRead(read uint64, method, name string, keyOrdinal int, present bool, nodes []*graph.Node) {
	e.nameReads[name] = read
	graph.R51Observe("fn-value", "name-read", func() map[string]any {
		return map[string]any{"window": e.window, "read": read, "method": method, "name": name, "key_ordinal": keyOrdinal,
			"present": present, "returned_count": len(nodes), "nil_slice": nodes == nil, "revision": e.revision}
	})
	for i, node := range nodes {
		graph.R51Observe("fn-value", "name-return-row", func() map[string]any {
			return map[string]any{"window": e.window, "read": read, "name": name, "ordinal": i, "node": graph.R51Node(node)}
		})
	}
}

func (e *r51FnValueElection) nameRow(scope string, ordinal int, outcome string) {
	e.observe("name-consulted-row", func() map[string]any {
		return map[string]any{"scope": scope, "ordinal": ordinal, "outcome": outcome}
	})
}

func (e *r51FnValueElection) lookupClosed(scope string, returned, examined int, stop string, selected any) {
	e.observe("name-lookup-closed", func() map[string]any {
		return map[string]any{"scope": scope, "returned_count": returned, "examined_count": examined,
			"skipped_count": returned - examined, "stop": stop, "selected": selected}
	})
}

func (e *r51FnValueElection) priorRow(ordinal int, reg *graph.Edge, outcome string, offer int) {
	e.observe("prior-registration", func() map[string]any {
		return map[string]any{"ordinal": ordinal, "registration": graph.R51Edge(reg), "outcome": outcome, "offer_ordinal": offer}
	})
}
