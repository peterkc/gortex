// Package store_pebble implements the native graph base for backend B.
// The component opener is private until the catalog can publish complete bases.
package store_pebble

import (
	"encoding/binary"
	"fmt"
	"math"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

// Revision 1: all secondary keys contain only big-endian integer references.
// Payload words are little-endian; variable data follows checked offsets.
// Revision 3 adds the ID-only recorded-file edge index for bounded projections.
// The existing unsupported-revision fixture keeps revision 2 unassigned.
const baseRevision uint64 = 3
const terminalBit uint64 = 1 << 63

func numberKey(prefix byte, ids ...uint64) []byte {
	key := make([]byte, 1+8*len(ids))
	key[0] = prefix
	for i, id := range ids {
		binary.BigEndian.PutUint64(key[1+8*i:], id)
	}
	return key
}
func logicalKey(id string) []byte { return append([]byte{'L'}, id...) }
func localBytes(id uint64) []byte { return numberKey(0, id)[1:] }
func parseLocal(raw []byte) (uint64, error) {
	if len(raw) != 8 {
		return 0, invalid("local ID width")
	}
	return binary.BigEndian.Uint64(raw), nil
}
func invalid(reason string) error {
	return fmt.Errorf("store_pebble: %s: %w", reason, storage.ErrCatalogInvalidValue)
}

func encodeFields(words []uint64, fields ...string) []byte {
	header := 8*len(words) + 16*len(fields)
	size := header
	for _, field := range fields {
		size += len(field)
	}
	raw := make([]byte, size)
	for i, word := range words {
		binary.LittleEndian.PutUint64(raw[8*i:], word)
	}
	offset := header
	for i, field := range fields {
		at := 8*len(words) + 16*i
		binary.LittleEndian.PutUint64(raw[at:], uint64(offset))
		binary.LittleEndian.PutUint64(raw[at+8:], uint64(len(field)))
		copy(raw[offset:], field)
		offset += len(field)
	}
	return raw
}
func decodeFields(raw []byte, wordCount, fieldCount int) ([]uint64, []string, error) {
	header := 8*wordCount + 16*fieldCount
	if len(raw) < header {
		return nil, nil, invalid("truncated graph record")
	}
	words := make([]uint64, wordCount)
	for i := range words {
		words[i] = binary.LittleEndian.Uint64(raw[8*i:])
	}
	fields := make([]string, fieldCount)
	end := uint64(header)
	for i := range fields {
		at := 8*wordCount + 16*i
		offset, size := binary.LittleEndian.Uint64(raw[at:]), binary.LittleEndian.Uint64(raw[at+8:])
		if offset != end || offset > uint64(len(raw)) || size > uint64(len(raw))-offset {
			return nil, nil, invalid("graph payload offset")
		}
		end = offset + size
		fields[i] = string(raw[offset:end])
	}
	if end != uint64(len(raw)) {
		return nil, nil, invalid("unbound graph payload bytes")
	}
	return words, fields, nil
}

func encodeNode(n *graph.Node, intern func(string) (uint64, error)) ([]byte, error) {
	meta, err := encodeMetadata(n.Meta)
	if err != nil {
		return nil, err
	}
	fetched, err := n.FetchedAt.MarshalBinary()
	if err != nil {
		return nil, err
	}
	words := []uint64{uint64(n.StartLine), uint64(n.EndLine), uint64(n.StartColumn), uint64(n.EndColumn), 0}
	if n.Stub {
		words[4] = 1
	}
	for _, text := range []string{string(n.Kind), n.Name, n.QualName, n.FilePath, n.Language, n.RepoPrefix, n.WorkspaceID, n.ProjectID, n.AbsoluteFilePath, n.Origin} {
		id, err := intern(text)
		if err != nil {
			return nil, err
		}
		words = append(words, id)
	}
	return encodeFields(words, n.ID, string(meta), string(fetched)), nil
}
func decodeNode(raw []byte, text func(uint64) (string, error)) (*graph.Node, error) {
	w, f, err := decodeFields(raw, 15, 3)
	if err != nil {
		return nil, err
	}
	if w[4] > 1 {
		return nil, invalid("node stub flag")
	}
	strings := make([]string, 10)
	for i := range strings {
		strings[i], err = text(w[5+i])
		if err != nil {
			return nil, err
		}
	}
	var fetched time.Time
	if err = fetched.UnmarshalBinary([]byte(f[2])); err != nil {
		return nil, err
	}
	n := &graph.Node{ID: f[0], Kind: graph.NodeKind(strings[0]), Name: strings[1], QualName: strings[2], FilePath: strings[3], Language: strings[4], RepoPrefix: strings[5], WorkspaceID: strings[6], ProjectID: strings[7], AbsoluteFilePath: strings[8], Origin: strings[9], StartLine: int(int64(w[0])), EndLine: int(int64(w[1])), StartColumn: int(int64(w[2])), EndColumn: int(int64(w[3])), Stub: w[4] == 1, FetchedAt: fetched}
	if n.Meta, err = decodeMetadata([]byte(f[1])); err != nil {
		return nil, err
	}
	return n, nil
}
func encodeEdge(e *graph.Edge, from, to uint64, intern func(string) (uint64, error)) ([]byte, error) {
	if math.IsNaN(e.Confidence) || math.IsInf(e.Confidence, 0) {
		return nil, invalid("non-finite edge confidence")
	}
	meta, err := encodeMetadata(e.Meta)
	if err != nil {
		return nil, err
	}
	words := []uint64{from, to, uint64(e.Line), math.Float64bits(e.Confidence), 0, 0, 0}
	if e.CrossRepo {
		words[4] = 1
	}
	if e.NameOnly {
		words[5] = 1
	}
	if e.Provisional {
		words[6] = 1
	}
	for _, text := range []string{string(e.Kind), e.FilePath, e.ConfidenceLabel, e.Origin, e.Tier, e.Context, e.ReturnUsage, e.Via, e.Alias} {
		id, err := intern(text)
		if err != nil {
			return nil, err
		}
		words = append(words, id)
	}
	return encodeFields(words, string(meta)), nil
}
func decodeEdge(raw []byte, text, endpoint func(uint64) (string, error)) (*graph.Edge, error) {
	w, f, err := decodeFields(raw, 16, 1)
	if err != nil {
		return nil, err
	}
	if w[4] > 1 || w[5] > 1 || w[6] > 1 {
		return nil, invalid("edge boolean flag")
	}
	confidence := math.Float64frombits(w[3])
	if math.IsNaN(confidence) || math.IsInf(confidence, 0) {
		return nil, invalid("non-finite edge confidence")
	}
	from, err := endpoint(w[0])
	if err != nil {
		return nil, err
	}
	to, err := endpoint(w[1])
	if err != nil {
		return nil, err
	}
	strings := make([]string, 9)
	for i := range strings {
		strings[i], err = text(w[7+i])
		if err != nil {
			return nil, err
		}
	}
	e := &graph.Edge{From: from, To: to, Line: int(int64(w[2])), Confidence: confidence, CrossRepo: w[4] == 1, NameOnly: w[5] == 1, Provisional: w[6] == 1, Kind: graph.EdgeKind(strings[0]), FilePath: strings[1], ConfidenceLabel: strings[2], Origin: strings[3], Tier: strings[4], Context: strings[5], ReturnUsage: strings[6], Via: strings[7], Alias: strings[8]}
	if e.Meta, err = decodeMetadata([]byte(f[0])); err != nil {
		return nil, err
	}
	return e, nil
}
