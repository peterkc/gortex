package languages

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
)

func TestJSXRender_StableChildOrder(t *testing.T) {
	src := `function Page() {
  return (
    <main>
      <Header />
      <Card />
      <Button />
      <Header />
    </main>
  );
}`
	for _, tc := range []struct {
		path    string
		extract func(*testing.T, string, string) *extractedFixture
	}{
		{"Page.tsx", runTSExtractFixture},
		{"Page.jsx", runJSExtractFixture},
	} {
		t.Run(tc.path, func(t *testing.T) {
			var first []string
			for i := range 64 {
				fix := tc.extract(t, tc.path, src)
				got := edgeTargets(fix.edgesByKind[graph.EdgeRendersChild])
				if i == 0 {
					first = got
				}
				require.Equal(t, first, got, "RendersChild order changed on extraction %d", i+1)
			}
			require.Equal(t, []string{"unresolved::Button", "unresolved::Card", "unresolved::Header"}, first)
		})
	}
}
