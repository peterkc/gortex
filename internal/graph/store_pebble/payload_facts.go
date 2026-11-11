package store_pebble

import (
	"context"
	"fmt"
	"maps"
	"slices"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

var (
	_ graph.RefFactsWriter                = (*store)(nil)
	_ graph.RefFactsReader                = (*store)(nil)
	_ graph.ConstantValueWriter           = (*store)(nil)
	_ graph.ConstantValueRepoReplacer     = (*store)(nil)
	_ graph.ConstantValueReader           = (*store)(nil)
	_ graph.ConstantValueContextReader    = (*store)(nil)
	_ graph.ConstantValueProjectionReader = (*store)(nil)
	_ graph.CloneCorpusWriter             = (*store)(nil)
	_ graph.CloneCorpusSignatureWriter    = (*store)(nil)
	_ graph.CloneCorpusRepoReplacer       = (*store)(nil)
	_ graph.CloneCorpusPager              = (*store)(nil)
	_ graph.CloneCorpusInitialization     = (*store)(nil)
)

func refKey(repo string, f graph.RefFact) []byte {
	return sidecarKey(refFactNS, repo, f.FromID, f.ToID, f.Kind, fmt.Sprintf("%016x", uint64(int64(f.Line))^(uint64(1)<<63)))
}
func refIndexKey(namespace byte, f graph.RefFact, primary []byte) []byte {
	value := f.FilePath
	if namespace == refTargetNS {
		value = f.ToID
	}
	return sidecarKey(namespace, f.RepoPrefix, value, string(primary))
}
func removeRefFact(w *baseWrite, primary []byte, f graph.RefFact) error {
	for _, key := range [][]byte{primary, refIndexKey(refFileNS, f, primary), refIndexKey(refTargetNS, f, primary)} {
		if err := w.b.Delete(key, nil); err != nil {
			return err
		}
	}
	return nil
}
func (s *store) BulkSetRefFacts(repo string, facts []graph.RefFact) error {
	return s.write(func(w *baseWrite) error {
		for _, f := range facts {
			f.RepoPrefix = repo
			primary := refKey(repo, f)
			old, found, err := sidecarValue[graph.RefFact](w.baseRows, primary)
			if err != nil {
				return err
			}
			if found {
				if err := removeRefFact(w, primary, old); err != nil {
					return err
				}
			}
			if err := putSidecar(w, primary, f); err != nil {
				return err
			}
			for _, namespace := range []byte{refFileNS, refTargetNS} {
				if err := putSidecar(w, refIndexKey(namespace, f, primary), primary); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
func (s *store) DeleteRefFactsByFiles(repo string, files []string) error {
	return s.write(func(w *baseWrite) error {
		for _, file := range files {
			err := scanSidecars(w.baseRows, sidecarKey(refFileNS, repo, file), func(_ []string, primary []byte) (bool, error) {
				f, found, err := sidecarValue[graph.RefFact](w.baseRows, primary)
				if err != nil {
					return false, err
				}
				if !found {
					return false, invalid("missing referenced ref fact")
				}
				err = removeRefFact(w, primary, f)
				return err == nil, err
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
}
func readRefIndex(r baseRows, namespace byte, repo string, values []string) ([]graph.RefFact, error) {
	keys := map[string]bool{}
	for _, value := range values {
		if err := scanSidecars(r, sidecarKey(namespace, repo, value), func(_ []string, primary []byte) (bool, error) {
			keys[string(primary)] = true
			return true, nil
		}); err != nil {
			return nil, err
		}
	}
	ordered := make([]string, 0, len(keys))
	for key := range keys {
		ordered = append(ordered, key)
	}
	slices.Sort(ordered)
	out := make([]graph.RefFact, 0, len(ordered))
	for _, key := range ordered {
		f, found, err := sidecarValue[graph.RefFact](r, []byte(key))
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, invalid("missing referenced ref fact")
		}
		out = append(out, f)
	}
	return out, nil
}
func (s *store) LoadRefFactsByFiles(repo string, files []string) ([]graph.RefFact, error) {
	out := []graph.RefFact{}
	err := s.readContext(context.Background(), func(r baseRows) (err error) {
		if len(files) > 0 {
			out, err = readRefIndex(r, refFileNS, repo, files)
			return err
		}
		return scanSidecars(r, sidecarKey(refFactNS, repo), func(_ []string, row graph.RefFact) (bool, error) {
			out = append(out, row)
			return true, nil
		})
	})
	return out, err
}
func (s *store) LoadRefFactsByTargets(repo string, ids []string) (map[string][]graph.RefFact, error) {
	out := map[string][]graph.RefFact{}
	err := s.readContext(context.Background(), func(r baseRows) error {
		rows, err := readRefIndex(r, refTargetNS, repo, ids)
		if err != nil {
			return err
		}
		for _, f := range rows {
			out[f.FilePath] = append(out[f.FilePath], f)
		}
		return nil
	})
	return out, err
}
func putConstant(w *baseWrite, repo string, row graph.ConstantValueRow) error {
	key := sidecarKey(constantNS, row.NodeID)
	old, found, err := sidecarValue[graph.ScopedConstantValueRow](w.baseRows, key)
	if err != nil {
		return err
	}
	if found {
		if err = w.b.Delete(sidecarKey(constantFileNS, old.RepoPrefix, old.FilePath, row.NodeID), nil); err != nil {
			return err
		}
	}
	if err := putSidecar(w, key, graph.ScopedConstantValueRow{ConstantValueRow: row, RepoPrefix: repo}); err != nil {
		return err
	}
	return putSidecar(w, sidecarKey(constantFileNS, repo, row.FilePath, row.NodeID), row.NodeID)
}
func deleteConstantPrefixes(w *baseWrite, prefixes [][]byte) error {
	for _, prefix := range prefixes {
		if err := scanSidecars(w.baseRows, prefix, func(parts []string, id string) (bool, error) {
			if len(parts) != 3 {
				return false, invalid("invalid constant reference")
			}
			if err := w.b.Delete(sidecarKey(constantNS, id), nil); err != nil {
				return false, err
			}
			err := w.b.Delete(sidecarKey(constantFileNS, parts...), nil)
			return err == nil, err
		}); err != nil {
			return err
		}
	}
	return nil
}
func (s *store) BulkSetConstantValues(repo string, rows []graph.ConstantValueRow) error {
	return s.write(func(w *baseWrite) error {
		for _, row := range rows {
			if err := putConstant(w, repo, row); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *store) ReplaceConstantValues(repo string, rows []graph.ConstantValueRow) error {
	return s.write(func(w *baseWrite) error {
		if err := deleteConstantPrefixes(w, [][]byte{sidecarKey(constantFileNS, repo)}); err != nil {
			return err
		}
		for _, row := range rows {
			if err := putConstant(w, repo, row); err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *store) DeleteConstantValuesByFiles(repo string, files []string) error {
	prefixes := make([][]byte, 0, len(files))
	for _, file := range files {
		prefixes = append(prefixes, sidecarKey(constantFileNS, repo, file))
	}
	return s.write(func(w *baseWrite) error { return deleteConstantPrefixes(w, prefixes) })
}
func (s *store) ConstantValuesByNodeIDs(ids []string) (map[string]string, error) {
	return s.ConstantValuesByNodeIDsContext(context.Background(), ids)
}
func (s *store) ConstantValuesByNodeIDsContext(ctx context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	err := s.readContext(ctx, func(r baseRows) error {
		for _, id := range ids {
			row, found, err := sidecarValue[graph.ScopedConstantValueRow](r, sidecarKey(constantNS, id))
			if err != nil {
				return err
			}
			if found {
				out[id] = row.Value
			}
		}
		return nil
	})
	return out, err
}
func (s *store) ReadConstantValueProjectionContext(ctx context.Context, ids []string, files []graph.ConstantFileKey) (graph.ConstantValueProjection, error) {
	out := graph.ConstantValueProjection{Rows: map[string]graph.ScopedConstantValueRow{}, Nodes: map[string]string{}, Files: map[graph.ConstantFileKey]graph.FileMetaRow{}}
	err := s.readContext(ctx, func(r baseRows) error {
		keys := slices.Clone(files)
		for _, id := range ids {
			local, err := r.local(logicalKey(id))
			if err != nil {
				return err
			}
			if local != 0 && local&terminalBit == 0 {
				n, err := r.node(local)
				if err != nil {
					return err
				}
				if n != nil {
					out.Nodes[id] = n.FilePath
				}
			}
			row, found, err := sidecarValue[graph.ScopedConstantValueRow](r, sidecarKey(constantNS, id))
			if err != nil {
				return err
			}
			if found {
				out.Rows[id] = row
				keys = append(keys, graph.ConstantFileKey{RepoPrefix: row.RepoPrefix, FilePath: row.FilePath})
			}
		}
		for _, key := range keys {
			row, found, err := sidecarValue[graph.FileMetaRow](r, sidecarKey(fileMetaNS, key.RepoPrefix, key.FilePath))
			if err != nil {
				return err
			}
			if found {
				out.Files[key] = row
			}
		}
		return nil
	})
	return out, err
}
func (s *store) BulkSetCloneCorpus(repo string, rows []graph.CloneCorpusRow) error {
	return s.write(func(w *baseWrite) error {
		for _, row := range rows {
			row.RepoPrefix = repo
			if err := putCloneCorpus(w, row); err != nil {
				return err
			}
		}
		if len(rows) == 0 {
			return nil
		}
		return putSidecar(w, sidecarKey(cloneInitializedNS, repo), true)
	})
}
func (s *store) BulkSetCloneSignatures(repo string, updates []graph.CloneCorpusSignatureUpdate) error {
	return s.write(func(w *baseWrite) error {
		for _, update := range updates {
			key := sidecarKey(cloneNS, repo, update.NodeID)
			row, found, err := sidecarValue[graph.CloneCorpusRow](w.baseRows, key)
			if err != nil {
				return err
			}
			if !found {
				continue
			}
			row.Signature, row.Finalized = update.Signature, true
			if err := putSidecar(w, key, row); err != nil {
				return err
			}
		}
		if len(updates) == 0 {
			return nil
		}
		return putSidecar(w, sidecarKey(cloneInitializedNS, repo), true)
	})
}
func (s *store) ReplaceCloneCorpus(repo string, rows []graph.CloneCorpusRow) error {
	return s.write(func(w *baseWrite) error {
		if err := deleteCloneCorpus(w, repo); err != nil {
			return err
		}
		if err := clearCloneSignatures(w, repo); err != nil {
			return err
		}
		for _, row := range rows {
			row.RepoPrefix = repo
			if err := putCloneCorpus(w, row); err != nil {
				return err
			}
		}
		return putSidecar(w, sidecarKey(cloneInitializedNS, repo), true)
	})
}
func (s *store) ResetCloneCorpus(repo string) error {
	return s.write(func(w *baseWrite) error {
		if err := deleteCloneCorpus(w, repo); err != nil {
			return err
		}
		if err := clearCloneSignatures(w, repo); err != nil {
			return err
		}
		return w.b.Delete(sidecarKey(cloneInitializedNS, repo), nil)
	})
}
func (s *store) CloneCorpusInitialized(repo string) (initialized bool, err error) {
	err = s.readContext(context.Background(), func(r baseRows) error {
		initialized, _, err = sidecarValue[bool](r, sidecarKey(cloneInitializedNS, repo))
		return err
	})
	return
}
func (s *store) MarkCloneCorpusInitialized(repo string) error {
	return s.write(func(w *baseWrite) error { return putSidecar(w, sidecarKey(cloneInitializedNS, repo), true) })
}
func (s *store) CloneCorpusPage(repo, after string, limit int) ([]graph.CloneCorpusRow, error) {
	if limit <= 0 {
		return nil, storage.ErrCatalogInvalidValue
	}
	out := []graph.CloneCorpusRow{}
	err := s.readContext(context.Background(), func(r baseRows) error {
		return scanSidecarsRange(r, append(sidecarKey(cloneNS, repo, after), 0), prefixEnd(sidecarKey(cloneNS, repo)), func(_ []string, row graph.CloneCorpusRow) (bool, error) {
			out = append(out, row)
			return len(out) < limit, nil
		})
	})
	return out, err
}

func captureCloneNode(w *baseWrite, node *graph.Node) (*graph.Node, error) {
	if node.Kind != graph.KindFunction && node.Kind != graph.KindMethod {
		return node, nil
	}
	shingles, found := node.Meta["clone_shingles"].([]uint64)
	if !found {
		return node, nil
	}
	row := graph.CloneCorpusRow{NodeID: node.ID, RepoPrefix: node.RepoPrefix, Shingles: shingles}
	switch count := node.Meta["clone_tokens"].(type) {
	case int:
		row.TokenCount = count
	case int64:
		row.TokenCount = int(count)
	case float64:
		row.TokenCount = int(count)
	}
	if signature, found := node.Meta["clone_sig"].(string); found {
		row.Signature, row.Finalized = signature, true
	}
	if err := putCloneCorpus(w, row); err != nil {
		return nil, err
	}
	if err := putSidecar(w, sidecarKey(cloneInitializedNS, node.RepoPrefix), true); err != nil {
		return nil, err
	}
	copy := *node
	copy.Meta = maps.Clone(node.Meta)
	delete(copy.Meta, "clone_shingles")
	delete(copy.Meta, "clone_tokens")
	return &copy, nil
}
func clearCloneSignatures(w *baseWrite, repo string) error {
	local, err := w.dictID(repo)
	if err != nil || local == 0 {
		return err
	}
	return w.scan(numberKey('R', local), func(_, raw []byte) (bool, error) {
		id, err := parseLocal(raw)
		if err != nil {
			return false, err
		}
		n, err := w.node(id)
		if err != nil {
			return false, err
		}
		if n == nil {
			return false, invalid("missing clone corpus node")
		}
		if _, found := n.Meta["clone_sig"]; !found {
			return true, nil
		}
		delete(n.Meta, "clone_sig")
		payload, err := encodeNode(n, w.intern)
		if err != nil {
			return false, err
		}
		err = w.b.Set(numberKey('N', id), payload, nil)
		return err == nil, err
	})
}

func deleteCloneCorpus(w *baseWrite, repo string) error {
	if err := scanSidecars(w.baseRows, sidecarKey(cloneNS, repo), func(_ []string, row graph.CloneCorpusRow) (bool, error) {
		err := w.b.Delete(sidecarKey(cloneOwnerNS, row.NodeID), nil)
		return err == nil, err
	}); err != nil {
		return err
	}
	return deleteSidecarPrefix(w, sidecarKey(cloneNS, repo))
}

func putCloneCorpus(w *baseWrite, row graph.CloneCorpusRow) error {
	oldRepo, foundOwner, err := sidecarValue[string](w.baseRows, sidecarKey(cloneOwnerNS, row.NodeID))
	if err != nil {
		return err
	}
	if foundOwner && oldRepo != row.RepoPrefix {
		if err := w.b.Delete(sidecarKey(cloneNS, oldRepo, row.NodeID), nil); err != nil {
			return err
		}
	}
	key := sidecarKey(cloneNS, row.RepoPrefix, row.NodeID)
	previous, found, err := sidecarValue[graph.CloneCorpusRow](w.baseRows, key)
	if err != nil {
		return err
	}
	if found && !row.Finalized && previous.RepoPrefix == row.RepoPrefix && previous.TokenCount == row.TokenCount && slices.Equal(previous.Shingles, row.Shingles) {
		row.Signature, row.Finalized = previous.Signature, previous.Finalized
	}
	if err := putSidecar(w, key, row); err != nil {
		return err
	}
	return putSidecar(w, sidecarKey(cloneOwnerNS, row.NodeID), row.RepoPrefix)
}
