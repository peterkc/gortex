package resolver

import (
	"slices"
	"strconv"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

const (
	rebuildObserverRegistrarID   = "observer-channel:registrar-id\x00"
	rebuildObserverRegistrarName = "observer-channel:registrar-name\x00"
	rebuildObserverField         = "observer-channel:field\x00"
	rebuildObserverFieldName     = "observer-channel:field-name\x00"
	rebuildObserverDispatchers   = "observer-channel:dispatchers\x00"
	rebuildObserverCallbacks     = "observer-channel:callbacks\x00"
	rebuildObserverCallbackName  = "observer-channel:callback-name\x00"
	rebuildObserverCallbackCount = "observer-channel:callback-count"
	rebuildObserverHeldName      = "observer-channel:held-name\x00"
	rebuildObserverSite          = "observer-channel:site\x00"
	rebuildObserverEndpoints     = "observer-channel:endpoints"
	rebuildObserverHeldMutation  = "observer-channel:held-mutation"
	rebuildObserverPendingRefs   = "observer-channel:pending-refs"
	rebuildGodotSingleton        = "godot-autoload:singleton\x00"
	rebuildGodotScript           = "godot-autoload:script\x00"
	rebuildGodotManifestScript   = "godot-autoload:manifest-script\x00"
)

func rebuildRelationIndirectNode(emit store_pebble.RebuildRelationClosureEmit, n *graph.Node, held bool, selection FrameworkSynthesizerSelection) error {
	const kind = store_pebble.RebuildRelationPass
	if selection.allows(SynthObserverChannel) {
		if err := rebuildObserverNode(emit, n, held); err != nil {
			return err
		}
	}
	if !selection.allows(SynthGodotAutoload) {
		return nil
	}
	if name, script := gdAutoloadDecl(n); name != "" && script != "" {
		if held {
			if err := emit(kind, rebuildGodotSingleton+name); err != nil {
				return err
			}
			return emit(kind, rebuildGodotManifestScript+script)
		}
		return emit(kind, rebuildGodotScript+script)
	}
	// The stock manifest and script are both held. These path keys also
	// cover a script held separately from a selected manifest, or a held
	// manifest's script when a custom receipt supplies it as selected.
	var file string
	if isGDScriptFile(n) {
		file = n.FilePath
	} else if slices.Contains(gdScriptMemberKinds[:], n.Kind) {
		file, _ = gdScriptMemberFile(n)
	}
	scope := rebuildGodotManifestScript
	if held {
		scope = rebuildGodotScript
	}
	for tail := strings.ReplaceAll(file, "\\", "/"); tail != ""; {
		if err := emit(kind, scope+tail); err != nil {
			return err
		}
		_, tail, _ = strings.Cut(tail, "/")
	}
	return nil
}

func rebuildObserverNode(emit store_pebble.RebuildRelationClosureEmit, n *graph.Node, held bool) error {
	const kind = store_pebble.RebuildRelationPass
	if held {
		if (n.Kind == graph.KindMethod || n.Kind == graph.KindField && n.Name != "") && nodeReceiverType(n) != "" {
			if err := emit(kind, rebuildObserverHeldMutation); err != nil {
				return err
			}
		}
		switch n.Kind {
		case graph.KindMethod, graph.KindFunction, graph.KindType, graph.KindInterface, graph.KindField:
			// A type can win a References lookup before a callable; a field
			// can win a member read before method-value resolution.
			if n.Name != "" {
				return emit(kind, rebuildObserverHeldName+n.Name)
			}
		}
		return nil
	}
	if !graph.ObserverCallable(n) {
		return nil
	}
	// A matched reference can change the cap for other, still pending callbacks.
	// Their declarations and the dispatchers must join in the same bridge hop.
	if err := emit(kind, rebuildObserverEndpoints); err != nil {
		return err
	}
	if n.Name != "" {
		if err := emit(kind, rebuildObserverCallbackName+n.Name); err != nil {
			return err
		}
	}
	if frameworkObserverRole(n)&frameworkObserverDispatcherRole != 0 {
		// A receiver method can gain its only field access through a helper.
		// A held registration already seeds the callback-count key.
		if n.Kind == graph.KindMethod && nodeReceiverType(n) != "" {
			if err := emit(kind, rebuildObserverCallbackCount); err != nil {
				return err
			}
		}
		return emit(kind, rebuildObserverDispatchers+n.WorkspaceID)
	}
	return nil
}

func rebuildRelationObserverNodeBridge(n *graph.Node, bridge store_pebble.RebuildRelationClosureBridge) error {
	role := frameworkObserverRole(n)
	if role == 0 {
		return nil
	}
	const kind = store_pebble.RebuildRelationPass
	// A receiver method can acquire its only field access through a helper.
	// There is no raw field key to join on in that case.
	if role&frameworkObserverRegistrarRole != 0 && n.Kind == graph.KindMethod && nodeReceiverType(n) != "" {
		for _, key := range []string{
			rebuildObserverHeldName + n.Name, rebuildObserverRegistrarID + n.ID, rebuildObserverRegistrarName + n.Name,
		} {
			if err := bridge(kind, key, kind, rebuildObserverEndpoints); err != nil {
				return err
			}
		}
	}
	return bridge(kind, rebuildObserverHeldMutation, kind, rebuildObserverEndpoints)
}

// Native reads the singleton's gd_script declaration even without an Imports edge.
func rebuildRelationGodotNodeBridge(n *graph.Node, bridge store_pebble.RebuildRelationClosureBridge) error {
	name, script := gdAutoloadDecl(n)
	if name == "" || script == "" {
		return nil
	}
	const kind = store_pebble.RebuildRelationPass
	return bridge(kind, rebuildGodotScript+script, kind, rebuildGodotSingleton+name)
}

// A receiver mutation can become an observer field access through several
// calls, including calls on nested receiver fields. The changed observer
// endpoints need not name the original method, receiver or field.
func rebuildObserverMutationEdge(e *graph.Edge, source, target *graph.Node) bool {
	if source == nil || source.Kind != graph.KindMethod || nodeReceiverType(source) == "" {
		return false
	}
	switch e.Kind {
	case graph.EdgeWrites:
		return graph.UnresolvedName(e.To) != "" || target != nil && target.Kind == graph.KindField &&
			target.Name != "" && nodeReceiverType(target) != ""
	case graph.EdgeCalls:
		field, _ := e.Meta["recv_field"].(string)
		self, _ := e.Meta["recv_self"].(bool)
		return field != "" || self
	}
	return false
}

func rebuildRelationIndirectEdge(emit store_pebble.RebuildRelationClosureEmit, e *graph.Edge, source, target *graph.Node, held bool, selection FrameworkSynthesizerSelection) error {
	const kind = store_pebble.RebuildRelationPass
	if selection.allows(SynthGodotAutoload) && e.Kind == graph.EdgeCalls && !held {
		if receiver, member := gdScriptCallKey(e); receiver != "" && member != "" {
			if err := emit(kind, rebuildGodotSingleton+receiver); err != nil {
				return err
			}
		}
	}
	if !selection.allows(SynthObserverChannel) {
		return nil
	}
	if held && rebuildObserverMutationEdge(e, source, target) {
		if err := emit(kind, rebuildObserverHeldMutation); err != nil {
			return err
		}
	}
	switch e.Kind {
	case graph.EdgeCalls:
		if !held {
			return nil
		}
		if registrar := rebuildObserverRegistrarKey(e, target); registrar != "" {
			if err := emit(kind, registrar); err != nil {
				return err
			}
			return emit(kind, rebuildObserverCallbackCount)
		}
	case graph.EdgeReads, graph.EdgeReferences:
		if held && e.From != "" && (graph.ObserverCallable(target) || rebuildObserverUnresolvedCallback(e) != "") {
			if err := emit(kind, rebuildObserverSiteKey(e)); err != nil {
				return err
			}
		}
		if e.From != "" && graph.ObserverCallable(target) {
			if err := emit(kind, rebuildObserverCallbackCount); err != nil {
				return err
			}
			if held {
				// Use the callback workspace, not the registration caller's.
				return emit(kind, rebuildObserverDispatchers+target.WorkspaceID)
			}
			return emit(kind, rebuildObserverCallbacks+target.WorkspaceID)
		}
		if held {
			if name := rebuildObserverUnresolvedCallback(e); name != "" {
				if err := emit(kind, rebuildObserverCallbackName+name); err != nil {
					return err
				}
			}
		}
	}
	if !graph.ObserverCallable(source) {
		return nil
	}
	field, name := rebuildObserverFields(e, target)
	if field == "" && name == "" {
		return nil
	}
	role := frameworkObserverRole(source)
	if !held && role&frameworkObserverDispatcherRole != 0 || held && role&frameworkObserverRegistrarRole != 0 {
		for _, key := range []string{field, name} {
			if key == "" {
				continue
			}
			if err := emit(kind, key); err != nil {
				return err
			}
		}
	}
	if held && role&frameworkObserverRegistrarRole != 0 {
		if err := emit(kind, rebuildObserverCallbackCount); err != nil {
			return err
		}
	}
	if held && role&frameworkObserverDispatcherRole != 0 {
		if err := emit(kind, rebuildObserverPendingRefs); err != nil {
			return err
		}
		return emit(kind, rebuildObserverCallbacks+source.WorkspaceID)
	}
	return nil
}

func rebuildObserverSiteKey(e *graph.Edge) string {
	return rebuildObserverSite + e.From + "\x00" + e.FilePath + "\x00" + strconv.Itoa(e.Line)
}

func rebuildObserverRegistrarKey(e *graph.Edge, target *graph.Node) string {
	if e.From == "" {
		return ""
	}
	if graph.ObserverCallable(target) && observerRegistrarRe.MatchString(target.Name) {
		return rebuildObserverRegistrarID + target.ID
	}
	name := identifierFromTarget(graph.UnresolvedName(e.To))
	if observerRegistrarRe.MatchString(name) {
		return rebuildObserverRegistrarName + name
	}
	return ""
}

func rebuildObserverUnresolvedCallback(e *graph.Edge) string {
	if e.From == "" || e.Kind != graph.EdgeReads && e.Kind != graph.EdgeReferences {
		return ""
	}
	return identifierFromTarget(graph.UnresolvedName(e.To))
}

// Keep the settled field key and also admit the stock raw member spelling.
// A raw name can match other receiver types, but never another field name.
func rebuildObserverFields(e *graph.Edge, target *graph.Node) (field, name string) {
	if e.From == "" || e.To == "" {
		return "", ""
	}
	switch e.Kind {
	case graph.EdgeReads, graph.EdgeWrites:
		if raw, ok := strings.CutPrefix(graph.UnresolvedName(e.To), "*."); ok && raw != "" {
			return "", rebuildObserverFieldName + raw
		}
		if target == nil || target.Kind != graph.KindField {
			return "", ""
		}
	case graph.EdgeAccessesField:
	default:
		return "", ""
	}
	if target != nil && target.Kind == graph.KindField && target.Name != "" {
		name = rebuildObserverFieldName + target.Name
	}
	return rebuildObserverField + e.To, name
}

func rebuildRelationIndirectBridge(bridge store_pebble.RebuildRelationClosureBridge, e *graph.Edge, source, target *graph.Node, selection FrameworkSynthesizerSelection) error {
	if !selection.allows(SynthObserverChannel) {
		return nil
	}
	const kind = store_pebble.RebuildRelationPass
	// Even a receiver-less winner can displace a mutating callee. Match its
	// name at the receiver call, which can be inside a role-less helper.
	if e.Kind == graph.EdgeCalls && rebuildObserverMutationEdge(e, source, target) {
		if name := identifierFromTarget(graph.UnresolvedName(e.To)); name != "" {
			if err := bridge(kind, rebuildObserverHeldName+name, kind, rebuildObserverEndpoints); err != nil {
				return err
			}
		}
	}
	if e.Kind == graph.EdgeCalls && rebuildObserverRegistrarKey(e, target) != "" {
		// The two rows can have different recorder custody at one native site.
		if err := bridge(kind, rebuildObserverSiteKey(e), kind, rebuildObserverEndpoints); err != nil {
			return err
		}
	}
	if callback := rebuildObserverUnresolvedCallback(e); callback != "" {
		if err := bridge(kind, rebuildObserverHeldName+callback, kind, rebuildObserverEndpoints); err != nil {
			return err
		}
		// The callback count is global, even if a candidate cannot pair with
		// the dispatcher. For an unresolved ref, only join its spelled name.
		if err := bridge(kind, rebuildObserverCallbackCount, kind, rebuildObserverCallbackName+callback); err != nil {
			return err
		}
		if err := bridge(kind, rebuildObserverPendingRefs, kind, rebuildObserverCallbackName+callback); err != nil {
			return err
		}
	}
	if !graph.ObserverCallable(source) {
		return nil
	}
	role := frameworkObserverRole(source)
	if role == 0 {
		return nil
	}
	field, name := rebuildObserverFields(e, target)
	if field == "" && name == "" {
		return nil
	}
	if e.Kind == graph.EdgeWrites && field == "" {
		if err := bridge(kind, rebuildObserverHeldName+strings.TrimPrefix(name, rebuildObserverFieldName), kind, rebuildObserverEndpoints); err != nil {
			return err
		}
	}
	if role&frameworkObserverRegistrarRole == 0 {
		return nil
	}
	// A held same-named registrar may take a live registration away from
	// this channel even when it has no field access of its own.
	if err := bridge(kind, rebuildObserverHeldName+source.Name, kind, rebuildObserverEndpoints); err != nil {
		return err
	}
	for _, key := range []string{field, name} {
		if key == "" {
			continue
		}
		if err := bridge(kind, rebuildObserverRegistrarID+source.ID, kind, key); err != nil {
			return err
		}
		if err := bridge(kind, rebuildObserverRegistrarName+source.Name, kind, key); err != nil {
			return err
		}
	}
	return nil
}
