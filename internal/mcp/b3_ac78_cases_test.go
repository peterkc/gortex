package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

type ac78Edit struct {
	Name   string          `json:"name"`
	Before json.RawMessage `json:"before"`
	After  json.RawMessage `json:"after"`
}

func ac78CaseInput(t *testing.T, name string, out any) []byte {
	t.Helper()
	b, err := ac78Data.ReadFile(ac78DataDir + "cases/" + name)
	require.NoError(t, err, name)
	require.NoError(t, ac78Decode(b, out), name)
	return b
}

func ac78CaseIndex(t *testing.T, base, name string, roots map[string]string, evidence map[string][]byte, checks *ac78Checks) ac78Capture {
	t.Helper()
	var sources map[string]string
	var manifest map[string]ac78Source
	ac78CaseInput(t, name+"/sources.json", &sources)
	ac78CaseInput(t, name+"/MANIFEST.json", &manifest)
	require.NotEmpty(t, sources, name)
	require.Len(t, manifest, len(sources), name)
	for file, text := range sources {
		require.True(t, fs.ValidPath(file) && file != "." && !strings.Contains(file, "\\"), file)
		entry := manifest[file]
		require.Equal(t, entry.SHA256, ac78Digest([]byte(text)), file)
		require.Equal(t, entry.Size, len(text), file)
		require.Equal(t, "supported", entry.Selection, file)
	}
	roots[name] = filepath.Join(base, name)
	return ac78Index(t, sources, manifest, name, roots[name], evidence, checks)
}

// Read and check every exact-before receipt against the original graph, not
// a partially edited graph. If any receipt is absent or duplicated, apply none.
func ac78CheckEdits(t *testing.T, name string, native []byte, evidence map[string][]byte, checks *ac78Checks) ([][]byte, []ac78Edit, bool) {
	t.Helper()
	var edits []ac78Edit
	evidence["capture/"+name+"/edits.json"] = ac78CaseInput(t, name+"/edits.json", &edits)
	require.NotEmpty(t, edits)
	rows := bytes.Split(bytes.TrimSuffix(native, []byte{'\n'}), []byte{'\n'})
	ok := true
	seen := make(map[string]bool)
	for i := range edits {
		edit := &edits[i]
		require.NotEmpty(t, edit.Name)
		var before, after bytes.Buffer
		require.NoError(t, json.Compact(&before, edit.Before))
		require.NoError(t, json.Compact(&after, edit.After))
		require.False(t, seen[before.String()], "duplicate before row: %s", edit.Name)
		seen[before.String()] = true
		edit.Before, edit.After = before.Bytes(), after.Bytes()
		matches := 0
		for _, row := range rows {
			if bytes.Equal(row, edit.Before) {
				matches++
			}
		}
		checks.equal(t, name+"/exact-before/"+edit.Name, 1, matches)
		ok = ok && matches == 1
	}
	return rows, edits, ok
}

func ac78ApplyEdits(rows [][]byte, edits []ac78Edit) []byte {
	replace := make(map[string][]byte, len(edits))
	for _, e := range edits {
		replace[string(e.Before)] = e.After
	}
	result := make([][]byte, 0, len(rows))
	for _, row := range rows {
		if after, ok := replace[string(row)]; ok {
			if bytes.Equal(after, []byte("null")) {
				continue
			}
			row = after
		}
		result = append(result, row)
	}
	return ac78NDJSON(result)
}

var ac78BucketRequests = []ac78Request{{
	"four_root_paths", "smart_context",
	`{"task":"RootAlpha RootBravo RootCharlie RootDelta","entry_point":"bucket.go::FocusAnchor","max_symbols":5,"include_call_paths":true,"include_flows":false}`,
	(*Server).handleSmartContext, true, false,
}}

