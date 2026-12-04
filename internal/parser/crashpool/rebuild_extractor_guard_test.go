package crashpool

import (
	"testing"

	"github.com/zzet/gortex/internal/parser"
)

func TestServeRebuildFileRefusesDifferentExtractor(t *testing.T) {
	req := extractRequest{
		Language:  "mock",
		RelPath:   "sample.mock",
		FullFacts: true,
		RebuildFile: &RebuildFileOptions{
			Extractor:  "*crashpool.otherFixtureExtractor",
			EntryLimit: 1,
		},
	}
	handler := func(_ *parser.Registry, _ string, _ parser.Extractor, _ []byte, _ parser.ExtractionOptions, _ RebuildFileOptions) ([]byte, []byte, error) {
		t.Fatal("handler called with a different extractor")
		return nil, nil, nil
	}
	header, entry, err := serveRebuildFile(mockRegistry(), req, handler)
	const want = `crashpool: rebuild extractor differs: got "*crashpool.mockExtractor", want "*crashpool.otherFixtureExtractor"`
	if err == nil || err.Error() != want || header != nil || entry != nil {
		t.Fatalf("serveRebuildFile = (%q, %q, %v), want (nil, nil, %q)", header, entry, err, want)
	}
}
