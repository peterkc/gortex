package store_pebble

import (
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
)

func TestW3R52D26PrivatePCustody(t *testing.T) {
	for _, tc := range []struct {
		name, tag, corpus, scope string
		count int
		wantError bool
	}{
		{"supported-raw", "raw-admission", "gortex", "supported", 1, false},
		{"other-supported-raw", "raw-admission", "other", "supported", 1, true},
		{"mixed-raw", "raw-admission", "gortex", "mixed", 1, false},
		{"mixed-after", "post-isolation", "gortex", "mixed", 1, true},
		{"supported-after", "post-isolation", "gortex", "supported", 1, true},
		{"supported-before-restore", "before-restore", "gortex", "supported", 1, true},
		{"supported-zero-after", "post-isolation", "gortex", "supported", 0, false},
		{"mixed-zero-after", "post-isolation", "gortex", "mixed", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("W3_PRODUCT_CHILD", "1")
			t.Setenv("W3_CORPUS", tc.corpus)
			t.Setenv("W3_SCOPE", tc.scope)
			t.Setenv("W3_OUT", t.TempDir())
			b := openContractOverlayFixture(t)
			if tc.count != 0 {
				require.NoError(t, b.pending.Set(rebuildHoldoutKey('p', []byte("test-attribution")), []byte("go"), pebble.NoSync))
			}
			err := b.W3ProductHeld(t.Context(), tc.tag)
			if tc.wantError {
				require.ErrorContains(t, err, "private p custody outside authorized raw admission")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// A deliberately invalid disposable snapshot exercises the actual publication
// observer, not the raw-admission count helper or a substitute prefix test.
func TestW3R52D26PrivatePublicationRefusal(t *testing.T) {
	t.Setenv("W3_R51_CL", "")
	t.Setenv("W3_PRODUCT_CHILD", "1")
	t.Setenv("W3_OUT", t.TempDir())
	b := openContractOverlayFixture(t)
	require.NoError(t, b.db.Set(rebuildHoldoutKey('p', []byte("test-attribution")), []byte("go"), pebble.NoSync))
	s := &Snapshot{snap: pebbleSnapshotReader{b.db.NewSnapshot()}, profile: b.profile}
	defer func() { require.NoError(t, s.Close()) }()
	require.ErrorContains(t, s.W3ProductPublished(t.Context(), "published-file_graph"), "W3 private holdout published")
}
