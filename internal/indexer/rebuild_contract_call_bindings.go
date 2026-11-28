package indexer

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func rebuildCallReturnSite(c contracts.Contract, name string) store_pebble.RebuildCallReturnSite {
	return store_pebble.RebuildCallReturnSite{RepoPrefix: c.RepoPrefix, FilePath: c.FilePath, SymbolID: c.SymbolID, Name: name}
}

// resolveLateCallReturnTypes opens the original binding sites first, then
// applies their answers to live provider buckets, as the native pass does.
func (r rebuildContractReceiptReader) resolveLateCallReturnTypes(ctx context.Context, view store_pebble.RebuildView,
	records *store_pebble.RebuildContractRecords,
) error {
	if _, ok := r.idx.graph.(graph.SemanticBindingTypeReader); ok {
		return fmt.Errorf("%w: semantic binding reader installed for rebuild", errRebuildBuildWire)
	}
	if _, ok := contracts.CurrentBindingResolver().(graph.SemanticBindingTypeReader); ok {
		return fmt.Errorf("%w: semantic binding provider installed for rebuild", errRebuildBuildWire)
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
				return r.rebuildResolveCallBinding(ctx, view, records, item.Contract, body.VarBinding(name))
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
		return r.applyRebuildCallReturnBinding(records, item)
	}); err != nil {
		return err
	}
	return logRebuildCallReturnTypeOrder(records, r.idx.logger)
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
	name, repeated := binding.TypeID, binding.Repeated
	var held []string
	if contractBindingIsCall(binding) {
		callName, receiver := contractCallName(binding.CallExpr)
		vote, err := rebuildCallReturnVote(ctx, view, c.RepoPrefix, callName, receiver)
		if err != nil {
			return store_pebble.RebuildCallReturnBinding{}, err
		}
		if !vote.ambiguous {
			held, err = r.filteredHeldNameLanguages(ctx, view, callName, func(id string) bool {
				return (c.RepoPrefix == "" || strings.HasPrefix(id, c.RepoPrefix+"/")) &&
					receiverMatchesHint(&graph.Node{ID: id}, receiver)
			}, graph.KindFunction, graph.KindMethod)
			if err != nil {
				return store_pebble.RebuildCallReturnBinding{}, err
			}
		}
		call := vote.result()
		name, repeated = call.typeName, call.repeated
	}
	id, err := records.ResolveCallReturnTypeName(c.RepoPrefix, name)
	if err != nil {
		return store_pebble.RebuildCallReturnBinding{}, err
	}
	if name != "" && !strings.Contains(name, "::") {
		// Native can pick any ID in the deciding tier. Only a held fallback
		// can be ruled out, and only when a preferred type already wins.
		prefix := c.RepoPrefix + "/"
		preferred := c.RepoPrefix != "" && id != name && strings.HasPrefix(id, prefix)
		types, err := r.filteredHeldNameLanguages(ctx, view, name, func(id string) bool {
			return !preferred || strings.HasPrefix(id, prefix)
		}, graph.KindType)
		if err != nil {
			return store_pebble.RebuildCallReturnBinding{}, err
		}
		for _, lang := range types {
			if !slices.Contains(held, lang) {
				held = append(held, lang)
			}
		}
	}
	if err := r.markHeldLanguages(c.FilePath, c.Type, held); err != nil {
		return store_pebble.RebuildCallReturnBinding{}, err
	}
	return store_pebble.RebuildCallReturnBinding{TypeID: id, Repeated: repeated, HeldLanguages: held}, nil
}

func (r rebuildContractReceiptReader) applyRebuildCallReturnBinding(records *store_pebble.RebuildContractRecords, source store_pebble.RebuildContractRecord) error {
	c := source.Contract
	affected := make(map[string][]string)
	lookup := func(name string) (string, bool, error) {
		binding, err := records.CallReturnBinding(rebuildCallReturnSite(c, name))
		if err == nil && len(binding.HeldLanguages) != 0 {
			affected[name] = binding.HeldLanguages
		}
		return binding.TypeID, binding.Repeated, err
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
		if typeID != "" {
			setDependency("response_type", affected[contractResponseVarName(c)])
			applyContractResponse(&item.Contract, typeID, repeated)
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
		}
		return typeID != "" || changed, nil
	})
}
