package store_pebble

import (
	"context"

	"github.com/cockroachdb/pebble/v2"
)

// Input and output groups each contain a kind byte followed by a fixed
// digest. The y and Y columns hold bridge keys and propagated seeds only.
const (
	rebuildClosureBridgeColumn     byte = 'y'
	rebuildClosurePropagatedColumn byte = 'Y'
	rebuildClosureGroupBytes            = 33
)

func validRebuildClosureKind(kind RebuildRelationClosure) bool {
	return kind >= RebuildRelationName && kind <= RebuildRelationGuardReexport
}

func (b *BuildStore) recordRebuildRelationBridge(input RebuildRelationClosure, inputToken string, output RebuildRelationClosure, outputToken string) error {
	if !validRebuildClosureKind(input) || !validRebuildClosureKind(output) {
		return invalid("invalid relation closure bridge kind")
	}
	if inputToken == "" || outputToken == "" || input == output && inputToken == outputToken {
		return nil
	}
	from := rebuildClosureGroup(input, inputToken)[3:]
	to := rebuildClosureGroup(output, outputToken)[3:]
	key := append(rebuildHoldoutKey(rebuildClosureBridgeColumn, from), to...)
	return b.pending.Set(key, nil, pebble.NoSync)
}

// Read initial seeds only. Write propagated seeds to a different column so
// no bridge can consume another bridge's output in this pass. Replay them
// into the ordinary join after the bridge scan has closed.
func (b *BuildStore) propagateRebuildRelationBridges(ctx context.Context) error {
	bridges := rebuildHoldoutKey(rebuildClosureBridgeColumn, nil)
	if err := pendingVisit(ctx, b.pending, bridges, func(r row) error {
		body := r.key[len(bridges):]
		if len(body) != 2*rebuildClosureGroupBytes || len(r.value) != 0 {
			return invalid("invalid relation closure bridge row")
		}
		from, to := body[:rebuildClosureGroupBytes], body[rebuildClosureGroupBytes:]
		if !validRebuildClosureKind(RebuildRelationClosure(from[0])) || !validRebuildClosureKind(RebuildRelationClosure(to[0])) {
			return invalid("invalid relation closure bridge kind")
		}
		prefix := append(rebuildHoldoutKey(rebuildClosureColumn, from), 0)
		return pendingVisit(ctx, b.pending, prefix, func(seed row) error {
			language, rest, err := readKeyString(seed.key[len(prefix):])
			if err != nil || language == "" || len(rest) != 0 || len(seed.value) != 0 {
				return invalid("invalid relation closure bridge seed")
			}
			key := appendKeyString(rebuildHoldoutKey(rebuildClosurePropagatedColumn, to), language)
			return b.pending.Set(key, nil, pebble.NoSync)
		})
	}); err != nil {
		return err
	}
	propagated := rebuildHoldoutKey(rebuildClosurePropagatedColumn, nil)
	return pendingVisit(ctx, b.pending, propagated, func(r row) error {
		body := r.key[len(propagated):]
		if len(body) <= rebuildClosureGroupBytes || len(r.value) != 0 || !validRebuildClosureKind(RebuildRelationClosure(body[0])) {
			return invalid("invalid propagated relation closure row")
		}
		language, rest, err := readKeyString(body[rebuildClosureGroupBytes:])
		if err != nil || language == "" || len(rest) != 0 {
			return invalid("invalid propagated relation closure language")
		}
		key := append(rebuildHoldoutKey(rebuildClosureColumn, body[:rebuildClosureGroupBytes]), 0)
		return b.pending.Set(appendKeyString(key, language), nil, pebble.NoSync)
	})
}
