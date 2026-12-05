package store_pebble

import (
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
)

// Bound V8's inherited memo maps independently of the scoped proposals.
func keepFallbackTie(used *int, key string) bool {
	if !rebuildfallbackaudit.ExactEnabled() {
		return true
	}
	const limit = 4 << 20
	if len(key)+96 > limit-*used {
		rebuildfallbackaudit.Invalidate(rebuildfallbackaudit.V8)
		return false
	}
	*used += len(key) + 96
	return true
}

// Check only a winning move with an exact planned old identity. A raw
// receipt key may predate the live row and is not a substitute for old.
func checkFallbackMove(old []byte, after *graph.Edge, tags rebuildfallbackaudit.LinkTags, writer rebuildfallbackaudit.Writer) {
	if !rebuildfallbackaudit.ExactEnabled() || graph.StructuralEdgeTargetInvalid(after.Kind, after.To) {
		return
	}
	id, err := decodeLinkRecorder(old)
	if err != nil {
		rebuildfallbackaudit.Invalidate(rebuildfallbackaudit.V1)
		return
	}
	rebuildfallbackaudit.CheckLinkSuccessor(old, pendingEdgeKey(after), id.To == after.To, tags, writer)
}

// The Django and gRPC recipes bind exactly one planned after-image to this
// complete old key. Use it after admission, never a destination-only match.
func takeFallbackMove(old []byte, after *graph.Edge) rebuildfallbackaudit.LinkTags {
	id, err := decodeLinkRecorder(old)
	if err != nil {
		rebuildfallbackaudit.Invalidate(rebuildfallbackaudit.V1)
		return 0
	}
	before := graph.Edge{From: id.From, Kind: id.Kind, To: id.To, FilePath: id.FilePath, Line: id.Line}
	return rebuildfallbackaudit.TakeEdge(&before, after)
}
