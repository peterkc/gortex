package mcp

import (
	"fmt"
	"testing"
)

func BenchmarkNativeSymbolPagesMultiRunDiscovery(b *testing.B) {
	storage := newSymbolPageStorage()
	defer storage.close()
	if err := storage.spill(b.Context()); err != nil {
		b.Fatal(err)
	}
	var candidates []symbolPageCandidate
	for batch := 0; batch < 30; batch++ {
		var page []symbolPageCandidate
		for i := 0; i < 64; i++ {
			page = append(page, nativeSymbolCandidate(fmt.Sprintf("id%04d", batch*64+i)))
		}
		candidates = append(candidates, page...)
		stage, err := storage.begin(b.Context(), page)
		if err != nil {
			b.Fatal(err)
		}
		if err := stage.commit(b.Context(), batch, symbolPageReplay{}, nil); err != nil {
			stage.rollback()
			b.Fatal(err)
		}
		stage.rollback()
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		stage, err := storage.begin(b.Context(), candidates)
		if err != nil {
			b.Fatal(err)
		}
		stage.rollback()
	}
}
