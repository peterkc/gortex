package store_pebble

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"go/token"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/pathkey"
)

// D131 evidence is private to a checked cold build. The receipt records the
// original edge bytes and accepted declaration identity, not later metadata.
// The separate link recorder must still name the original winning key.
func rebuildGoMethodReceiptKey(edge []byte) []byte {
	return append([]byte{'g', 'q', 0, 'r'}, edge...)
}

func rebuildGoMethodRepairKey(edge []byte) []byte {
	return append([]byte{'g', 'q', 0, 'm'}, edge...)
}

var (
	rebuildGoMethodFrontierKey = []byte{'g', 'q', 0, 'f'}
	rebuildGoMethodOutcomeKey  = []byte{'g', 'q', 0, 'o'}
)

const (
	rebuildGoMethodNoPending byte = 1
	rebuildGoMethodPending   byte = 2
	rebuildGoMethodNoTypes   byte = 3
	rebuildGoMethodScanned   byte = 4
)

func rebuildGoMethodIdentity(n *graph.Node) [sha256.Size]byte {
	var raw []byte
	for _, field := range []string{n.ID, string(n.Kind), n.Language, n.RepoPrefix, n.FilePath, n.Name} {
		raw = appendMetaString(raw, field)
	}
	for _, line := range []int{n.StartLine, n.EndLine, n.StartColumn, n.EndColumn} {
		raw = binary.AppendVarint(raw, int64(line))
	}
	return sha256.Sum256(raw)
}

// Match GoExtractor.emitMethod, including its bare (non-generic) receiver
// name and declaration site. The caller supplies only this receipt's elected
// methods. This is not an ID-spelling exception for arbitrary absent owners.
func rebuildGoMethodReceiptMatches(file string, e *graph.Edge, n *graph.Node) bool {
	if n == nil || n.Language != "go" || n.RepoPrefix != "" || !token.IsIdentifier(n.Name) ||
		e.Kind != graph.EdgeMemberOf || e.CrossRepo || e.FilePath == "" || e.FilePath != pathkey.Normalize(file) ||
		n.FilePath != e.FilePath || n.StartLine <= 0 || n.EndLine < n.StartLine || n.StartLine != e.Line {
		return false
	}
	receiver, ok := n.Meta["receiver"].(string)
	return ok && token.IsIdentifier(receiver) && e.To == e.FilePath+"::"+receiver
}

func (b *BuildStore) recordRebuildGoMethodReceipt(e *graph.Edge, n *graph.Node) error {
	raw, err := encodeEdge(e)
	if err != nil {
		return err
	}
	edge, declaration := sha256.Sum256(raw), rebuildGoMethodIdentity(n)
	return b.pending.Set(rebuildGoMethodReceiptKey(pendingEdgeKey(e)), append(edge[:], declaration[:]...), pebble.NoSync)
}

// RecordRebuildGoMethodFrontier records the actual original main pending
// branch, even when caller selection or resolution yields no moves.
func (b *BuildStore) RecordRebuildGoMethodFrontier(hadPending bool) error {
	return b.withWrites(func() error {
		branch := rebuildGoMethodNoPending
		if hadPending {
			branch = rebuildGoMethodPending
		}
		return b.pending.Set(rebuildGoMethodFrontierKey, []byte{branch}, pebble.NoSync)
	})
}

func readGoMethodEvidence(reader pebble.Reader, key []byte, size int) ([]byte, error) {
	return pendingGet(reader, key, func(raw []byte) ([]byte, error) {
		if len(raw) != size {
			return nil, invalid("Go method owner evidence format")
		}
		return bytes.Clone(raw), nil
	})
}

func (b *BuildStore) rebuildGoMissingMethodOwnerProved(r row, e *graph.Edge, extractorOf func(string) string) (bool, error) {
	if e.Kind != graph.EdgeMemberOf || extractorOf == nil || extractorOf(e.FilePath) != "go" || e.CrossRepo {
		return false, nil
	}
	receipt, err := readGoMethodEvidence(b.pending, rebuildGoMethodReceiptKey(r.key), 2*sha256.Size)
	if err != nil || receipt == nil {
		return false, err
	}
	edge := sha256.Sum256(r.value)
	if !bytes.Equal(receipt[:sha256.Size], edge[:]) {
		return false, nil
	}
	winner, err := readRebuildEdgeCustody(b.pending, r.key)
	if err != nil || !bytes.Equal(winner.raw, r.key) {
		return false, err
	}
	method, err := pendingGet(b.pending, pendingNodeKey(e.From), decodeNodeLight)
	if err != nil || method == nil {
		return false, err
	}
	declaration := rebuildGoMethodIdentity(method)
	if !bytes.Equal(receipt[sha256.Size:], declaration[:]) {
		return false, nil
	}
	branch, err := readGoMethodEvidence(b.pending, rebuildGoMethodFrontierKey, 1)
	if err != nil {
		return false, err
	}
	if branch == nil {
		return true, nil
	}
	outcome, err := readGoMethodEvidence(b.pending, rebuildGoMethodOutcomeKey, 1)
	if err != nil {
		return false, err
	}
	repair, err := readGoMethodEvidence(b.pending, rebuildGoMethodRepairKey(r.key), sha256.Size)
	if err != nil {
		return false, err
	}
	switch branch[0] {
	case rebuildGoMethodNoPending:
		return outcome == nil && repair == nil, nil
	case rebuildGoMethodPending:
		if outcome == nil {
			return false, nil
		}
		switch outcome[0] {
		case rebuildGoMethodNoTypes:
			return repair == nil, nil
		case rebuildGoMethodScanned:
			return bytes.Equal(repair, edge[:]), nil
		}
	}
	return false, nil
}
