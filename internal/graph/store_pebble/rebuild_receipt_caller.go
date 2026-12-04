package store_pebble

import (
	"context"
	"iter"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/pathkey"
)

// recordReceiptCallers saves the workspace and file of each caller whose key
// a planned move marked because the caller is only in the receipts. Like the
// native node upsert, the last admitted row wins. This is the receipt scan of
// Store Factory's prepareReceiptCallerProof.
func (p *rebuildCallMoves) recordReceiptCallers(ctx context.Context, receipts iter.Seq2[ParseFacts, error], key func(string) []byte) error {
	for facts, err := range receipts {
		if err != nil {
			return err
		}
		if facts.EffectiveLanguage == "" {
			continue
		}
		file := pathkey.Normalize(facts.File.FilePath)
		for _, n := range facts.Nodes {
			if err := ctx.Err(); err != nil {
				return err
			}
			if n == nil || n.FilePath != file {
				continue
			}
			wanted, err := p.present(key(n.ID))
			if err != nil {
				return err
			}
			if wanted {
				if err := p.put(key(n.ID), keyStrings(nil, n.WorkspaceID, file)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// receiptCaller reads a caller saved by recordReceiptCallers. It returns nil
// when the receipts did not contain the caller.
func (p *rebuildCallMoves) receiptCaller(key []byte) (*graph.Node, error) {
	val, err := p.get(key)
	if err != nil || len(val) == 0 {
		return nil, err
	}
	workspace, tail, err := readKeyString(val)
	if err != nil {
		return nil, err
	}
	file, _, err := readKeyString(tail)
	if err != nil {
		return nil, err
	}
	return &graph.Node{WorkspaceID: workspace, FilePath: file}, nil
}
