package store_pebble

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func (s *store) CopyGenerationPayloadWhole(ctx context.Context, from, to int64) (storage.GenerationCopyCounts, error) {
	if from <= 0 {
		return storage.GenerationCopyCounts{}, storage.ErrCatalogInvalidValue
	}
	return s.copyGenerationPayload(ctx, from, to, "", false)
}
func (s *store) CopyPayloadGenerationCooperatively(ctx context.Context, from, to int64, repo string) (storage.GenerationCopyCounts, error) {
	if repo == "" {
		return storage.GenerationCopyCounts{}, storage.ErrCatalogInvalidValue
	}
	return s.copyGenerationPayload(ctx, from, to, repo, true)
}

// One owner gate and one indexed batch preserve the complete source snapshot
// and all-or-none destination. Neither copy replaces or retires old payload.
func (s *store) copyGenerationPayload(ctx context.Context, from, to int64, repo string, cooperative bool) (storage.GenerationCopyCounts, error) {
	var counts storage.GenerationCopyCounts
	if err := contextError(ctx, "copy generation", versionRef{}); err != nil {
		return counts, err
	}
	if s.IsNilGenerationHandle() || s.catalog == nil || from < 0 || to <= 0 || from == to {
		return counts, storage.ErrCatalogInvalidValue
	}
	source, err := s.generationStore(from)
	if err != nil {
		return counts, err
	}
	if source == nil {
		return counts, storage.ErrCatalogNotFound
	}
	destination, err := s.generationStore(to)
	if err != nil {
		return counts, err
	}
	if destination == nil {
		return counts, storage.ErrPayloadGenerationSealed
	}
	s.identity.writeMu.Lock()
	defer s.identity.writeMu.Unlock()
	check := func() error {
		if err := ctx.Err(); err != nil {
			return &rejectedWrite{err}
		}
		if cooperative && s.identity.writeMu.waiters.Load() > 0 {
			return &rejectedWrite{storage.ErrGenerationCopyYielded}
		}
		return nil
	}
	// Once Commit succeeds, later cancellation cannot turn the result into a
	// reported rollback. Checks below still use the original context until Commit.
	err = source.readContext(context.WithoutCancel(ctx), func(r baseRows) error {
		return destination.writeLocked(func(w *baseWrite) (err error) {
			destinationFailure := false
			defer func() {
				var rejected *rejectedWrite
				if err != nil && !destinationFailure && !errors.As(err, &rejected) {
					err = &rejectedWrite{err}
				}
			}()
			w.beforeCommit = check
			if err := check(); err != nil {
				return err
			}
			nodes, err := w.local([]byte{'g', 'n'})
			if err != nil {
				destinationFailure = true
				return err
			}
			edges, err := w.local([]byte{'g', 'e'})
			if err != nil {
				destinationFailure = true
				return err
			}
			if nodes != 0 || edges != 0 {
				return &rejectedWrite{storage.ErrGenerationBulkLoadPopulated}
			}
			var copyErr error
			prefix := []byte{'N'}
			if repo != "" {
				id, err := r.dictID(repo)
				if err != nil {
					return err
				}
				if id == 0 {
					prefix = nil
				} else {
					prefix = numberKey('R', id)
				}
			}
			if prefix != nil {
				err = r.visitNodes(prefix, func(n *graph.Node) bool {
					if copyErr = check(); copyErr != nil {
						return false
					}
					copyErr = w.putNode(n)
					destinationFailure = copyErr != nil
					if copyErr == nil {
						counts.Nodes++
						counts.Rows++
					}
					return copyErr == nil
				})
				if err != nil {
					return err
				}
				if copyErr != nil {
					return copyErr
				}
			}
			edgePrefix := []byte{'E'}
			if repo != "" {
				id, err := r.dictID(repo)
				if err != nil {
					return err
				}
				edgePrefix = numberKey('r', id)
			}
			err = r.visitEdgeLocals(edgePrefix, func(eid uint64) (bool, error) {
				if err := check(); err != nil {
					return false, err
				}
				e, err := r.edge(eid)
				if err != nil {
					return false, err
				}
				if repo != "" {
					local, err := r.local(logicalKey(e.From))
					if err != nil {
						return false, err
					}
					n, err := r.node(local)
					if err != nil {
						return false, err
					}
					if n == nil || n.RepoPrefix != repo {
						return true, nil
					}
				}
				if err := w.addEdge(e); err != nil {
					destinationFailure = true
					return false, err
				}
				target, err := w.lookupEdge(e)
				if err != nil {
					destinationFailure = true
					return false, err
				}
				owners, err := r.owners(eid)
				if err != nil {
					return false, err
				}
				for _, owner := range owners {
					name, err := r.text(owner)
					if err != nil {
						return false, err
					}
					local, err := w.intern(name)
					if err != nil {
						destinationFailure = true
						return false, err
					}
					if err := w.b.Set(numberKey('W', target, local), localBytes(local), nil); err != nil {
						destinationFailure = true
						return false, err
					}
				}
				counts.Edges++
				counts.Rows++
				return true, nil
			})
			if err != nil {
				return err
			}
			err = r.scan([]byte{sidecarPrefix}, func(key, raw []byte) (bool, error) {
				if err := check(); err != nil {
					return false, err
				}
				if len(key) < 2 {
					return false, invalid("invalid generation-copy key")
				}
				if key[1] == producerNS {
					parts, err := sidecarParts(key)
					if err != nil {
						return false, err
					}
					if len(parts) != 1 {
						return false, invalid("invalid producer key")
					}
					raw, err = effectiveProducerRaw(source.producerRecords(), from, parts[0], raw)
					if err != nil {
						return false, err
					}
				}
				include, count, err := copySidecarScope(key, raw, repo)
				if err != nil {
					return false, err
				}
				if !include {
					return true, nil
				}
				existing, err := w.get(key)
				if err != nil {
					destinationFailure = true
					return false, err
				}
				// putNode may have reconstructed an identical clone sidecar. Any other
				// pre-existing metadata collision refuses rather than filling a partial build.
				if existing != nil && key[1] != cloneNS && key[1] != cloneOwnerNS && key[1] != cloneInitializedNS {
					return false, &rejectedWrite{storage.ErrGenerationBulkLoadPopulated}
				}
				if err := w.b.Set(key, raw, nil); err != nil {
					destinationFailure = true
					return false, err
				}
				if count {
					counts.Rows++
				}
				return true, nil
			})
			if err != nil {
				return err
			}
			w.receipt.incomplete("generation copy")
			return check()
		})
	})
	if err != nil {
		return storage.GenerationCopyCounts{}, err
	}
	return counts, nil
}

