package resolver

import (
	"slices"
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
	rebuildObserverPendingRefs   = "observer-channel:pending-refs"
	rebuildGodotSingleton        = "godot-autoload:singleton\x00"
	rebuildGodotScript           = "godot-autoload:script\x00"
	rebuildGodotManifestScript   = "godot-autoload:manifest-script\x00"
)

func rebuildRelationIndirectNode(emit store_pebble.RebuildRelationClosureEmit, n *graph.Node, held bool, selection FrameworkSynthesizerSelection) error {
	const kind = store_pebble.RebuildRelationPass
	if selection.allows(SynthObserverChannel) && !held && graph.ObserverCallable(n) {
		if n.Name != "" {
			if err := emit(kind, rebuildObserverCallbackName+n.Name); err != nil {
				return err
			}
		}
		if frameworkObserverRole(n)&frameworkObserverDispatcherRole != 0 {
			// AccessesField may only be synthesized after the raw projection.
			if err := emit(kind, rebuildObserverDispatchers+n.WorkspaceID); err != nil {
				return err
			}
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

// Native reads the singleton's gd_script declaration even without an Imports edge.
func rebuildRelationGodotNodeBridge(n *graph.Node, bridge store_pebble.RebuildRelationClosureBridge) error {
	name, script := gdAutoloadDecl(n)
	if name == "" || script == "" {
		return nil
	}
	const kind = store_pebble.RebuildRelationPass
	return bridge(kind, rebuildGodotScript+script, kind, rebuildGodotSingleton+name)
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
		if e.From != "" && graph.ObserverCallable(target) {
			if held {
				// Use the callback workspace, not the registration caller's.
				return emit(kind, rebuildObserverDispatchers+target.WorkspaceID)
			}
			if err := emit(kind, rebuildObserverCallbackCount); err != nil {
				return err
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
	if callback := rebuildObserverUnresolvedCallback(e); callback != "" {
		// The callback count is global, even if a candidate cannot pair with
		// the dispatcher. For an unresolved ref, only join its spelled name.
		if err := bridge(kind, rebuildObserverCallbackCount, kind, rebuildObserverCallbackName+callback); err != nil {
			return err
		}
		if err := bridge(kind, rebuildObserverPendingRefs, kind, rebuildObserverCallbackName+callback); err != nil {
			return err
		}
	}
	if !graph.ObserverCallable(source) || !observerRegistrarRe.MatchString(source.Name) {
		return nil
	}
	field, name := rebuildObserverFields(e, target)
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
