package store_pebble

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestW3ProductPrivatePFixtureScope(t *testing.T) {
	for _, tc := range []struct {
		name, tag, corpus, scope string
		count                    int
		refuse                   bool
	}{
		{"fixture raw", "raw-admission", "gortex-r53-minicorpus", "supported", 1, false},
		{"fixture post", "post-isolation", "gortex-r53-minicorpus", "supported", 1, true},
		{"fixture after main", "after-main", "gortex-r53-minicorpus", "supported", 1, true},
		{"wrong supported", "raw-admission", "gh-stack", "supported", 1, true},
		{"empty supported", "raw-admission", "", "supported", 1, true},
		{"D26 raw", "raw-admission", "gortex", "supported", 1, false},
		{"D26 post", "post-isolation", "gortex", "supported", 1, true},
		{"mixed raw", "raw-admission", "gortex", "mixed", 1, false},
		{"mixed post", "post-isolation", "gortex", "mixed", 1, true},
		{"zero p", "post-isolation", "", "supported", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := w3ProductCheckPrivateP(tc.tag, tc.corpus, tc.scope, tc.count)
			if tc.refuse {
				require.ErrorContains(t, err, "W3 private p custody outside authorized raw admission")
			} else {
				require.NoError(t, err)
			}
		})
	}
}
