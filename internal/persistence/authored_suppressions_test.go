//go:build darwin || linux

package persistence

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAuthoredSuppressionsMatchSQLiteCountersAndReopen(t *testing.T) {
	dir := t.TempDir()
	sqlite, err := OpenSidecar(filepath.Join(t.TempDir(), "sidecar.sqlite"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sqlite.Close()) })
	native, err := OpenAuthoredStore(filepath.Join(dir, "authored"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, native.Close()) })
	for _, row := range []SuppressionEntry{{IdentityKey: "z", Rule: "rule", Category: "cat", File: "nested/../alias.go", SymbolID: "repo::x", Reason: "reason", Author: "author", HitCount: 7, Created: time.Unix(5, 1), LastHit: time.Unix(8, 1)}, {IdentityKey: "a\x00nested", Created: time.Unix(5, 1), LastHit: time.Unix(8, 1)}, {IdentityKey: "negative", Created: time.Unix(-1, 0)}, {IdentityKey: "zero"}} {
		require.NoError(t, sqlite.UpsertSuppression("repo", row))
		require.NoError(t, native.UpsertSuppression("repo", row))
	}
	other := SuppressionEntry{IdentityKey: "z", Reason: "other"}
	require.NoError(t, sqlite.UpsertSuppression("other", other))
	require.NoError(t, native.UpsertSuppression("other", other))
	compare := func(repo string) {
		want, err := sqlite.LoadSuppressions(repo)
		require.NoError(t, err)
		got, err := native.LoadSuppressions(repo)
		require.NoError(t, err)
		require.Equal(t, want, got)
		for _, id := range []string{"z", "a\x00nested", "zero", "negative", "missing"} {
			w, wok := sqlite.LoadSuppression(repo, id)
			g, gok := native.LoadSuppression(repo, id)
			require.Equal(t, wok, gok)
			require.Equal(t, w, g)
		}
	}
	compare("repo")
	for _, id := range []string{"z", "z", "missing"} {
		at := time.Unix(9, 1)
		require.NoError(t, sqlite.BumpSuppressionHit("repo", id, at))
		require.NoError(t, native.BumpSuppressionHit("repo", id, at))
		compare("repo")
	}
	for range 2 {
		require.NoError(t, sqlite.DeleteSuppression("repo", "z"))
		require.NoError(t, native.DeleteSuppression("repo", "z"))
	}
	require.NoError(t, sqlite.BumpSuppressionHit("repo", "z", time.Unix(10, 0)))
	require.NoError(t, native.BumpSuppressionHit("repo", "z", time.Unix(10, 0)))
	require.NoError(t, native.Close())
	native, err = OpenAuthoredStore(filepath.Join(dir, "authored"))
	require.NoError(t, err)
	compare("repo")
	compare("other")
	row := SuppressionEntry{IdentityKey: "z", Reason: "re-added"}
	require.NoError(t, sqlite.UpsertSuppression("repo", row))
	require.NoError(t, native.UpsertSuppression("repo", row))
	compare("repo")
}

func TestAuthoredSuppressionsConstructorAndClosedRefusals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "authored")
	_, err := OpenAuthoredStore(path)
	require.Error(t, err)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	s, err := OpenAuthoredStore(filepath.Join(t.TempDir(), "authored"))
	require.NoError(t, err)
	require.NoError(t, s.Close())
	_, ok := s.LoadSuppression("repo", "n")
	require.False(t, ok)
	_, err = s.LoadSuppressions("repo")
	require.ErrorIs(t, err, ErrAuthoredClosed)
	require.ErrorIs(t, s.UpsertSuppression("repo", SuppressionEntry{IdentityKey: "n"}), ErrAuthoredClosed)
	require.ErrorIs(t, s.BumpSuppressionHit("repo", "n", time.Now()), ErrAuthoredClosed)
	require.ErrorIs(t, s.DeleteSuppression("repo", "n"), ErrAuthoredClosed)
}
