//go:build darwin || linux

package review

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/persistence"
)

func TestAuthoredSuppressionReviewReopenAndErrorPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authored")
	s, err := persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	store := NewSuppressionStoreFromRecords(s)
	finding := Finding{IdentityKey: "key", Rule: "rule", File: "src.go", SymbolID: "r::x"}
	require.NoError(t, store.Suppress("repo", finding, "reason", "author"))
	require.True(t, store.IsSuppressed("repo", "key"))
	require.NoError(t, store.Suppress("repo", finding, "revised", "author"))
	require.NoError(t, s.Close())
	s, err = persistence.OpenAuthoredStore(path)
	require.NoError(t, err)
	store = NewSuppressionStoreFromRecords(s)
	rows, err := store.List("repo")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, int64(1), rows[0].HitCount)
	require.Equal(t, "revised", rows[0].Reason)
	require.NoError(t, s.Close())
	require.False(t, store.IsSuppressed("repo", "key"))
	_, err = store.List("repo")
	require.ErrorIs(t, err, persistence.ErrAuthoredClosed)
	require.ErrorIs(t, store.Suppress("repo", finding, "reason", "author"), persistence.ErrAuthoredClosed)
	memory := NewSuppressionStoreFromRecords(nil)
	require.NoError(t, memory.Suppress("repo", finding, "reason", "author"))
	require.False(t, memory.IsSuppressed("repo", "key"))
}
