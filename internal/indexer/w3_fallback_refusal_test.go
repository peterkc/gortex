package indexer

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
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
	require.ErrorContains(t, refuse(rebuildfallbackaudit.V8), "reason=invalid_tier site=explicit_invalidate writer=observer tier=V8")
	path := filepath.Join(a.dir, "refusal.json")
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	var doc map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &doc))
	require.Equal(t, `"b2-fallback-exact-refusal/3"`, string(doc["schema"]))
	require.Equal(t, `"explicit_invalidate"`, string(doc["site"]))
	require.Equal(t, `"observer"`, string(doc["writer"]))
	require.Equal(t, `"none"`, string(doc["delete_origin"]))
	require.Equal(t, `""`, string(doc["delete_writer"]))
	require.Equal(t, `["V8"]`, string(doc["tiers"]))
	require.Equal(t, "null", string(doc["lineage_encoded_bytes"]))
	require.Equal(t, "405", string(doc["high_water_bytes"]))
	require.JSONEq(t, `{"pending":1,"relations":0,"call_moves":0,"factory_chain":0,"value_refs":0,"django":0,"grpc":0,"external_calls":0,"fn_value":0,"restore":0,"contracts":1,"observer":0,"lineage_encoder":0}`, string(doc["checked_writes_by_writer"]))
	require.JSONEq(t, string(doc["checked_writes_by_writer"]), string(doc["evaluated_writes_by_writer"]))
	require.JSONEq(t, `{"pending":0,"relations":0,"call_moves":0,"factory_chain":0,"value_refs":0,"django":0,"grpc":0,"external_calls":0,"fn_value":0,"restore":0,"contracts":0,"observer":0,"lineage_encoder":0}`, string(doc["after_latch_writes_by_writer"]))
	require.JSONEq(t, string(doc["after_latch_writes_by_writer"]), string(doc["v2_reasserted_by_writer"]))
	require.ErrorContains(t, refuse(rebuildfallbackaudit.V2), "exact fallback refusal write failed:")
	again, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, body, again)
	entries, err := os.ReadDir(a.dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, "refusal.json", entries[0].Name())
	require.Equal(t, 2, strings.Count(stderr.String(), "outcome=refused"))
	require.NotContains(t, stderr.String(), "private")
}

func TestW3FallbackQualifiedHandoff(t *testing.T) {
	a := &w3FallbackRun{dir: t.TempDir(), digest: w3FallbackSHA([]byte("toggle"))}
	o := rebuildfallbackaudit.StartExact(nil)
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
	require.Contains(t, stderr.String(), "outcome=qualified")

	lineage, err := os.ReadFile(filepath.Join(a.dir, "lineage.ndjson"))
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf(`{"key":"6b","sha256":"%x","links":["V1","V4"],"fields":[{"Repo":"","FilePath":"","SymbolID":"","Name":"","ContractID":"","Field":"","TypeID":""}]}`+"\n", sha256.Sum256([]byte("v"))), string(lineage))
	worker, err := os.ReadFile(filepath.Join(a.dir, "worker.json"))
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`{
		"schema":"b2-fallback-exact-worker/4","toggle_sha256":%q,"pid":%d,"lease":"lease",
		"report":{"Counts":{"V1":1,"V2":0,"V3":0,"V4":1,"V5":0,"V6":0,"V7":1,"V8":0,"V10":0},
			"Completed":{"V1":true,"V2":true,"V3":true,"V4":true,"V5":true,"V6":true,"V7":true,"V8":true,"V10":true},"Invalid":{},"Finished":true},
		"chooser_event_diagnostics":{"V1":1,"V2":0,"V3":0,"V4":1,"V5":0,"V6":0,"V7":2,"V8":0,"V10":0},
		"lineage_sha256":"%x","high_water_bytes":387,"budget_bytes":%d,
		"lineage_encoded_bytes":%d,"lineage_limit_bytes":%d,
		"checked_writes_by_writer":{"pending":1,"relations":1,"call_moves":0,"factory_chain":0,"value_refs":0,"django":0,"grpc":0,"external_calls":0,"fn_value":0,"restore":0,"contracts":1,"observer":0,"lineage_encoder":0},
		"evaluated_writes_by_writer":{"pending":1,"relations":1,"call_moves":0,"factory_chain":0,"value_refs":0,"django":0,"grpc":0,"external_calls":0,"fn_value":0,"restore":0,"contracts":1,"observer":0,"lineage_encoder":0},
		"after_latch_writes_by_writer":{"pending":0,"relations":0,"call_moves":0,"factory_chain":0,"value_refs":0,"django":0,"grpc":0,"external_calls":0,"fn_value":0,"restore":0,"contracts":0,"observer":0,"lineage_encoder":0},
		"v2_reasserted_by_writer":{"pending":0,"relations":0,"call_moves":0,"factory_chain":0,"value_refs":0,"django":0,"grpc":0,"external_calls":0,"fn_value":0,"restore":0,"contracts":0,"observer":0,"lineage_encoder":0},
		"tier_high_water_bytes":{"V1":160,"V2":0,"V3":0,"V4":0,"V5":0,"V6":0,"V7":257,"V8":0,"V10":0},"shared_high_water_bytes":130
	}`, a.digest, os.Getpid(), sha256.Sum256(lineage), rebuildfallbackaudit.DefaultExactBudgetBytes, len(lineage), w3FallbackLineageLimit), string(worker))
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
	require.Contains(t, stderr.String(), "outcome=write_error")
	require.NoFileExists(t, filepath.Join(a.dir, "worker.json"))
	require.NoFileExists(t, filepath.Join(a.dir, "refusal.json"))
}

