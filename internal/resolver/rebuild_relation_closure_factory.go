package resolver

import (
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

const (
	rebuildFactorySeed     = "factory-chain:seed\x00"
	rebuildFactoryStep     = "factory-chain:step\x00"
	rebuildFactoryTarget   = "factory-chain:target\x00"
	rebuildFactoryReceiver = "factory-chain:receiver\x00"
)

func rebuildRelationFactoryNode(emit store_pebble.RebuildRelationClosureEmit, n *graph.Node, held bool) error {
	if n.Name == "" {
		return nil
	}
	const kind = store_pebble.RebuildRelationName
	if held {
		if isTypeNodeKind(n.Kind) || factoryChainSeedRole(n) {
			if err := emit(kind, rebuildFactorySeed+n.Name); err != nil {
				return err
			}
		}
		if isTypeNodeKind(n.Kind) {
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
		if err := emit(kind, rebuildFactoryReceiver+receiver); err != nil {
			return err
		}
		return emit(kind, rebuildFactoryTarget+n.Name)
	}
	return nil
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
