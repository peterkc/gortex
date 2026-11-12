package resolver

import (
	"fmt"
	"testing"
)

func BenchmarkNativeLSPSpoolMultiRunMutation(b *testing.B) {
	spool, err := newDeferredLSPSpool()
	if err != nil {
		b.Fatal(err)
	}
	defer spool.close()
	var keys []deferredLSPWorkKey
	for batch := 0; batch < 31; batch++ {
		var works []deferredLSPEdge
		for i := 0; i < 64; i++ {
			work := nativeLSPWork(fmt.Sprintf("f%05d.ts", batch*64+i), i, "T")
			works = append(works, work)
			keys = append(keys, deferredLSPWorkKeyFor(work))
		}
		if err := spool.append(works); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := spool.markCarried(keys); err != nil {
			b.Fatal(err)
		}
	}
}