func w3FinishExactTestCoverage() {
	for _, tier := range []rebuildfallbackaudit.Tier{"V1", "V2", "V3", "V4", "V5", "V6", "V7", "V8", "V10"} {
		rebuildfallbackaudit.Complete(tier)
	}
	rebuildfallbackaudit.Finish()
}

func TestW3FallbackEncodedLineageLimit(t *testing.T) {
	// Use repeatable moderate rows. Exercise the actual writer boundary
	// without retaining a second 128 MiB buffer or writing it to disk.
	row := rebuildfallbackaudit.PublishedRow{Key: strings.Repeat("a", 65536)}
	raw, err := json.Marshal(row)
	require.NoError(t, err)
	rowSize := int64(len(raw) + 1)
	repeat := w3FallbackLineageLimit / rowSize
	last := w3FallbackLineageLimit % rowSize
	if last < rowSize-65536 {
		repeat--
		last += rowSize
	}
	rows := make([]rebuildfallbackaudit.PublishedRow, repeat+1)
	for i := int64(0); i < repeat; i++ {
		rows[i] = row
	}
	rows[repeat] = rebuildfallbackaudit.PublishedRow{Key: strings.Repeat("a", int(last-rowSize+65536))}
	var written w3FallbackLineageByteCounter
	size, err := w3EncodeFallbackLineage(&written, rows, w3FallbackLineageLimit)
	require.NoError(t, err)
	require.Equal(t, int64(134217728), size)
	require.Equal(t, size, int64(written), "the row that reaches the cap must be written")
	lastRow, err := json.Marshal(rows[repeat])
	require.NoError(t, err)
	prefixSize := size - int64(len(lastRow)+1)
	rows[repeat].Key += "a"
	written = 0
	size, err = w3EncodeFallbackLineage(&written, rows, w3FallbackLineageLimit)
	require.ErrorIs(t, err, errW3FallbackLineageLimit)
	require.Equal(t, int64(134217729), size)
	require.Equal(t, prefixSize, int64(written), "the excess row must not be written")
}

type w3FallbackLineageByteCounter int64

func (c *w3FallbackLineageByteCounter) Write(p []byte) (int, error) {
	*c += w3FallbackLineageByteCounter(len(p))
	return len(p), nil
}

