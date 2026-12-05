package indexer

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
)

func TestW3FallbackRefusalHandoff(t *testing.T) {
	a := &w3FallbackRun{dir: t.TempDir(), digest: w3FallbackSHA([]byte("toggle"))}
	var stderr bytes.Buffer
	refuse := func(tier rebuildfallbackaudit.Tier) error {
		o := rebuildfallbackaudit.StartExact(nil)
		defer o.Stop()
		rebuildfallbackaudit.AcceptFields([]byte("private key"), []byte("private data"), []rebuildfallbackaudit.FieldSite{{}})
		rebuildfallbackaudit.SetLink([]byte("shared key"), []byte("private data"), rebuildfallbackaudit.LinkTags(1<<14))
		rebuildfallbackaudit.Invalidate(tier)
		rebuildfallbackaudit.Finish()
		return w3FinishFallbackWorker(a, "private lease", o, &stderr)
	}
	require.EqualError(t, refuse(rebuildfallbackaudit.V8), fmt.Sprintf("exact fallback refused: reason=invalid_tier tier=V8 pid=%d toggle_sha256=%s high_water_bytes=405 budget_bytes=33554432", os.Getpid(), a.digest))
	path := filepath.Join(a.dir, "refusal.json")
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`{"schema":"b2-fallback-exact-refusal/1","toggle_sha256":%q,"pid":%d,"reason":"invalid_tier","tier":"V8","high_water_bytes":405,"budget_bytes":33554432,"tier_high_water_bytes":{"V1":0,"V2":0,"V3":0,"V4":0,"V5":0,"V6":0,"V7":267,"V8":0,"V10":0},"shared_high_water_bytes":138}`, a.digest, os.Getpid()), string(body))
	require.EqualError(t, refuse(rebuildfallbackaudit.V2), fmt.Sprintf("exact fallback refusal write failed: reason=invalid_tier tier=V2 pid=%d toggle_sha256=%s high_water_bytes=405 budget_bytes=33554432", os.Getpid(), a.digest))
	again, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, body, again)
	entries, err := os.ReadDir(a.dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "refusal.json", entries[0].Name())
	line := fmt.Sprintf(`W3 fallback exact capacity: outcome=refused pid=%d toggle_sha256=%s high_water_bytes=405 budget_bytes=33554432 tier_high_water_bytes={"V1":0,"V10":0,"V2":0,"V3":0,"V4":0,"V5":0,"V6":0,"V7":267,"V8":0} shared_high_water_bytes=138`+"\n", os.Getpid(), a.digest)
	require.Equal(t, line+line, stderr.String())
}

func TestW3FallbackQualifiedHandoff(t *testing.T) {
	a := &w3FallbackRun{dir: t.TempDir(), digest: w3FallbackSHA([]byte("toggle"))}
	o, err := rebuildfallbackaudit.StartExactWithBudget(nil, 1073741824)
	require.NoError(t, err)
	defer o.Stop()
	w3FinishExactTestCoverage()
	done := rebuildfallbackaudit.BeginEdges()
	edge := &graph.Edge{}
	rebuildfallbackaudit.ObserveEdge(rebuildfallbackaudit.V1, "", edge, edge)
	rebuildfallbackaudit.ObserveEdge(rebuildfallbackaudit.V4, "", edge, edge)
	tags := rebuildfallbackaudit.TakeEdge(edge, edge)
	done()
	rebuildfallbackaudit.SetLink([]byte("j"), []byte("v"), tags)
	rebuildfallbackaudit.SelectLink([]byte("j"), []byte("k"), []byte("v"))
	rebuildfallbackaudit.ObserveField("observed", rebuildfallbackaudit.FieldSite{})
	rebuildfallbackaudit.ObserveField("observed", rebuildfallbackaudit.FieldSite{})
	rebuildfallbackaudit.AcceptFields([]byte("k"), []byte("v"), []rebuildfallbackaudit.FieldSite{{}})
	var stderr bytes.Buffer
	require.NoError(t, w3FinishFallbackWorker(a, "lease", o, &stderr))
	require.Equal(t, fmt.Sprintf(`W3 fallback exact capacity: outcome=qualified pid=%d toggle_sha256=%s high_water_bytes=387 budget_bytes=1073741824 tier_high_water_bytes={"V1":160,"V10":0,"V2":0,"V3":0,"V4":0,"V5":0,"V6":0,"V7":257,"V8":0} shared_high_water_bytes=130`+"\n", os.Getpid(), a.digest), stderr.String())

	lineage, err := os.ReadFile(filepath.Join(a.dir, "lineage.ndjson"))
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf(`{"key":"6b","sha256":"%x","links":["V1","V4"],"fields":[{"Repo":"","FilePath":"","SymbolID":"","Name":"","ContractID":"","Field":"","TypeID":""}]}`+"\n", sha256.Sum256([]byte("v"))), string(lineage))
	worker, err := os.ReadFile(filepath.Join(a.dir, "worker.json"))
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`{
		"schema":"b2-fallback-exact-worker/2","toggle_sha256":%q,"pid":%d,"lease":"lease",
		"report":{"Counts":{"V1":1,"V2":0,"V3":0,"V4":1,"V5":0,"V6":0,"V7":1,"V8":0,"V10":0},
			"Completed":{"V1":true,"V2":true,"V3":true,"V4":true,"V5":true,"V6":true,"V7":true,"V8":true,"V10":true},"Invalid":{},"Finished":true},
		"chooser_event_diagnostics":{"V1":1,"V2":0,"V3":0,"V4":1,"V5":0,"V6":0,"V7":2,"V8":0,"V10":0},
		"lineage_sha256":"%x","high_water_bytes":387,"budget_bytes":1073741824,
		"tier_high_water_bytes":{"V1":160,"V2":0,"V3":0,"V4":0,"V5":0,"V6":0,"V7":257,"V8":0,"V10":0},"shared_high_water_bytes":130
	}`, a.digest, os.Getpid(), sha256.Sum256(lineage)), string(worker))
	require.NoFileExists(t, filepath.Join(a.dir, "refusal.json"))
}

func TestW3FallbackCapacityLineSurvivesLineageWriteFailure(t *testing.T) {
	a := &w3FallbackRun{dir: t.TempDir(), digest: w3FallbackSHA([]byte("toggle"))}
	path := filepath.Join(a.dir, "lineage.ndjson")
	require.NoError(t, os.WriteFile(path, []byte("already exists"), 0o600))
	o := rebuildfallbackaudit.StartExact(nil)
	defer o.Stop()
	w3FinishExactTestCoverage()
	var stderr bytes.Buffer
	require.ErrorIs(t, w3FinishFallbackWorker(a, "lease", o, &stderr), os.ErrExist)
	require.Equal(t, fmt.Sprintf(`W3 fallback exact capacity: outcome=qualified pid=%d toggle_sha256=%s high_water_bytes=0 budget_bytes=33554432 tier_high_water_bytes={"V1":0,"V10":0,"V2":0,"V3":0,"V4":0,"V5":0,"V6":0,"V7":0,"V8":0} shared_high_water_bytes=0`+"\n", os.Getpid(), a.digest), stderr.String())
	require.NoFileExists(t, filepath.Join(a.dir, "worker.json"))
	require.NoFileExists(t, filepath.Join(a.dir, "refusal.json"))
}

func w3FinishExactTestCoverage() {
	for _, tier := range []rebuildfallbackaudit.Tier{"V1", "V2", "V3", "V4", "V5", "V6", "V7", "V8", "V10"} {
		rebuildfallbackaudit.Complete(tier)
	}
	rebuildfallbackaudit.Finish()
}
