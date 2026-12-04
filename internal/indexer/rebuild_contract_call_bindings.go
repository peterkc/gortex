package indexer

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func rebuildCallReturnSite(c contracts.Contract, name string) store_pebble.RebuildCallReturnSite {
	return store_pebble.RebuildCallReturnSite{RepoPrefix: c.RepoPrefix, FilePath: c.FilePath, SymbolID: c.SymbolID, Name: name}
}

// The overlay keeps only ambiguous prepared sites until the field chooser
// has consumed them. A full map invalidates evidence, not the Product build.
type fallbackV7Sites struct {
	ids       map[store_pebble.RebuildCallReturnSite]string
	remaining int
}

func newFallbackV7Sites() *fallbackV7Sites {
	return &fallbackV7Sites{ids: make(map[store_pebble.RebuildCallReturnSite]string), remaining: 16 << 20}
}

func (s *fallbackV7Sites) remember(site store_pebble.RebuildCallReturnSite, id string) {
	charge := 128 + len(site.RepoPrefix) + len(site.FilePath) + len(site.SymbolID) + len(site.Name) + len(id)
	if charge > s.remaining {
		rebuildfallbackaudit.Invalidate(rebuildfallbackaudit.V7)
		return
	}
	s.remaining -= charge
	s.ids[site] = id
}

func (s *fallbackV7Sites) decision(c contracts.Contract, name, field, id string) (rebuildfallbackaudit.FieldSite, bool) {
	if s == nil || name == "" || id == "" {
		return rebuildfallbackaudit.FieldSite{}, false
	}
	site := rebuildCallReturnSite(c, name)
	if selected, ok := s.ids[site]; ok {
		if selected != id {
			rebuildfallbackaudit.Invalidate(rebuildfallbackaudit.V7)
			return rebuildfallbackaudit.FieldSite{}, false
		}
		return rebuildfallbackaudit.FieldSite{
			Repo: site.RepoPrefix, FilePath: site.FilePath, SymbolID: site.SymbolID, Name: site.Name,
			ContractID: c.ID, Field: field, TypeID: id,
		}, true
	}
	return rebuildfallbackaudit.FieldSite{}, false
}