func TestW3FallbackSerializerRefusalHandoff(t *testing.T) {
	a := &w3FallbackRun{dir: t.TempDir(), digest: w3FallbackSHA([]byte("toggle"))}
	o := rebuildfallbackaudit.StartExact(nil)
	defer o.Stop()
	w3FinishExactTestCoverage()
	done := rebuildfallbackaudit.BeginEdges()
	edge := &graph.Edge{}
	rebuildfallbackaudit.ObserveEdge(rebuildfallbackaudit.V2, "", edge, edge)
	tags := rebuildfallbackaudit.TakeEdge(edge, edge)
	done()
	rebuildfallbackaudit.SetLink([]byte("j"), []byte("v"), tags)
	rebuildfallbackaudit.SelectLink([]byte("j"), []byte("k"), []byte("v"))
	var stderr bytes.Buffer
	require.ErrorContains(t, w3FinishFallbackWorkerWithLimit(a, "lease", o, &stderr, 1), "reason=serializer_limit site=lineage_limit writer=lineage_encoder tier=observer")
	var doc map[string]json.RawMessage
	body, err := os.ReadFile(filepath.Join(a.dir, "refusal.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(body, &doc))
	require.Equal(t, `"lineage_limit"`, string(doc["site"]))
	require.Equal(t, `"none"`, string(doc["delete_origin"]))
	require.Equal(t, `""`, string(doc["delete_writer"]))
	require.Equal(t, "1", string(doc["lineage_limit_bytes"]))
	var size int64
	require.NoError(t, json.Unmarshal(doc["lineage_encoded_bytes"], &size))
	require.Greater(t, size, int64(1))
	require.NoFileExists(t, filepath.Join(a.dir, "worker.json"))
	require.NoFileExists(t, filepath.Join(a.dir, "lineage.ndjson"))
}

func TestW3FallbackReassertedWorkerAndRefusalWire(t *testing.T) {
	for _, refuse := range []bool{false, true} {
		t.Run(fmt.Sprintf("refuse=%t", refuse), func(t *testing.T) {
			a := &w3FallbackRun{dir: t.TempDir(), digest: w3FallbackSHA([]byte("toggle"))}
			o := rebuildfallbackaudit.StartExact(nil)
			defer o.Stop()
			w3FinishExactTestCoverage()
			done := rebuildfallbackaudit.BeginEdges()
			edge := &graph.Edge{}
			rebuildfallbackaudit.ObserveEdge(rebuildfallbackaudit.V2, "", edge, edge)
			tags := rebuildfallbackaudit.TakeEdge(edge, edge)
			done()
			key, raw := []byte("private key"), []byte("private payload")
			rebuildfallbackaudit.SetLink(key, raw, tags)
			rebuildfallbackaudit.DeleteLink(key, rebuildfallbackaudit.DeleteOriginPolicyRevert)
			writer := rebuildfallbackaudit.WriterFnValue
			if refuse {
				writer = rebuildfallbackaudit.WriterPending
			}
			rebuildfallbackaudit.SetLink(key, raw, 0, writer)
			rebuildfallbackaudit.SelectLink(key, key, raw)
			var stderr bytes.Buffer
			err := w3FinishFallbackWorker(a, "lease", o, &stderr)
			name := "worker.json"
			if refuse {
				require.ErrorContains(t, err, "site=untagged_overwrite")
				name = "refusal.json"
				require.NoFileExists(t, filepath.Join(a.dir, "lineage.ndjson"))
			} else {
				require.NoError(t, err)
				lineage, err := os.ReadFile(filepath.Join(a.dir, "lineage.ndjson"))
				require.NoError(t, err)
				require.Empty(t, lineage)
			}
			var doc map[string]json.RawMessage
			body, err := os.ReadFile(filepath.Join(a.dir, name))
			require.NoError(t, err)
			require.NoError(t, json.Unmarshal(body, &doc))
			if refuse {
				require.Equal(t, `"policy_revert"`, string(doc["delete_origin"]))
				require.Equal(t, `"pending"`, string(doc["delete_writer"]))
				require.Contains(t, string(doc["after_latch_writes_by_writer"]), `"relations":1`)
				require.Contains(t, string(doc["v2_reasserted_by_writer"]), `"fn_value":0`)
			} else {
				require.Contains(t, string(doc["v2_reasserted_by_writer"]), `"fn_value":1`)
				require.Contains(t, string(doc["evaluated_writes_by_writer"]), `"relations":1`)
				require.Contains(t, string(doc["chooser_event_diagnostics"]), `"V2":1`)
				require.Contains(t, string(doc["report"]), `"V2":0`)
			}
			require.NotContains(t, string(body), "private")
			require.NotContains(t, stderr.String(), "private")
		})
	}
}
