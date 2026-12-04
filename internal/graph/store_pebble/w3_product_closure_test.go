// Packet-v2 RED/GREEN tests. Install only in a disposable Product export.
package store_pebble

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

func TestW3PhysicalClosure(t *testing.T) {
	edge := &graph.Edge{From: "a", To: "b", Kind: graph.EdgeCalls, Line: 30, FilePath: "a.go"}
	readPrivate := func(t *testing.T, b *BuildStore) (w3ClosureFacts, error) {
		t.Helper()
		s := b.pending.NewSnapshot()
		defer func() { require.NoError(t, s.Close()) }()
		visit := func(prefix []byte, yield func([]byte, []byte) error) error {
			return pendingVisit(t.Context(), s, prefix, func(r row) error { return yield(r.key, r.value) })
		}
		get := func(k []byte) ([]byte, error) { return pendingGet(s, k, copyValue) }
		return w3CheckClosure(visit, get, true)
	}
	t.Run("private-green", func(t *testing.T) {
		b := newBuild(t, FullProfile)
		seedBuild(b)
		facts, err := readPrivate(t, b)
		require.NoError(t, err)
		require.Equal(t, [3]int{4, 6, 6}, [3]int{facts.Nodes, facts.Out, facts.In})
		out := t.TempDir()
		t.Setenv("W3_OUT", out)
		require.NoError(t, b.w3PrivateClosure(t.Context(), "private-green"))
		raw, err := os.ReadFile(filepath.Join(out, "private-green-local-closure.ndjson"))
		require.NoError(t, err)
		var measurement struct {
			ElapsedNS  int64 `json:"elapsed_ns"`
			Rows       int   `json:"rows_scanned"`
			PointReads int   `json:"point_reads"`
		}
		require.NoError(t, json.Unmarshal(raw, &measurement))
		require.Positive(t, measurement.ElapsedNS)
		require.Equal(t, 16, measurement.Rows)
		require.Equal(t, 23, measurement.PointReads)
	})
	t.Run("private-red-orphan-reverse", func(t *testing.T) {
		b := newBuild(t, FullProfile)
		seedBuild(b)
		require.NoError(t, b.pending.Delete(pendingEdgeKey(edge), pebble.NoSync))
		_, err := readPrivate(t, b)
		require.ErrorContains(t, err, "orphan private incoming")
	})
	t.Run("private-red-missing-reverse", func(t *testing.T) {
		b := newBuild(t, FullProfile)
		seedBuild(b)
		require.NoError(t, b.pending.Delete(pendingReverseKey(edge, pendingEdgeKey(edge)), pebble.NoSync))
		_, err := readPrivate(t, b)
		require.ErrorContains(t, err, "missing/mismatched incoming")
	})
	t.Run("private-red-node-misfiled", func(t *testing.T) {
		b := newBuild(t, FullProfile)
		seedBuild(b)
		raw, err := pendingGet(b.pending, pendingNodeKey("a"), copyValue)
		require.NoError(t, err)
		require.NoError(t, b.pending.Set(pendingNodeKey("not-a"), raw, pebble.NoSync))
		_, err = readPrivate(t, b)
		require.ErrorContains(t, err, "node key/ID mismatch")
	})
	for _, change := range []string{"green", "red-orphan-reverse", "red-missing-reverse", "red-counter"} {
		t.Run("published-"+change, func(t *testing.T) {
			b := newBuild(t, FullProfile)
			seedBuild(b)
			require.NoError(t, b.Publish(t.Context()))
			switch change {
			case "red-orphan-reverse":
				require.NoError(t, b.db.Delete(outEdgeKey(edge, edgeIdentity(edge)), pebble.NoSync))
			case "red-missing-reverse":
				id := edgeIdentity(edge)
				key := append(keyStrings([]byte{familyEdge, edgeIn}, edge.To, string(edge.Kind)), id[:]...)
				require.NoError(t, b.db.Delete(key, pebble.NoSync))
			case "red-counter":
				require.NoError(t, b.db.Set(countKey("edges"), encodeCount(999), pebble.NoSync))
			}
			s := snapshot(t, b)
			visit, get := w3PublishedClosureRead(t.Context(), s)
			facts, err := w3CheckClosure(visit, get, false)
			switch change {
			case "green":
				require.NoError(t, err)
				require.Equal(t, [4]int{4, 6, 6, 2}, [4]int{facts.Nodes, facts.Out, facts.In, facts.Counters})
			case "red-orphan-reverse":
				require.NoError(t, s.VerifyEdgeIdentities(), "old one-way checker misses this orphan")
				require.ErrorContains(t, err, "orphan or unequal incoming")
			case "red-missing-reverse":
				require.ErrorContains(t, err, "outgoing edge missing/mismatched incoming row")
			case "red-counter":
				require.ErrorContains(t, err, "stored graph total differs")
			}
		})
	}
	t.Run("manifest-stage", func(t *testing.T) {
		ctx := t.Context()
		h, err := OpenHead(filepath.Join(t.TempDir(), "head"), testHeadIncarnation, FullProfile)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, h.Close()) })
		w := Witness{Input: HeadDigest{1}, Recipe: HeadDigest{2}, Profile: FullProfile, Stage: StageManifest}
		input := ManifestFile{Path: "a.go", Language: "go", Kind: 'f', Size: 1}
		tables, err := PrepareManifest(ctx, t.TempDir(), []ManifestFile{input}, w, testHeadIncarnation)
		require.NoError(t, err)
		_, err = h.PublishStage(ctx, tables)
		require.NoError(t, err)
		s := stageRead(t, h)
		actual, err := s.Publication()
		require.NoError(t, err)
		visit, _ := w3PublishedClosureRead(ctx, s)
		_, err = w3CheckCutWitness(visit, actual, "published-manifest")
		require.NoError(t, err)
		_, err = w3CheckCutWitness(visit, actual, "published-file_graph")
		require.ErrorContains(t, err, "wrong publication cut stage")
		t.Run("red-witnessed-value", func(t *testing.T) {
			key := keyStrings([]byte{familyManifest}, input.Path)
			changed := input
			changed.Content = HeadDigest{9}
			value, err := encodeManifestFile(changed)
			require.NoError(t, err)
			require.NoError(t, h.db.Set(key, value, pebble.NoSync))
			changedSnapshot := stageRead(t, h)
			changedVisit, _ := w3PublishedClosureRead(ctx, changedSnapshot)
			_, err = w3CheckCutWitness(changedVisit, actual, "published-manifest")
			require.ErrorContains(t, err, "stage witness differs from live rows")
		})
		// Restore the witnessed value before testing an extra family.
		original, err := encodeManifestFile(input)
		require.NoError(t, err)
		require.NoError(t, h.db.Set(keyStrings([]byte{familyManifest}, input.Path), original, pebble.NoSync))
		require.NoError(t, h.db.Set([]byte{familyNode, 'x'}, []byte{1}, pebble.NoSync))
		s2 := stageRead(t, h)
		visit, _ = w3PublishedClosureRead(ctx, s2)
		_, err = w3CheckCutWitness(visit, actual, "published-manifest")
		require.ErrorContains(t, err, "outside stage witness")
	})
}
