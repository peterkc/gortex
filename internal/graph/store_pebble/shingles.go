package store_pebble

import (
	"bytes"
	"context"
	"encoding/binary"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/clones"
	"github.com/zzet/gortex/internal/graph"
)

var (
	_ graph.CloneShingleWriter = (*BuildStore)(nil)
	_ graph.CloneShingleReader = (*Snapshot)(nil)
	_ graph.CloneCorpusPager   = (*Snapshot)(nil)
)

const shingleRows byte = 1
const shingleOwners byte = 2 // Private reverse lookup only; never sealed.

func shingleKey(repo, id string) []byte {
	return keyStrings([]byte{familyFileMeta, shingleRows}, repo, id)
}

func (b *BuildStore) BulkSetCloneShingles(repo string, rows map[string][]uint64) error {
	return b.withWrites(func() error {
		for id, values := range rows {
			if id == "" {
				continue
			}
			value := make([]byte, 0, len(values)*8)
			for _, v := range values {
				value = binary.LittleEndian.AppendUint64(value, v)
			}
			if err := b.updateShingles(id, shingleKey(repo, id), value); err != nil {
				return err
			}
		}
		return nil
	})
}

func (b *BuildStore) DeleteCloneShingles(ids []string) error {
	return b.withWrites(func() error {
		for id := range uniqueNonempty(ids) {
			if err := b.updateShingles(id, nil, nil); err != nil {
				return err
			}
		}
		return nil
	})
}

// The reverse lookup makes an overwrite or delete by node ID independent
// of repository. It stays private; only repository rows reach the head.
func (b *BuildStore) updateShingles(id string, key, value []byte) error {
	owner := keyStrings([]byte{familyFileMeta, shingleOwners}, id)
	prev, err := pendingGet(b.pending, owner, copyValue)
	if err != nil || (key == nil && prev == nil) {
		return err
	}
	batch := b.pending.NewBatch()
	defer batch.Close()
	if prev != nil && !bytes.Equal(prev, key) {
		if err := batch.Delete(prev, nil); err != nil {
			return err
		}
	}
	if key == nil {
		if err := batch.Delete(owner, nil); err != nil {
			return err
		}
	} else {
		if err := batch.Set(owner, key, nil); err != nil {
			return err
		}
		if err := batch.Set(key, value, nil); err != nil {
			return err
		}
	}
	return batch.Commit(pebble.NoSync)
}

func (s *Snapshot) LoadCloneShingles(repo string) (map[string][]uint64, error) {
	prefix := keyStrings([]byte{familyFileMeta, shingleRows}, repo)
	out := make(map[string][]uint64)
	err := scan(context.Background(), s, prefix, func(key, raw []byte) (bool, error) {
		id, err := readShingleID(key[len(prefix):])
		if err != nil {
			return false, err
		}
		shingles, _, err := readCloneShinglePayload(raw, false)
		if err != nil {
			return false, err
		}
		out[id] = decodeCloneShingles(shingles)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// The staged corpus stores a version byte and token count before the shingle
// words. Its length cannot be mistaken for a legacy shingles-only value.
const cloneShingleVersion = 1
const cloneShingleHeader = 1 + 8

func readCloneShinglePayload(raw []byte, counted bool) ([]byte, int, error) {
	if !counted && len(raw)%8 == 0 {
		return raw, 0, nil // unchanged legacy Publish and LoadCloneShingles contract
	}
	if len(raw) <= cloneShingleHeader || (len(raw)-cloneShingleHeader)%8 != 0 || raw[0] != cloneShingleVersion {
		return nil, 0, invalid("invalid or unversioned clone shingle row")
	}
	count := binary.LittleEndian.Uint64(raw[1:cloneShingleHeader])
	shingles := raw[cloneShingleHeader:]
	if count > uint64(^uint(0)>>1) || count < clones.MinTokens || uint64(len(shingles)/8) > count-clones.ShingleK+1 {
		return nil, 0, invalid("invalid clone token count")
	}
	return shingles, int(count), nil
}

func decodeCloneShingles(raw []byte) []uint64 {
	out := make([]uint64, len(raw)/8)
	for i := range out {
		out[i] = binary.LittleEndian.Uint64(raw[i*8:])
	}
	return out
}

func readShingleID(raw []byte) (string, error) {
	id, tail, err := readKeyString(raw)
	if err != nil || id == "" || len(tail) != 0 {
		return "", invalid("invalid clone shingle key")
	}
	return id, nil
}

// CloneCorpusPage reads the checked body cohort in node ID order. The sidecar
// carries bodies even when finalization drops their signatures; the selected
// terminal node carries the optional signature.
func (s *Snapshot) CloneCorpusPage(repo, after string, limit int) ([]graph.CloneCorpusRow, error) {
	if err := s.RequireStage(StageRelations); err != nil {
		return nil, err
	}
	const pageSize = 1024
	if limit <= 0 || limit > pageSize {
		limit = pageSize
	}
	prefix := keyStrings([]byte{familyFileMeta, shingleRows}, repo)
	start := prefix
	if after != "" {
		start = prefixEnd(shingleKey(repo, after))
	}
	var rows []graph.CloneCorpusRow
	err := scanRange(context.Background(), s, start, prefixEnd(prefix), func(key, raw []byte) (bool, error) {
		id, err := readShingleID(key[len(prefix):])
		if err != nil {
			return false, err
		}
		shingles, tokens, err := readCloneShinglePayload(raw, true)
		if err != nil {
			return false, err
		}
		n, err := s.GetNodeContext(context.Background(), id)
		if err != nil {
			return false, err
		}
		if n == nil || n.ID != id || n.RepoPrefix != repo || (n.Kind != graph.KindFunction && n.Kind != graph.KindMethod) {
			return false, invalid("clone shingle row has no matching callable")
		}
		if _, duplicate := n.Meta["clone_tokens"]; duplicate {
			return false, invalid("clone token count remains on finalized node")
		}
		signature, _ := n.Meta["clone_sig"].(string)
		rows = append(rows, graph.CloneCorpusRow{
			NodeID: id, RepoPrefix: repo, Shingles: decodeCloneShingles(shingles),
			TokenCount: tokens, Finalized: true, Signature: signature,
		})
		return len(rows) < limit, nil
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func checkShingleRow(r row) error {
	if len(r.key) < 2 || r.key[1] != shingleRows {
		return invalid("invalid clone shingle row")
	}
	if _, _, err := readCloneShinglePayload(r.value, false); err != nil {
		return err
	}
	_, rest, err := readKeyString(r.key[2:])
	if err != nil {
		return err
	}
	id, tail, err := readKeyString(rest)
	if err != nil || id == "" || len(tail) != 0 {
		return invalid("invalid clone shingle key")
	}
	return nil
}
