package indexer

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/pathkey"
)

func TestObserveRebuildCheckoutChecksGitTransportAndIdentity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses an executable shell fixture")
	}
	root := pathkey.CanonicalExistingRoot(t.TempDir())
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0o700))
	fixture := t.TempDir()
	t.Setenv("PATH", fixture+string(os.PathListSeparator)+os.Getenv("PATH"))
	require.NoError(t, os.WriteFile(filepath.Join(fixture, "git"), []byte(`#!/bin/sh
case "$3:$4" in
  rev-parse:--show-toplevel)
    [ "${GORTEX_ROUTE_TEST_WT_STATUS:-0}" -eq 0 ] || exit "$GORTEX_ROUTE_TEST_WT_STATUS"
    [ -z "${GORTEX_ROUTE_TEST_WT_STDERR:-}" ] || printf '%s\n' "$GORTEX_ROUTE_TEST_WT_STDERR" >&2
    printf '%s\n\ntrue\n' "${GORTEX_ROUTE_TEST_WT:-$2}"
    ;;
  symbolic-ref:-q)
    [ -z "${GORTEX_ROUTE_TEST_REF_STDERR:-}" ] || printf '%s\n' "$GORTEX_ROUTE_TEST_REF_STDERR" >&2
    [ "${GORTEX_ROUTE_TEST_REF_STATUS:-0}" -eq 0 ] || exit "$GORTEX_ROUTE_TEST_REF_STATUS"
    printf '%s' "$GORTEX_ROUTE_TEST_REF"
    ;;
  rev-parse:--verify)
    [ "${GORTEX_ROUTE_TEST_COMMIT_STATUS:-0}" -eq 0 ] || exit "$GORTEX_ROUTE_TEST_COMMIT_STATUS"
    printf '%s\n' "$GORTEX_ROUTE_TEST_COMMIT"
    ;;
  *) exit 99 ;;
esac
`), 0o700))
	arm := func(t *testing.T, key, val string) {
		t.Helper()
		if key != "" {
			t.Setenv("GORTEX_ROUTE_TEST_"+key, val)
		}
	}
	for _, tc := range []struct {
		name, key, val, want string
		stale                bool
		kind                 error
	}{
		{name: "sha1", val: strings.Repeat("a", 40)},
		{name: "sha256", key: "COMMIT", val: strings.Repeat("b", 64)},
		{name: "wrong worktree", key: "WT", val: fixture, stale: true, kind: store_pebble.ErrStaleBase},
		{name: "worktree stderr", key: "WT_STDERR", val: "unexpected diagnostic", want: "Git wrote to stderr", kind: errRebuildGitMembership},
		{name: "worktree exit", key: "WT_STATUS", val: "2", want: "exit status 2"},
		{name: "detached HEAD", key: "REF_STATUS", val: "1", stale: true, kind: store_pebble.ErrStaleBase},
		{name: "fatal ref command", key: "REF_STATUS", val: "2", want: "exit status 2"},
		{name: "HEAD stderr", key: "REF_STDERR", val: "unexpected diagnostic", want: "Git wrote to stderr", kind: errRebuildGitMembership},
		{name: "unterminated ref", key: "REF", val: "refs/heads/main", want: "not terminated", kind: errRebuildGitMembership},
		{name: "wrong ref namespace", key: "REF", val: "heads/main\n", want: "invalid checkout ref", kind: errRebuildGitMembership},
		{name: "ref has extra line", key: "REF", val: "refs/heads/main\nrefs/heads/other\n", want: "invalid checkout ref", kind: errRebuildGitMembership},
		{name: "commit command exits", key: "COMMIT_STATUS", val: "2", want: "exit status 2"},
		{name: "wrong digest size", key: "COMMIT", val: "abc", want: "invalid checkout commit", kind: errRebuildGitMembership},
		{name: "nonhex digest", key: "COMMIT", val: strings.Repeat("z", 40), want: "invalid checkout commit", kind: errRebuildGitMembership},
		{name: "zero digest", key: "COMMIT", val: strings.Repeat("0", 40), want: "invalid checkout commit", kind: errRebuildGitMembership},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GORTEX_ROUTE_TEST_REF", "refs/heads/main\n")
			t.Setenv("GORTEX_ROUTE_TEST_COMMIT", strings.Repeat("a", 40))
			arm(t, tc.key, tc.val)
			id, err := ObserveRebuildCheckout(t.Context(), root)
			if tc.want == "" && tc.kind == nil {
				require.NoError(t, err, "observe the checked worktree")
				require.Equal(t, root, id.Root)
				require.Equal(t, "refs/heads/main", id.Ref)
				require.Equal(t, tc.val, id.Commit)
				return
			}
			require.Error(t, err, "reject only this malformed observation")
			require.Zero(t, id)
			if tc.kind != nil {
				require.ErrorIs(t, err, tc.kind)
			}
			if tc.want != "" {
				require.ErrorContains(t, err, tc.want)
			}
			require.Equal(t, tc.stale, errors.Is(err, store_pebble.ErrStaleBase))
			if strings.HasPrefix(tc.want, "exit status") {
				var exit *exec.ExitError
				require.ErrorAs(t, err, &exit, "retain the original Git exit cause")
			}
		})
	}
}
