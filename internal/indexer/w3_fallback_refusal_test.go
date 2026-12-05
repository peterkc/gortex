package indexer

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
)

func TestW3FallbackRefusalHandoff(t *testing.T) {
	a := &w3FallbackRun{dir: t.TempDir(), digest: w3FallbackSHA([]byte("toggle"))}
	var stderr bytes.Buffer
	refuse := func(tier rebuildfallbackaudit.Tier) error {
		o := rebuildfallbackaudit.StartExact(nil)
		defer o.Stop()
		rebuildfallbackaudit.Invalidate(tier)
		rebuildfallbackaudit.Finish()
		return w3FinishFallbackWorker(a, "private lease", o, &stderr)
	}
	require.EqualError(t, refuse(rebuildfallbackaudit.V8), fmt.Sprintf("exact fallback refused: reason=invalid_tier tier=V8 pid=%d toggle_sha256=%s high_water_bytes=0 budget_bytes=33554432", os.Getpid(), a.digest))
	path := filepath.Join(a.dir, "refusal.json")
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`{"schema":"b2-fallback-exact-refusal/1","toggle_sha256":%q,"pid":%d,"reason":"invalid_tier","tier":"V8","high_water_bytes":0,"budget_bytes":33554432}`, a.digest, os.Getpid()), string(body))
	require.EqualError(t, refuse(rebuildfallbackaudit.V2), fmt.Sprintf("exact fallback refusal write failed: reason=invalid_tier tier=V2 pid=%d toggle_sha256=%s high_water_bytes=0 budget_bytes=33554432", os.Getpid(), a.digest))
	again, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, body, again)
	entries, err := os.ReadDir(a.dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "refusal.json", entries[0].Name())
	require.Empty(t, stderr.String())
}

func TestW3FallbackQualifiedHandoffUnchanged(t *testing.T) {
	a := &w3FallbackRun{dir: t.TempDir(), digest: w3FallbackSHA([]byte("toggle"))}
	o := rebuildfallbackaudit.StartExact(nil)
	defer o.Stop()
	for _, tier := range []rebuildfallbackaudit.Tier{"V1", "V2", "V3", "V4", "V5", "V6", "V7", "V8", "V10"} {
		rebuildfallbackaudit.Complete(tier)
	}
	rebuildfallbackaudit.AcceptFields([]byte("k"), []byte("v"), []rebuildfallbackaudit.FieldSite{{}}) // 257 live logical bytes
	rebuildfallbackaudit.Finish()
	rows, ok := o.ExactRows()
	require.True(t, ok)
	var stderr bytes.Buffer
	require.NoError(t, w3FinishFallbackWorker(a, "lease", o, &stderr))
	require.Equal(t, fmt.Sprintf("W3 fallback exact capacity: pid=%d toggle_sha256=%s high_water_bytes=257 budget_bytes=33554432\n", os.Getpid(), a.digest), stderr.String())
	old := &w3FallbackRun{dir: t.TempDir(), digest: a.digest}
	require.NoError(t, w3WritePublishedWorker(old, "lease", rows, o.Stop()))
	for _, name := range []string{"lineage.ndjson", "worker.json"} {
		want, err := os.ReadFile(filepath.Join(old.dir, name))
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(a.dir, name))
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	require.NoFileExists(t, filepath.Join(a.dir, "refusal.json"))
}
