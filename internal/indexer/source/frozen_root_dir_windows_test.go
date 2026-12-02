package source

import (
	"io/fs"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFrozenDirectoryWindows(t *testing.T) {
	dir := t.TempDir()
	regularWrite(t, dir, "nested/file", "")
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, root.Close()) })

	for _, tc := range []struct {
		rel  string
		want map[string]fs.FileMode
	}{
		{".", map[string]fs.FileMode{"nested": fs.ModeDir}},
		{"nested", map[string]fs.FileMode{"file": 0}},
		{"nested/file", nil},
		{"../outside", nil},
	} {
		got := map[string]fs.FileMode{}
		err := VisitFrozenDirectory(t.Context(), root, tc.rel, func(name string, mode fs.FileMode) error {
			got[name] = mode
			return nil
		}, nil)
		if tc.want == nil {
			require.ErrorIs(t, err, ErrFrozenRootPath, tc.rel)
			require.Empty(t, got, tc.rel)
			continue
		}
		require.NoError(t, err, tc.rel)
		require.Equal(t, tc.want, got, tc.rel)
	}
}
