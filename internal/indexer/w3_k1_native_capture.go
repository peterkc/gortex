// Disposable CI overlay only. Never land these observers.
package indexer

import "github.com/zzet/gortex/internal/graph"

var w3K1NativeObserver *w3K1Observers

type w3K1Observers struct {
	input func(string, string, []byte)
	offer func(string, []*graph.Edge)
	raw   func(bool, graph.Store)
	drain func(int)
}
