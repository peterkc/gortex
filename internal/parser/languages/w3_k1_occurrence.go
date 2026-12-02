// Disposable CI overlay observer. Never land.
package languages

import (
	"github.com/zzet/gortex/internal/graph"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
)

func w3K1ObserveCall(lang string, src []byte, n *sitter.Node, occurrence, index int, edge *graph.Edge) {
	if graph.W3K1Emission != nil && n != nil {
		graph.W3K1Emission(lang, src, int(n.StartByte()), int(n.EndByte()), n.Type(), occurrence, index, edge)
	}
}