func ac78SyntheticCases(t *testing.T, base string, roots map[string]string, evidence map[string][]byte, checks *ac78Checks) {
	t.Helper()
	const name = "bucket"
	const fillerPrefix = "ac78-filler::"
	const nativeCount = 2000
	native := ac78CaseIndex(t, base, name, roots, evidence, checks)
	before := native.store.NodeCount()
	require.Less(t, before, nativeCount, "source fixture is not small enough for exact padding")
	fillers := make([]*graph.Node, nativeCount-before)
	for i := range fillers {
		id := fmt.Sprintf("%s%04d", fillerPrefix, i)
		fillers[i] = &graph.Node{ID: id, Kind: graph.KindVariable, Name: id, Language: "go"}
	}
	// The native graph and its exact-name search retain the production store.
	// No request override, synthetic count implementation, or edge to a filler.
	require.NoError(t, native.store.(interface {
		AddBatchChecked([]*graph.Node, []*graph.Edge) error
	}).AddBatchChecked(fillers, nil))
	require.Equal(t, nativeCount, native.store.NodeCount())
	ac78PutJSON(t, evidence, "capture/bucket/padding.json", map[string]any{
		"source_nodes": before, "filler_count": len(fillers), "filler_kind": graph.KindVariable,
		"filler_id_prefix": fillerPrefix, "native_nodes": native.store.NodeCount(),
	})
	nodes, edges := native.store.AllNodes(), native.store.AllEdges()
	builtinIDs := []string{}
	for _, n := range nodes {
		if n.Kind == graph.KindBuiltin {
			builtinIDs = append(builtinIDs, n.ID)
		}
	}
	slices.Sort(builtinIDs)
	checks.equal(t, "bucket/native-builtin-nodes", []string{"builtin::go::len"}, builtinIDs)
	stream, err := ac78GraphNDJSON(nodes, edges)
	require.NoError(t, err)
	evidence["capture/bucket/padded-graph.ndjson"] = stream
	requests := append(slices.Clone(ac78BucketRequests), ac78TopologyRequests("bucket.go::SentinelProbe", `len("a")`, "bucket.go", true)...)
	text := ac78TextSource{native.idx, "native-bucket"}
	nativeReply := ac78RunRequests(t, "bucket-native", native, requests, checks, text)
	evidence["replies/bucket-native/replies.ndjson"] = nativeReply
	nativePack := ac78BucketPack(t, "bucket-native", nativeReply, 4, checks)

	rows, edits, ok := ac78CheckEdits(t, name, stream, evidence, checks)
	if !ok {
		const skipped = "{\"control\":\"skipped\",\"reason\":\"edit-before-mismatch\"}\n"
		evidence["capture/bucket/control.ndjson"] = []byte(skipped)
		evidence["replies/bucket-control/replies.ndjson"] = []byte(skipped)
		evidence["replies/bucket-conditional/replies.ndjson"] = []byte(skipped)
		return
	}
	controlBytes := ac78ApplyEdits(rows, edits)
	evidence["capture/bucket/control.ndjson"] = controlBytes
	control := ac78LoadGraph(t, controlBytes, native.idx.RootPath())
	require.Equal(t, nativeCount-1, control.store.NodeCount())
	controlReply := ac78RunRequests(t, "bucket-control", control, requests, checks, text)
	evidence["replies/bucket-control/replies.ndjson"] = controlReply
	controlPack := ac78BucketPack(t, "bucket-control", controlReply, 3, checks)
	checks.record(t, "bucket/native-stale-tag", "same nonempty native etag in both full packs", []string{nativePack.ETag, controlPack.ETag}, nativePack.ETag != "" && nativePack.ETag == controlPack.ETag)
	if nativePack.ETag == "" {
		evidence["replies/bucket-conditional/replies.ndjson"] = []byte("{\"control\":\"skipped\",\"reason\":\"missing-native-etag\"}\n")
		return
	}
	conditional := ac78BucketRequests[0]
	conditional.label = "native_tag_replay"
	conditional.args = strings.TrimSuffix(conditional.args, "}") + `,"if_none_match":` + strconv.Quote(nativePack.ETag) + `}`
	conditionalReply := ac78RunRequests(t, "bucket-conditional", control, []ac78Request{conditional}, checks, ac78TextSource{})
	evidence["replies/bucket-conditional/replies.ndjson"] = conditionalReply
	conditionalPack := ac78BucketPack(t, "bucket-conditional", conditionalReply, 0, checks)
	checks.equal(t, "bucket/native-stale-validator", true, conditionalPack.NotModified)
	checks.equal(t, "bucket/validator-tag", nativePack.ETag, conditionalPack.ETag)
}

type ac78ObservedPack struct {
	ETag        string `json:"etag"`
	NotModified bool   `json:"not_modified"`
	InPack      struct {
		CallPaths []struct {
			Root   string `json:"root"`
			Anchor string `json:"anchor"`
			Length int    `json:"length"`
		} `json:"call_paths"`
	} `json:"in_pack"`
}

func ac78BucketPack(t *testing.T, name string, reply []byte, want int, checks *ac78Checks) ac78ObservedPack {
	t.Helper()
	var envelope struct {
		Reply struct {
			Structured json.RawMessage `json:"structuredContent"`
		} `json:"reply"`
	}
	var body ac78ObservedPack
	// The pack request leads the stream; topology probes follow it.
	line, _, _ := bytes.Cut(reply, []byte{'\n'})
	err := json.Unmarshal(line, &envelope)
	if err == nil {
		err = json.Unmarshal(envelope.Reply.Structured, &body)
	}
	checks.record(t, name+"/pack-envelope", "parseable structured payload", fmt.Sprint(err), err == nil)
	actualPaths := make([]string, 0, len(body.InPack.CallPaths))
	for _, p := range body.InPack.CallPaths {
		actualPaths = append(actualPaths, fmt.Sprintf("%s -> %s (%d)", p.Root, p.Anchor, p.Length))
	}
	expectedPaths := []string{
		"bucket.go::RootAlpha -> bucket.go::FocusAnchor (1)",
		"bucket.go::RootBravo -> bucket.go::FocusAnchor (1)",
		"bucket.go::RootCharlie -> bucket.go::FocusAnchor (1)",
		"bucket.go::RootDelta -> bucket.go::FocusAnchor (1)",
	}
	checks.equal(t, name+"/ordered-call-paths", expectedPaths[:want], actualPaths)
	if want != 0 {
		checks.equal(t, name+"/full-pack-not-modified", false, body.NotModified)
	}
	return body
}