// resolveLateCallReturnTypes opens the original binding sites first, then
// applies their answers to live provider buckets, as the native pass does.
func (r rebuildContractReceiptReader) resolveLateCallReturnTypes(ctx context.Context, view store_pebble.RebuildView,
	records *store_pebble.RebuildContractRecords,
) error {
	// The re-exec worker builds a fresh Indexer over a private BuildStore
	// (no semantic binding reader) and never starts server provider wiring.
	// Keep these refusals to catch a worker that no longer meets that contract.
	if _, ok := r.idx.graph.(graph.SemanticBindingTypeReader); ok {
		return fmt.Errorf("%w: semantic binding reader installed for rebuild", errRebuildBuildWire)
	}
	if _, ok := contracts.CurrentBindingResolver().(graph.SemanticBindingTypeReader); ok {
		return fmt.Errorf("%w: semantic binding provider installed for rebuild", errRebuildBuildWire)
	}
	var audit *fallbackV7Sites
	if rebuildfallbackaudit.ExactEnabled() {
		audit = newFallbackV7Sites()
	}
	var lastSymbol string
	var body contracts.HandlerFacts
	if err := records.VisitRepresentatives(func(item store_pebble.RebuildContractRecord) error {
		if item.Type != contracts.ContractHTTP || item.Role != contracts.RoleProvider || item.SymbolID == "" {
			return nil
		}
		for _, name := range unresolvedContractBindingNames(item.Contract) {
			site := rebuildCallReturnSite(item.Contract, name)
			if err := records.PrepareCallReturnBinding(site, func() (store_pebble.RebuildCallReturnBinding, error) {
				if item.SymbolID != lastSymbol {
					var err error
					body, err = r.rebuildCallReturnBody(ctx, view, item.SymbolID)
					if err != nil {
						return store_pebble.RebuildCallReturnBinding{}, err
					}
					lastSymbol = item.SymbolID
				}
				binding, candidates, err := r.rebuildResolveCallBindingOrder(ctx, view, records, item.Contract, body.VarBinding(name))
				if err == nil && audit != nil && candidates > 1 {
					audit.remember(site, binding.TypeID)
				}
				return binding, err
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if err := records.VisitCurrentRepresentatives(func(item store_pebble.RebuildContractRecord) error {
		if item.Type != contracts.ContractHTTP || item.Role != contracts.RoleProvider {
			return nil
		}
		return r.applyRebuildCallReturnBindingAudit(records, item, audit)
	}); err != nil {
		return err
	}
	if err := logRebuildCallReturnTypeOrder(records, r.idx.logger); err != nil {
		return err
	}
	return nil
}

func (r rebuildContractReceiptReader) rebuildCallReturnBody(ctx context.Context, view store_pebble.RebuildView, symbol string) (contracts.HandlerFacts, error) {
	var empty contracts.HandlerFacts
	handler, err := view.Node(ctx, symbol)
	if err != nil || handler == nil {
		return empty, err
	}
	// The handler binder retains the logical owner and marks its body
	// unproved. There is no checked late binding to apply to that row.
	if r.sizeSkippedContractSource(handler.FilePath) {
		return empty, nil
	}
	lang := handler.Language
	if lang == "" {
		lang = detectLangFromPath(handler.FilePath)
	}
	// Go is the only native BodyFacts factory, and C1 captures it
	// using the declaration's raw Go source, not the registration site.
	if lang != "go" {
		return empty, nil
	}
	// C1 does not certify arbitrary Go body owners (including variable
	// declarations with function literals). Refuse rather than infer from source.
	if detectLangFromPath(handler.FilePath) != "go" || (handler.Kind != graph.KindFunction && handler.Kind != graph.KindMethod) {
		return empty, fmt.Errorf("%w: no checked Go binding source for %q", graph.ErrContractProjectionStale, symbol)
	}
	base, facts, err := r.forLinkedDeclaration(ctx, handler)
	if err != nil {
		return empty, err
	}
	seen := false
	for _, saved := range base.Nodes {
		if saved.ID == symbol {
			if seen || saved.Name != handler.Name {
				return empty, fmt.Errorf("%w: ambiguous or renamed binding declaration %q", graph.ErrContractProjectionStale, symbol)
			}
			seen = true
		}
	}
	// store_pebble.checkContractParseFacts requires a Handlers entry for
	// every function or method; the kind check and forLinkedDeclaration
	// above prove the saved node is one.
	return facts.Handlers[symbol], nil
}

func (r rebuildContractReceiptReader) rebuildResolveCallBinding(ctx context.Context, view store_pebble.RebuildView, records *store_pebble.RebuildContractRecords,
	c contracts.Contract, binding contracts.Binding,
) (store_pebble.RebuildCallReturnBinding, error) {
	got, _, err := r.rebuildResolveCallBindingOrder(ctx, view, records, c, binding)
	return got, err
}

func (r rebuildContractReceiptReader) rebuildResolveCallBindingOrder(ctx context.Context, view store_pebble.RebuildView, records *store_pebble.RebuildContractRecords,
	c contracts.Contract, binding contracts.Binding,
) (store_pebble.RebuildCallReturnBinding, int, error) {
	name, repeated := binding.TypeID, binding.Repeated
	var held []string
	if contractBindingIsCall(binding) {
		callName, receiver := contractCallName(binding.CallExpr)
		vote, err := rebuildCallReturnVote(ctx, view, c.RepoPrefix, callName, receiver)
		if err != nil {
			return store_pebble.RebuildCallReturnBinding{}, 0, err
		}
		call := vote.result()
		if !vote.ambiguous {
			var missing string
			held, missing, err = r.heldCallReturnCoverage(ctx, view, c.RepoPrefix, callName, receiver, vote.raw)
			if err != nil {
				return store_pebble.RebuildCallReturnBinding{}, 0, err
			}
			if missing != "" {
				if r.noteLostCallShape == nil {
					return store_pebble.RebuildCallReturnBinding{}, 0, fmt.Errorf("%w: missing lost call shape coverage collector", errRebuildBuildWire)
				}
				if err := r.noteLostCallShapes(ctx, view, c, missing, held); err != nil {
					return store_pebble.RebuildCallReturnBinding{}, 0, err
				}
			}
		}
		name, repeated = call.typeName, call.repeated
	}
	id, candidates, err := records.ResolveCallReturnTypeOrder(c.RepoPrefix, name)
	if err != nil {
		return store_pebble.RebuildCallReturnBinding{}, 0, err
	}
	if name != "" && !strings.Contains(name, "::") {
		// Native can pick any ID in the full deciding tier, including held IDs.
		prefix := c.RepoPrefix + "/"
		preferred := c.RepoPrefix != "" && id != name && strings.HasPrefix(id, prefix)
		if r.markIsolationAffected != nil && c.RepoPrefix != "" && !preferred {
			preferred, err = rebuildHasPreferredHeldType(ctx, view, name, prefix)
			if err != nil {
				return store_pebble.RebuildCallReturnBinding{}, 0, err
			}
		}
		types, err := r.heldTypeCoverage(ctx, view, c, name, func(id string) bool {
			return !preferred || strings.HasPrefix(id, prefix)
		}, false)
		if err != nil {
			return store_pebble.RebuildCallReturnBinding{}, 0, err
		}
		for _, lang := range types {
			if !slices.Contains(held, lang) {
				held = append(held, lang)
			}
		}
	}
	if err := r.markHeldLanguages(c.FilePath, c.Type, held); err != nil {
		return store_pebble.RebuildCallReturnBinding{}, 0, err
	}
	return store_pebble.RebuildCallReturnBinding{TypeID: id, Repeated: repeated, HeldLanguages: held}, candidates, nil
}

// heldCallReturnCoverage inspects only captured signatures. It cannot change
// the already finished live vote: the result scopes potential losses only.
func (r rebuildContractReceiptReader) heldCallReturnCoverage(ctx context.Context, view store_pebble.RebuildView,
	repo, name, receiver, liveRaw string,
) ([]string, string, error) {
	if r.markIsolationAffected == nil || name == "" {
		return nil, "", nil
	}
	var langs []string
	var heldRaw string
	var conflicting bool
	for _, kind := range [...]graph.NodeKind{graph.KindFunction, graph.KindMethod} {
		if err := view.VisitRebuildHeldNameIDs(ctx, name, kind, func(id string) error {
			if repo != "" && !strings.HasPrefix(id, repo+"/") || !receiverMatchesHint(&graph.Node{ID: id}, receiver) {
				return nil
			}
			signature, lang, err := view.RebuildHeldCallableSignature(ctx, id, name, kind)
			if err != nil {
				return err
			}
			raw := parseFirstNonErrorReturnType(signature)
			if raw == "" || raw == liveRaw {
				return nil
			}
			conflicting = conflicting || heldRaw != "" && heldRaw != raw
			heldRaw = raw
			if !slices.Contains(langs, lang) {
				langs = append(langs, lang)
			}
			return nil
		}); err != nil {
			return nil, "", err
		}
	}
	if liveRaw == "" {
		// A cold miss can acquire a shape only when the held signatures agree.
		missing := (contractCallReturnChoice{raw: heldRaw, ambiguous: conflicting}).result().typeName
		if missing == "" {
			return nil, "", nil
		}
		return langs, missing, nil
	}
	return langs, "", nil
}

// noteLostCallShapes streams the native deciding tier without electing a
// winner. Native may pick any member of that tier, and none is a live result.
func (r rebuildContractReceiptReader) noteLostCallShapes(ctx context.Context, view store_pebble.RebuildView, c contracts.Contract, name string, langs []string) error {
	if strings.Contains(name, "::") {
		return r.noteLostCallShape(name, c.Type, langs)
	}
	prefix := c.RepoPrefix + "/"
	var preferred bool
	if c.RepoPrefix != "" {
		if err := view.VisitNameCandidates(ctx, name, nil, func(n *graph.Node) error {
			preferred = preferred || n.Kind == graph.KindType && strings.HasPrefix(n.ID, prefix)
			return nil
		}); err != nil {
			return err
		}
		if !preferred {
			var err error
			preferred, err = rebuildHasPreferredHeldType(ctx, view, name, prefix)
			if err != nil {
				return err
			}
		}
	}
	if err := view.VisitNameCandidates(ctx, name, nil, func(n *graph.Node) error {
		if n.Kind != graph.KindType || preferred && !strings.HasPrefix(n.ID, prefix) || !strings.Contains(n.ID, "::") {
			return nil
		}
		return r.noteLostCallShape(n.ID, c.Type, langs)
	}); err != nil {
		return err
	}
	return view.VisitRebuildHeldNameIDs(ctx, name, graph.KindType, func(id string) error {
		if preferred && !strings.HasPrefix(id, prefix) || !strings.Contains(id, "::") {
			return nil
		}
		return r.noteLostCallShape(id, c.Type, langs)
	})
}

func rebuildHasPreferredHeldType(ctx context.Context, view store_pebble.RebuildView, name, prefix string) (bool, error) {
	var preferred bool
	err := view.VisitRebuildHeldNameIDs(ctx, name, graph.KindType, func(id string) error {
		preferred = preferred || strings.HasPrefix(id, prefix)
		return nil
	})
	return preferred, err
}

func (r rebuildContractReceiptReader) applyRebuildCallReturnBinding(records *store_pebble.RebuildContractRecords, source store_pebble.RebuildContractRecord) error {
	return r.applyRebuildCallReturnBindingAudit(records, source, nil)
}

func (r rebuildContractReceiptReader) applyRebuildCallReturnBindingAudit(records *store_pebble.RebuildContractRecords,
	source store_pebble.RebuildContractRecord, audit *fallbackV7Sites,
) error {
	c := source.Contract
	affected := make(map[string][]string)
	lookup := func(name string) (string, bool, error) {
		binding, err := records.CallReturnBinding(rebuildCallReturnSite(c, name))
		if err == nil && len(binding.HeldLanguages) != 0 {
			affected[name] = binding.HeldLanguages
		}
		return binding.TypeID, binding.Repeated, err
	}
	var responseName string
	if rt, _ := c.Meta["response_type"].(string); rt == "" {
		responseName = contractResponseVarName(c)
	}
	typeID, repeated, err := planContractResponse(c, lookup)
	if err != nil {
		return err
	}
	// Remember the lookup name for an untyped field before the plan fills it.
	priorEnvelope, _ := c.Meta["response_envelope"].([]map[string]any)
	envelopeNames := make([]string, len(priorEnvelope))
	for i, row := range priorEnvelope {
		if typ, _ := row["type"].(string); typ == "" {
			expr, _ := row["expr"].(string)
			envelopeNames[i] = strings.TrimLeft(expr, "&*")
		}
	}
	env, changed, err := planContractEnvelope(c, lookup)
	if err != nil || (typeID == "" && !changed && len(affected) == 0) {
		return err
	}
	// Snapshot the source's envelope lineage before writing any sibling,
	// including itself. A replacement copies absence as well as decisions.
	var topFields, envelopeFields []rebuildfallbackaudit.FieldSite
	if audit != nil {
		if site, ok := audit.decision(c, responseName, "response_type", typeID); ok {
			topFields = []rebuildfallbackaudit.FieldSite{site}
		}
		if changed {
			envelopeFields = fallbackV7EnvelopeFields(source.V7Fields)
			for i, name := range envelopeNames {
				id, _ := env[i]["type"].(string)
				if site, ok := audit.decision(c, name, rebuildEnvelopeShapeField(i), id); ok {
					if len(envelopeFields) >= store_pebble.RebuildV7FieldSlotCap {
						rebuildfallbackaudit.Invalidate(rebuildfallbackaudit.V7)
						break
					}
					envelopeFields = append(envelopeFields, site)
				}
			}
		}
	}
	fullyTyped := changed && envelopeFullyTyped(env)
	var siblingLangs []string
	for _, langs := range affected {
		for _, lang := range langs {
			if !slices.Contains(siblingLangs, lang) {
				siblingLangs = append(siblingLangs, lang)
			}
		}
	}
	slices.Sort(siblingLangs)
	var envelopeLangs []string
	for _, name := range envelopeNames {
		for _, lang := range affected[name] {
			if !slices.Contains(envelopeLangs, lang) {
				envelopeLangs = append(envelopeLangs, lang)
			}
		}
	}
	return records.UpdateByID(c.ID, func(item *store_pebble.RebuildContractRecord) (bool, error) {
		if !contractReturnPatchTarget(item.Contract, c) {
			return false, nil
		}
		if item.FilePath != c.FilePath || item.Type != c.Type {
			if err := r.markHeldLanguages(item.FilePath, item.Type, siblingLangs); err != nil {
				return false, err
			}
		}
		setDependency := func(field string, langs []string) {
			if len(langs) == 0 {
				delete(item.ShapeDependencies, field)
				return
			}
			if item.ShapeDependencies == nil {
				item.ShapeDependencies = make(map[string][]string)
			}
			item.ShapeDependencies[field] = langs
		}
		var coverageChanged bool
		addMissDependency := func(field, id string, langs []string) {
			if !strings.Contains(id, "::") {
				return
			}
			for _, lang := range langs {
				if !slices.Contains(item.ShapeDependencies[field], lang) {
					setDependency(field, append(item.ShapeDependencies[field], lang))
					coverageChanged = true
				}
			}
		}
		// A held input can prevent a native write that F makes. Remember
		// the overwritten full refs without adding them to live shape selection.
		noteLostRef := func(id string, langs []string) error {
			if len(langs) == 0 || !strings.Contains(id, "::") {
				return nil
			}
			if r.noteLostCallShape == nil {
				return fmt.Errorf("%w: missing lost call shape coverage collector", errRebuildBuildWire)
			}
			return r.noteLostCallShape(id, item.Type, langs)
		}
		if typeID != "" {
			prior, _ := item.Meta["response_type"].(string)
			if prior != typeID {
				if err := noteLostRef(prior, affected[responseName]); err != nil {
					return false, err
				}
			}
			setDependency("response_type", affected[responseName])
			applyContractResponse(&item.Contract, typeID, repeated)
			item.V7Fields = replaceFallbackV7Fields(item.V7Fields, false, topFields)
		} else {
			// Native can overwrite this sibling even though the isolated binding missed.
			id, _ := item.Meta["response_type"].(string)
			addMissDependency("response_type", id, affected[responseName])
		}
		if len(envelopeLangs) != 0 {
			prior, _ := item.Meta["response_envelope"].([]map[string]any)
			for i, row := range prior {
				id, _ := row["type"].(string)
				if (changed || !source.BodyUnproved) && slices.ContainsFunc(env, func(row map[string]any) bool { return row["type"] == id }) {
					continue // present in F's replacement or the proved source envelope
				}
				if changed {
					if err := noteLostRef(id, envelopeLangs); err != nil {
						return false, err
					}
				} else {
					// Native replaces the entire sibling envelope if even one row resolves.
					addMissDependency(rebuildEnvelopeShapeField(i), id, envelopeLangs)
				}
			}
		}
		if changed {
			for field := range item.ShapeDependencies {
				if strings.HasPrefix(field, "response_envelope.") {
					delete(item.ShapeDependencies, field)
				}
			}
			for i := range env {
				field := rebuildEnvelopeShapeField(i)
				langs := source.ShapeDependencies[field]
				if envelopeNames[i] != "" {
					langs = affected[envelopeNames[i]]
				}
				setDependency(field, langs)
			}
			applyContractEnvelope(&item.Contract, env, fullyTyped)
			item.V7Fields = replaceFallbackV7Fields(item.V7Fields, true, envelopeFields)
		}
		return typeID != "" || changed || coverageChanged, nil
	})
}

// V7Fields is sparse and immutable once attached to a record. These helpers
// replace by writer and field family, never by equality of the chosen TypeID.
func fallbackV7EnvelopeFields(fields []rebuildfallbackaudit.FieldSite) []rebuildfallbackaudit.FieldSite {
	var out []rebuildfallbackaudit.FieldSite
	for _, site := range fields {
		if strings.HasPrefix(site.Field, "response_envelope.") {
			out = append(out, site)
		}
	}
	return out
}

func replaceFallbackV7Fields(prior []rebuildfallbackaudit.FieldSite, envelope bool, incoming []rebuildfallbackaudit.FieldSite) []rebuildfallbackaudit.FieldSite {
	var next []rebuildfallbackaudit.FieldSite
	for _, site := range prior {
		if strings.HasPrefix(site.Field, "response_envelope.") != envelope {
			next = append(next, site)
		}
	}
	if len(next)+len(incoming) > store_pebble.RebuildV7FieldSlotCap {
		rebuildfallbackaudit.Invalidate(rebuildfallbackaudit.V7)
		return nil
	}
	return append(next, incoming...)
}
