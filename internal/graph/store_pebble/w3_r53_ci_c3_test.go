// Disposable R53 SMALL FIXTURE. Consumes actual Product observer streams.
package store_pebble

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestR53SmallFixtureC3Handoff(t *testing.T) {
	dir := os.Getenv("R53_SMALL_FIXTURE_RECEIPTS")
	require.NotEmpty(t, dir, "invoke through TestR53SmallFixtureWholeSequence")
	require.True(t, filepath.IsAbs(dir))
	require.Equal(t, "PRODUCT", filepath.Base(dir))
	input := func(name string) w3K3EdgeInput {
		t.Helper()
		path := filepath.Join(dir, name)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NotEmpty(t, data, name)
		require.Less(t, len(data), 16<<20, "small fixture only: %s", name)
		return w3K3EdgeInput{Path: path, SHA: fmt.Sprintf("%x", sha256.Sum256(data)), Size: int64(len(data))}
	}
	private := input("post-restore-physical.ndjson.gz")
	batch := input("contract-batches.ndjson")
	counts, err := w3K3SpringBatch(batch)
	require.NoError(t, err)
	require.Positive(t, counts[0], "real terminal N rows")
	require.Positive(t, counts[1], "real terminal E rows")
	newProjection := func() *w3K3Projection {
		return &w3K3Projection{nodes: make(map[string]w3K3ProjectionNode), pending: make(map[string]w3K3ProjectionEdge), shapes: make(map[string]w3K3ProjectionWire)}
	}
	for _, cut := range []string{"published-relations", "publication"} {
		t.Run(cut, func(t *testing.T) {
			logical, physical := input(cut+".ndjson"), input(cut+"-physical.ndjson.gz")
			p := newProjection()
			require.NoError(t, p.readPrivate(private))
			require.NotEmpty(t, p.nodes)
			require.NotEmpty(t, p.pending)
			if cut == "publication" {
				require.NoError(t, p.readBatch(batch))
				require.Contains(t, p.nodes, "env::R53FIXTURETOKEN")
			} else {
				require.NotContains(t, p.nodes, "env::R53FIXTURETOKEN")
			}
			require.NoError(t, p.bindLogical(logical))
			result, err := w3K3EdgeCheck(logical, physical, nil)
			require.NoError(t, err)
			require.Positive(t, result.Edges)
			require.Equal(t, len(p.pending), result.Edges)
			require.Equal(t, len(p.nodes), result.Nodes)
			for _, count := range result.Families {
				require.Positive(t, count)
			}
			// Under a false declared seal, the real reader must refuse even
			// when its bytes are otherwise valid.
			badSeal := physical
			badSeal.SHA = fmt.Sprintf("%064d", 0)
			_, err = w3K3EdgeCheck(logical, badSeal, nil)
			require.ErrorContains(t, err, "sealed input digest or byte count differs")
			// Re-seal a valid NDJSON transport with one logical row missing.
			// This must fail by complete membership, not merely the hash check.
			raw, err := os.ReadFile(logical.Path)
			require.NoError(t, err)
			_, tail, found := bytes.Cut(raw, []byte("\n"))
			require.True(t, found)
			require.NotEmpty(t, tail)
			bad := w3K3ProjectionFixtureInput(t, t.TempDir(), "missing-row.ndjson", tail)
			require.ErrorContains(t, p.bindLogical(bad), "missing logical N/E rows")
			// The fixture's own witness must not qualify as a full D26 witness.
			stage := StageRelations
			if cut == "publication" {
				stage = StageSearch
			}
			_, _, err = w3K3ProjectionWitness(w3K3ProjectionSpec{Witness: input(cut+"-witness.ndjson")}, stage)
			require.ErrorContains(t, err, "missing or foreign supported built stage witness")
		})
	}
	// Genuine typed rows, with one complete duplicate inserted and re-sealed.
	raw, err := os.ReadFile(batch.Path)
	require.NoError(t, err)
	first, _, found := bytes.Cut(raw, []byte("\n"))
	require.True(t, found)
	duplicated := append(append(bytes.Clone(raw), first...), '\n')
	bad := w3K3ProjectionFixtureInput(t, t.TempDir(), "duplicate-batch.ndjson", duplicated)
	_, err = w3K3SpringBatch(bad)
	require.ErrorContains(t, err, "duplicate prewrite identity")
	p := newProjection()
	require.NoError(t, p.readPrivate(private))
	require.ErrorContains(t, p.readBatch(bad), "duplicate qualified terminal batch row")
	fmt.Println("R53_SMALL_FIXTURE_C3_HANDOFF PASS (real producer/cuts; no corpus/VM credit)")
}
