// R51 observer for disposable W3 exports only.
package store_pebble

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"

	"github.com/cockroachdb/pebble/v2"
	"github.com/zzet/gortex/internal/graph"
)

var w3R51ClonePrefix = []byte{familyFileMeta, shingleRows}

type w3R51ProductCloneRow struct {
	ID          string         `json:"id"`
	Repo        string         `json:"repo"`
	File        string         `json:"file"`
	Kind        graph.NodeKind `json:"kind"`
	Count       int            `json:"token_count"`
	Words       int            `json:"shingle_count"`
	KeyHex      string         `json:"key_hex"`
	Bytes       []byte         `json:"value_bytes"`
	Signature   *string        `json:"node_signature"`
}

// W3R51ClonePrivate observes counted sidecars from the same quiet working cut.
// The existing raw and held N streams remain the custody for deferred bodies
// that never have a versioned sidecar in the link column.
func (b *BuildStore) W3R51ClonePrivate(ctx context.Context, tag string) error {
	if os.Getenv("W3_R51_CL") != "1" || os.Getenv("W3_PRODUCT_CHILD") != "1" {
		return nil
	}
	var finalized bool
	switch tag {
	case "raw-admission", "post-isolation":
	case "pre-framework-1", "post-restore":
		finalized = true
	default:
		return nil
	}
	return w3R51ProductCloneRows(tag, finalized, nil, func(yield func([]byte, []byte, *graph.Node) error) error {
		return b.RebuildView().visit(ctx, w3R51ClonePrefix, func(snap *pebble.Snapshot, r row) error {
			id, err := w3R51ProductCloneID(r.key)
			if err != nil {
				return err
			}
			n, err := pendingGet(snap, pendingNodeKey(id), decodeNode)
			if err != nil {
				return err
			}
			return yield(r.key, r.value, n)
		})
	})
}

// W3R51ClonePublished uses the already-open snapshot. FileGraph has raw N
// and no serving CloneCorpusPage yet; post-Relations joins the terminal N.
func (s *Snapshot) W3R51ClonePublished(ctx context.Context, tag string) error {
	if os.Getenv("W3_R51_CL") != "1" || os.Getenv("W3_PRODUCT_CHILD") != "1" {
		return nil
	}
	var stage Stage
	switch tag {
	case "published-file_graph":
		stage = StageFileGraph
	case "published-relations":
		stage = StageRelations
	case "published-contracts":
		stage = StageContracts
	case "publication":
		stage = StageSearch
	default:
		return nil
	}
	w, err := s.Publication()
	if err != nil {
		return err
	}
	if w.Stage != stage {
		return fmt.Errorf("R51 clone cut %q: got %s, want %s", tag, w.Stage, stage)
	}
	return w3R51ProductCloneRows(tag, stage != StageFileGraph, &w, func(yield func([]byte, []byte, *graph.Node) error) error {
		return scan(ctx, s, w3R51ClonePrefix, func(key, value []byte) (bool, error) {
			id, err := w3R51ProductCloneID(key)
			if err != nil {
				return false, err
			}
			n, err := s.GetNodeContext(ctx, id)
			if err != nil {
				return false, err
			}
			return true, yield(key, value, n)
		})
	})
}

func w3R51ProductCloneID(key []byte) (string, error) {
	if !bytes.HasPrefix(key, w3R51ClonePrefix) {
		return "", invalid("R51 invalid clone sidecar key")
	}
	repo, rest, err := readKeyString(key[len(w3R51ClonePrefix):])
	if err != nil || repo != "" {
		return "", invalid("R51 clone sidecar outside the exact empty repo")
	}
	return readShingleID(rest)
}

func w3R51ProductCloneRows(tag string, finalized bool, w *Witness, visit func(func([]byte, []byte, *graph.Node) error) error) error {
	return W3ProductRows("r51-cl-product-"+tag+".ndjson.gz", true, func(enc *json.Encoder) error {
		var rows, keyBytes, valueBytes uint64
		if err := visit(func(key, value []byte, n *graph.Node) error {
			observed, err := w3R51ProductCloneDecode(key, value, n, finalized)
			if err != nil {
				return err
			}
			rows++
			keyBytes += uint64(len(key))
			valueBytes += uint64(len(value))
			return enc.Encode(observed)
		}); err != nil {
			return err
		}
		return enc.Encode(map[string]any{
			"record": "complete", "cut": tag, "repo": "", "finalized": finalized, "witness": w,
			"rows": rows, "key_bytes": keyBytes, "value_bytes": valueBytes,
		})
	})
}

func w3R51ProductCloneDecode(key, value []byte, n *graph.Node, finalized bool) (w3R51ProductCloneRow, error) {
	id, err := w3R51ProductCloneID(key)
	if err != nil {
		return w3R51ProductCloneRow{}, err
	}
	if len(key)+len(value) > 16<<20 {
		return w3R51ProductCloneRow{}, ErrRebuildLinkInputSize
	}
	body, count, err := readCloneShinglePayload(value, true)
	if err != nil {
		return w3R51ProductCloneRow{}, err
	}
	if n == nil || n.ID != id || n.FilePath == "" || n.RepoPrefix != "" ||
		(n.Kind != graph.KindFunction && n.Kind != graph.KindMethod) {
		return w3R51ProductCloneRow{}, fmt.Errorf("R51 clone sidecar %q: missing exact callable owner", id)
	}
	if finalized {
		_, tokens := n.Meta["clone_tokens"]
		_, shingles := n.Meta["clone_shingles"]
		if tokens || shingles {
			return w3R51ProductCloneRow{}, fmt.Errorf("R51 clone sidecar %q: raw clone metadata on finalized owner", id)
		}
	}
	var signature *string
	if raw, ok := n.Meta["clone_sig"]; ok {
		stamp, ok := raw.(string)
		if !ok {
			return w3R51ProductCloneRow{}, fmt.Errorf("R51 clone sidecar %q: non-string clone signature", id)
		}
		signature = &stamp
	}
	return w3R51ProductCloneRow{
		ID: id, Repo: n.RepoPrefix, File: n.FilePath, Kind: n.Kind, Count: count, Words: len(body) / 8,
		KeyHex: hex.EncodeToString(key), Bytes: value, Signature: signature,
	}, nil
}
