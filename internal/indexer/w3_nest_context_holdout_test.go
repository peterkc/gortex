package indexer

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestW3NestContextHeldCensus(t *testing.T) {
	const pkg = "bench/fixtures/di/nestjs/package.json"
	const config = "bench/fixtures/di/nestjs/tsconfig.json"
	census := func() *rebuildExtractorCensus {
		return &rebuildExtractorCensus{admitted: 3, byPath: map[string]string{
			pkg: "json", config: "json", "caller.ts": "typescript",
		}}
	}
	require.NoError(t, w3CheckNestContextHoldout(nil, census()))
	for _, tc := range []struct {
		name   string
		change func(*rebuildExtractorCensus)
		want   string
	}{
		{"missing", func(c *rebuildExtractorCensus) { delete(c.byPath, pkg); c.admitted-- }, "effective language"},
		{"wrong extractor", func(c *rebuildExtractorCensus) { c.byPath[config] = "typescript" }, "effective language"},
		{"extra held", func(c *rebuildExtractorCensus) { c.byPath["extra.json"] = "json"; c.admitted++ }, "unexpected held receipt"},
		{"incomplete", func(c *rebuildExtractorCensus) { c.admitted++ }, "incomplete effective language census"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := census()
			tc.change(c)
			require.ErrorContains(t, w3CheckNestContextHoldout(nil, c), tc.want)
		})
	}
	require.ErrorContains(t, w3CheckNestContextHoldout(map[string]rebuildClassificationFact{
		"extra.json": {Language: "json", Size: 2, MaxFileSize: 1},
	}, census()), "unexpected held checked skip")
}
