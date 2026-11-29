package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

const (
	rebuildFactoryConformance = "factory-chain:conformance"
	rebuildFactoryAdopter     = "factory-chain:objc-adopter"
	rebuildFactorySeed        = "factory-chain:seed\x00"
	rebuildFactoryStep        = "factory-chain:step\x00"
	rebuildFactoryTarget      = "factory-chain:target\x00"
	rebuildFactoryReceiver    = "factory-chain:receiver\x00"
)

func rebuildRelationFactoryNode(emit store_pebble.RebuildRelationClosureEmit, n *graph.Node, held bool) error {
	if n.Name == "" {
		return nil
	}
	const kind = store_pebble.RebuildRelationName
	if held {
		// Method-set inference can add an incoming arc before the chain walk.
		if n.Kind == graph.KindInterface && len(interfaceMethodNames(n.Meta)) != 0 {
			if err := emit(store_pebble.RebuildRelationPass, rebuildFactoryConformance); err != nil {
				return err
			}
		}
		if isTypeNodeKind(n.Kind) || factoryChainSeedRole(n) {
			if err := emit(kind, rebuildFactorySeed+n.Name); err != nil {
				return err
			}
		}
		if isTypeNodeKind(n.Kind) {
			if protocols, _ := n.Meta["objc_protocols"].(string); n.Kind == graph.KindType && n.Language == "objc" && protocols != "" {
				if err := emit(store_pebble.RebuildRelationPass, rebuildFactoryAdopter); err != nil {
					return err
				}
			}
			for _, language := range []string{n.Language, "*"} {
				if err := emit(kind, rebuildFactoryTypeKey(language, n.Name)); err != nil {
					return err
				}
			}
			return emit(kind, rebuildFactoryReceiver+n.Name)
		}
		if n.Kind == graph.KindMethod || n.Kind == graph.KindFunction {
			if nodeReceiverType(n) != "" {
				if err := emit(kind, rebuildFactoryStep+n.Name); err != nil {
					return err
				}
			}
			if ret, _ := n.Meta["return_type"].(string); ret != "" {
				return emit(kind, rebuildFactoryReceiver+ret)
			}
		}
		return nil
	}
	// The final direct lookup requires a method. The native conformance
	// walk can also return a function with a matching receiver stamp.
	if receiver := nodeReceiverType(n); receiver != "" && (n.Kind == graph.KindMethod || n.Kind == graph.KindFunction) {
		if err := emit(store_pebble.RebuildRelationPass, rebuildFactoryConformance); err != nil {
			return err
		}
		if err := emit(kind, rebuildFactoryReceiver+receiver); err != nil {
			return err
		}
		return emit(kind, rebuildFactoryTarget+n.Name)
	}
	return nil
}

func rebuildRelationFactoryEdge(emit store_pebble.RebuildRelationClosureEmit, e *graph.Edge, source, target *graph.Node, held bool) error {
	if held {
		// An incoming conformance arc can change a middle receiver without
		// mentioning the seed, member, or final receiver of the expression.
		// A method's MemberOf row can supply that arc through inference.
		member := e.Kind == graph.EdgeMemberOf && source != nil && source.Kind == graph.KindMethod
		if (e.Kind == graph.EdgeImplements || e.Kind == graph.EdgeExtends || member) &&
			(graph.UnresolvedName(e.To) != "" || target != nil && isTypeNodeKind(target.Kind)) {
			return emit(store_pebble.RebuildRelationPass, rebuildFactoryConformance)
		}
		return nil
	}
	var site bool
	if err := rebuildRelationFactorySite(e, func(input, _ string) error {
		site = true
		return emit(store_pebble.RebuildRelationName, input)
	}); err != nil || !site {
		return err
	}
	return emit(store_pebble.RebuildRelationPass, rebuildFactoryConformance)
}

func rebuildFactoryTypeKey(language, name string) string {
	return "factory-chain:type\x00" + language + "\x00" + name
}

func rebuildRelationFactoryBridge(bridge store_pebble.RebuildRelationClosureBridge, e *graph.Edge, source *graph.Node, swiftObjC bool) error {
	const name = store_pebble.RebuildRelationName
	const pass = store_pebble.RebuildRelationPass
	if e.Kind == graph.EdgeImplements || e.Kind == graph.EdgeExtends {
		// Main looks up the identifier, not the raw stub (*.T and extern::pkg::T).
		target := identifierFromTarget(graph.UnresolvedName(e.To))
		if target == "" {
			return nil
		}
		_, languages := resolverCompatibleLanguages(rebuildRelationSourceLanguage(source))
		if len(languages) == 0 {
			languages = []string{"*"}
		}
		for _, language := range languages {
			if err := bridge(name, rebuildFactoryTypeKey(language, target), pass, rebuildFactoryConformance); err != nil {
				return err
			}
		}
		return nil
	}
	var site bool
	if err := rebuildRelationFactorySite(e, func(input, target string) error {
		site = true
		return bridge(name, input, name, target)
	}); err != nil || !site || !swiftObjC {
		return err
	}
	// The earlier Swift/ObjC pass can introduce an incoming Implements arc.
	return bridge(pass, rebuildFactoryAdopter, pass, rebuildFactoryConformance)
}

// A typed seed can alter either the native chain or its selected alternate.
// Keep actual expression roles and the terminal name, not a language-wide
// cohort. The settled terminal receiver can only be known after the walk.
func rebuildRelationFactorySite(e *graph.Edge, visit func(input, target string) error) error {
	if e.Kind != graph.EdgeCalls && e.Kind != graph.EdgeReferences {
		return nil
	}
	expr, member := factoryChainCall(e)
	if expr == "" || member == "" {
		return nil
	}
	parts := strings.Split(stripChainArgs(strings.ReplaceAll(expr, "::", ".")), ".")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
		if parts[i] == "" {
			return nil // the native walk stops at a missing segment
		}
	}
	if err := visit(rebuildFactorySeed+parts[0], rebuildFactoryTarget+member); err != nil {
		return err
	}
	for _, part := range parts[1:] {
		if err := visit(rebuildFactoryStep+part, rebuildFactoryTarget+member); err != nil {
			return err
		}
	}
	// An intermediate/final conformance base or receiver can be hidden
	// behind another return type. The member lookup still uses this name.
	return visit(rebuildFactoryStep+member, rebuildFactoryTarget+member)
}
