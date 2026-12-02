package store_pebble

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestW3K3JoinedSynthetic uses the existing package runner. Python invokes
// named cases in this same binary; it does not build or run the joined test
// recursively. Only synthetic receipts under a temporary root are in scope.
func TestW3K3JoinedSynthetic(t *testing.T) {
	binary, err := os.Executable()
	require.NoError(t, err)
	binary, err = filepath.Abs(binary)
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), "python3", "-I", "-B", "testdata/w3_run1_join/fixtures/verify_in_ci.py", binary)
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(out), "RUN1_SYNTHETIC_JOIN PASS (two arms; six actual codec invocations; no corpus credit)"))
}