// Index rows travel with their owning records but are not logical payload rows
// in GenerationCopyCounts. The cases cover the sealed namespace inventory.
func copySidecarScope(key, raw []byte, repo string) (include, count bool, err error) {
	parts, err := sidecarParts(key)
	if err != nil {
		return false, false, err
	}
	if len(parts) == 0 && key[1] != manifestMetaNS || key[1] == contractReceiptKeyNS && len(parts) < 3 {
		return false, false, invalid("invalid generation-copy key")
	}
	count = true
	owner := ""
	scoped := true
	switch key[1] {
	case producerNS, manifestMetaNS, manifestEntryNS, derivationNS:
		scoped = false
	case refFileNS, refTargetNS, constantFileNS, contractWorkScopeNS:
		count = false
		owner = parts[0]
	case contractReceiptOwnerNS:
		owner = parts[0]
	case contractReceiptStampNS:
		count = false
		owner = parts[0]
	case contractReceiptKeyNS:
		count = false
		owner = parts[2]
	case bindingFileNS:
		count = false
		var row graph.SemanticBindingSite
		err = json.Unmarshal(raw, &row)
		owner = row.RepoPrefix
	case cloneOwnerNS:
		count = false
		err = json.Unmarshal(raw, &owner)
	case churnRepoNS, coverageRepoNS, releaseRepoNS, blameRepoNS:
		count = false
		if len(parts) == 1 {
			err = json.Unmarshal(raw, &owner)
		} else {
			owner = parts[0]
		}
	case constantNS:
		var row graph.ScopedConstantValueRow
		err = json.Unmarshal(raw, &row)
		owner = row.RepoPrefix
	case churnNS:
		var row graph.ChurnEnrichment
		err = json.Unmarshal(raw, &row)
		owner = row.RepoPrefix
	case coverageNS:
		var row graph.CoverageEnrichment
		err = json.Unmarshal(raw, &row)
		owner = row.RepoPrefix
	case releaseNS:
		var row graph.ReleaseEnrichment
		err = json.Unmarshal(raw, &row)
		owner = row.RepoPrefix
	case blameNS:
		var row graph.BlameEnrichment
		err = json.Unmarshal(raw, &row)
		owner = row.RepoPrefix
	case contractWorkNS:
		var row graph.ContractWork
		err = json.Unmarshal(raw, &row)
		owner = row.RepoPrefix
	case fileMetaNS, fileMtimeNS, fileFailureNS, refFactNS, cloneNS, cloneInitializedNS, repoStateNS, enrichmentStateNS, contractInputNS, contractStateNS, contractReceiptNS, contractBaselineNS, bindingNS:
		owner = parts[0]
	default:
		return false, false, errors.New("unknown generation-copy namespace")
	}
	return err == nil && (repo == "" || !scoped || owner == repo), count, err
}
