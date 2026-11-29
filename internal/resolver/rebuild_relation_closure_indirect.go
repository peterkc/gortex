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
	rebuildObserverDispatchers   = "observer-channel:dispatchers\x00"
	rebuildObserverCallbacks     = "observer-channel:callbacks\x00"
	rebuildGodotSingleton        = "godot-autoload:singleton\x00"
	rebuildGodotScript           = "godot-autoload:script\x00"
	rebuildGodotManifestScript   = "godot-autoload:manifest-script\x00"
)

func rebuildRelationIndirectNode(emit store_pebble.RebuildRelationClosureEmit, n *graph.Node, held bool, selection FrameworkSynthesizerSelection) error {
	const kind = store_pebble.RebuildRelationPass
	if selection.allows(SynthObserverChannel) && !held && frameworkObserverRole(n)&frameworkObserverDispatcherRole != 0 {
		// AccessesField may only be synthesized after the raw projection.
		if err := emit(kind, rebuildObserverDispatchers+n.WorkspaceID); err != nil {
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
		if !held || e.From == "" {
			return nil
		}
		if graph.ObserverCallable(target) && observerRegistrarRe.MatchString(target.Name) {
			return emit(kind, rebuildObserverRegistrarID+target.ID)
		}
		if graph.IsUnresolvedTarget(e.To) {
			name := identifierFromTarget(graph.UnresolvedName(e.To))
			if observerRegistrarRe.MatchString(name) {
				return emit(kind, rebuildObserverRegistrarName+name)
			}
		}
	case graph.EdgeReads, graph.EdgeReferences:
		if graph.ObserverCallable(target) && e.From != "" {
			if held {
				// The callback can pair with a dispatcher outside the
				// registration caller's workspace. Do not use the caller.
				return emit(kind, rebuildObserverDispatchers+target.WorkspaceID)
			}
			return emit(kind, rebuildObserverCallbacks+target.WorkspaceID)
		}
	}
	if !rebuildObserverFieldAccess(e, target) || !graph.ObserverCallable(source) {
		return nil
	}
	role := frameworkObserverRole(source)
	if !held && role&frameworkObserverDispatcherRole != 0 || held && role&frameworkObserverRegistrarRole != 0 {
		if err := emit(kind, rebuildObserverField+e.To); err != nil {
			return err
		}
	}
	if held && role&frameworkObserverDispatcherRole != 0 {
		return emit(kind, rebuildObserverCallbacks+source.WorkspaceID)
	}
	return nil
}

// Resolved raw field reads/writes are direct inputs to capability synthesis;
// the stock extractors do not themselves emit AccessesField.
func rebuildObserverFieldAccess(e *graph.Edge, target *graph.Node) bool {
	return e.From != "" && e.To != "" && (e.Kind == graph.EdgeAccessesField ||
		(e.Kind == graph.EdgeReads || e.Kind == graph.EdgeWrites) && target != nil && target.Kind == graph.KindField)
}

func rebuildRelationIndirectBridge(bridge store_pebble.RebuildRelationClosureBridge, e *graph.Edge, source, target *graph.Node, selection FrameworkSynthesizerSelection) error {
	const kind = store_pebble.RebuildRelationPass
	switch e.Kind {
	case graph.EdgeAccessesField, graph.EdgeReads, graph.EdgeWrites:
		if !selection.allows(SynthObserverChannel) || !rebuildObserverFieldAccess(e, target) || !graph.ObserverCallable(source) || !observerRegistrarRe.MatchString(source.Name) {
			return nil
		}
		// Native correlates registrar and dispatcher by exact field ID,
		// not by the registration caller's name, language or workspace.
		field := rebuildObserverField + e.To
		if err := bridge(kind, rebuildObserverRegistrarID+source.ID, kind, field); err != nil {
			return err
		}
		return bridge(kind, rebuildObserverRegistrarName+source.Name, kind, field)
	case graph.EdgeImports:
		if !selection.allows(SynthGodotAutoload) {
			return nil
		}
		name, script := gdAutoloadDecl(source)
		if name != "" && script != "" && e.To == "unresolved::import::"+script {
			return bridge(kind, rebuildGodotScript+script, kind, rebuildGodotSingleton+name)
		}
	}
	return nil
}
