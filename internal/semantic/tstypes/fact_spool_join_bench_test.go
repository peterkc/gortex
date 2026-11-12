package tstypes

import (
	"fmt"
	"testing"
)

func BenchmarkNativeFactSpoolMultiRunLookups(b *testing.B) {
	spool, err := newFactSpool()
	if err != nil {
		b.Fatal(err)
	}
	defer spool.close()
	var ids []string
	for batch := 0; batch < 31; batch++ {
		var files []stagedFileFacts
		var aliases []stagedResolvedAlias
		for i := 0; i < 64; i++ {
			id := fmt.Sprintf("T%04d", batch*64+i)
			ids = append(ids, id)
			record, err := stageFileFacts(&fileFacts{file: id + ".ts", imports: []Import{{Local: "T", Path: "./t"}}, calls: []callFact{{method: "run"}}})
			if err != nil {
				b.Fatal(err)
			}
			files = append(files, record)
			aliases = append(aliases, stagedResolvedAlias{id, "alias", "trait", "method"})
		}
		if err := spool.appendFiles(files); err != nil {
			b.Fatal(err)
		}
		if err := spool.appendAliases(aliases); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := spool.aliasesForTypeIDs(b.Context(), ids); err != nil {
			b.Fatal(err)
		}
		after := ""
		for {
			page, last, _, err := spool.pageClass(b.Context(), classCalls, after)
			if err != nil {
				b.Fatal(err)
			}
			if len(page) == 0 {
				break
			}
			after = last
		}
	}
}
