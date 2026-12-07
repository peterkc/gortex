package store_pebble

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/graph"
)

// RememberMatchEndpoints binds the cold edge and its two declarations to the
// selected private cut, before D72 restores held rows. The record scratch
// outlives the frozen batches and is deleted when the Contracts callback ends.
func (r *RebuildContractRecords) RememberMatchEndpoints(e *graph.Edge, repo string) (bool, error) {
	if err := r.ready(); err != nil {
		return false, err
	}
	proof, present, err := r.build.matchEndpointProof(nil, e, &repo)
	if err != nil || !present {
		return false, err
	}
	key := append(rebuildMatchScratch('z'), pendingEdgeKey(e)...)
	return true, r.build.putRebuildScratch(key, proof[:], goldBufferBytes, "contract match endpoint proof")
}

func (b *BuildStore) checkMatchEndpoints(budget *contractsSealBudget, e *graph.Edge) error {
	key := append(rebuildMatchScratch('z'), pendingEdgeKey(e)...)
	want, err := pendingGet(b.pending, key, copyValue)
	if err != nil {
		return err
	}
	if len(want) != len(HeadDigest{}) {
		return invalid("contract match missing selected endpoint proof")
	}
	got, present, err := b.matchEndpointProof(budget, e, nil)
	if err != nil {
		return err
	}
	if !present || !bytes.Equal(want, got[:]) {
		return invalid("contract match endpoint or payload changed after selection")
	}
	return nil
}

func checkColdMatchPayload(e *graph.Edge) error {
	if e.Kind != graph.EdgeMatches || e.From == "" || e.To == "" || e.From == e.To ||
		e.FilePath == "" || e.Line < 1 || e.CrossRepo || e.Meta != nil || e.Origin != graph.OriginASTResolved ||
		e.Confidence != 1 || e.ConfidenceLabel != "EXTRACTED" {
		return invalid("invalid cold contract match payload")
	}
	return nil
}

func checkMatchDeclaration(n *graph.Node, id string, expectedRepo *string) error {
	if n.ID != id || n.FilePath == "" || n.Kind == graph.KindBuiltin || n.Kind == graph.KindFile ||
		n.Kind == graph.KindContract || graph.IsProxyNode(n) || graph.IsProxyID(id) || graph.IsUnresolvedTarget(id) ||
		strings.HasPrefix(id, rebuildExternalImportPrefix) || (expectedRepo != nil && n.RepoPrefix != *expectedRepo) {
		return fmt.Errorf("invalid contract match endpoint %q", id)
	}
	return nil
}

// A missing node is a valid no-edge result at collection. At seal the same
// result invalidates the proof for a row that was already selected.
func (b *BuildStore) matchEndpointProof(budget *contractsSealBudget, e *graph.Edge, expectedRepo *string) (HeadDigest, bool, error) {
	if err := checkColdMatchPayload(e); err != nil {
		return HeadDigest{}, false, err
	}
	raw, err := encodeEdgeRecord(e, appendContractRowMetadata)
	if err != nil {
		return HeadDigest{}, false, err
	}
	present := true
	for _, id := range []string{e.From, e.To} {
		n, releaseDecode, err := pendingSealValue(b.pending, budget, "match-node", pendingNodeKey(id), decodeNode)
		if err != nil {
			return HeadDigest{}, false, err
		}
		if n == nil {
			releaseDecode()
			present = false
			continue
		}
		if err := checkMatchDeclaration(n, id, expectedRepo); err != nil {
			releaseDecode()
			return HeadDigest{}, false, err
		}
		raw = keyStrings(raw, n.ID, string(n.Kind), n.RepoPrefix, n.WorkspaceID, n.ProjectID, n.FilePath, n.Language)
		for _, site := range []int{n.StartLine, n.EndLine, n.StartColumn, n.EndColumn} {
			raw = appendKeyLine(raw, site)
		}
		releaseDecode()
	}
	if !present {
		return HeadDigest{}, false, nil
	}
	return blake3.Sum256(raw), true, nil
}
