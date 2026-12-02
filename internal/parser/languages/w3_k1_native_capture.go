// Disposable CI overlay only. Never land this observer.
package languages

import (
	"github.com/zzet/gortex/internal/graph"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

// W3K1NativeCall sees a finalized edge and its actual call_expression just
// before append. The index addresses the original per-extraction edge slice.
var W3K1NativeCall func(*graph.Edge, []byte, string, int, int, int)

func observeK1Call(edge *graph.Edge, node *sitter.Node, src []byte, index int) {
	if observe := W3K1NativeCall; observe != nil {
		observe(edge, src, node.Type(), int(node.StartByte()), int(node.EndByte()), index)
	}
}
