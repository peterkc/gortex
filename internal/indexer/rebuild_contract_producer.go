package indexer

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"go.uber.org/zap"
)

// withRebuildContractSources runs at the post-parse cut, before main. U6
// owns main and the native tail inside use; there are no stage offers here.
func (r rebuildContractReceiptReader) withRebuildContractSources(ctx context.Context, b *store_pebble.BuildStore,
	lease string, root rebuildGoManifest, spillAt int,
	use func(read func(func(contracts.Contract) error) error) error,
) (store_pebble.RebuildContractSourceStats, error) {
	return store_pebble.WithRebuildContractSources(ctx, lease, spillAt, func(add func(contracts.Contract) error) error {
		return w3ProductRun("captureLateContractSources", func() error {
			return r.visitLateContractSourcesAtParseCut(ctx, b.RebuildView(), root, add)
		})
	}, use)
}

// withRebuildContractProducer runs at the native post-main/pre-overlay cut.
// All payload and selection reads finish before use. The caller runs the
// remaining native tail and retains Relations, then calls seal once. A
// failed capture or seal invalidates the private build; no offer is made here.
// Preflight replays detached frozen batches only before the seal begins.
func (r rebuildContractReceiptReader) withRebuildContractProducer(ctx context.Context, b *store_pebble.BuildStore,
	source func(func(contracts.Contract) error) error, early rebuildEarlyContractIDs,
	use func(preflight iter.Seq2[store_pebble.RebuildContractBatch, error], seal func(string, store_pebble.RelationsBase) (store_pebble.StageTables, error)) error,
) error {
	if source == nil || early == nil || use == nil {
		return fmt.Errorf("%w: missing contract producer input", errRebuildContractIDs)
	}
	view := b.RebuildView()
	r.linkView = view
	deferred, err := r.deferredContractLanguages()
	if err != nil {
		return err
	}
	r.proofCache = &rebuildContractReceiptCache{}
	return b.WithRebuildContractRecords(ctx, func(records *store_pebble.RebuildContractRecords) error {
		if err := w3ProductRun("replayContractSources", func() error {
			return source(func(c contracts.Contract) error {
				return records.Add(store_pebble.RebuildContractRecord{Contract: c})
			})
		}); err != nil {
			return err
		}
		return records.WithContractSelection(func(s *store_pebble.RebuildContractSelection) error {
			return records.WithContractOutput(func(add func(store_pebble.RebuildContractBatch) error) (captureErr error) {
				stop := w3ProductStage("captureContractOutput")
				defer func() { captureErr = stop(captureErr) }()
				if err := r.idx.appendRebuildDIContracts(records); err != nil {
					return err
				}
				if err := r.bindRebuildProviderHandlers(ctx, view, records); err != nil {
					return err
				}
				if err := r.upgradeRebuildBareTypeRefs(ctx, view, records); err != nil {
					return err
				}
				if err := r.joinLateRouterPrefixes(ctx, records, func(file string) error {
					r.idx.logger.Debug("rebuild late router native map-order difference", zap.String("path", file))
					return nil
				}); err != nil {
					return err
				}
				r.noteLostCallShape = s.RememberShapeRefCoverage
				if err := r.resolveLateCallReturnTypes(ctx, view, records); err != nil {
					return err
				}
				if err := s.FreezeCompleteIDs(); err != nil {
					return err
				}
				if err := w3ProductContractIDs("late-complete-ids", s.CompleteIDs()); err != nil {
					return err
				}
				if err := compareRebuildContractIDs(ctx, orderedEarlyContractIDs(early), s.CompleteIDs()); err != nil {
					return fmt.Errorf("compare complete private contract IDs: %w", err)
				}
				if err := r.selectRebuildShapeRefs(ctx, view, records, s, add); err != nil {
					return err
				}
				if err := r.visitHeldOutContractOmissions(ctx, s.HasShapeRef, add); err != nil {
					return err
				}
				for batch, err := range r.shapeBatches(ctx, view, s.ShapeRefs()) {
					if err != nil {
						return err
					}
					if err := add(batch); err != nil {
						return err
					}
				}
				if err := inlineRebuildContractShapes(records, r.shapeLookup(ctx, view)); err != nil {
					return err
				}
				if err := r.captureRebuildContractRows(ctx, view, records, s, add); err != nil {
					return err
				}
				var missingEndpointEdges int
				matches, err := records.VisitMatchEdges(func(edge *graph.Edge, repo string) error {
					first, err := records.FirstOutputEdge(edge)
					if err != nil || !first {
						return err
					}
					present, err := records.RememberMatchEndpoints(edge, repo)
					if err != nil {
						return err
					}
					if !present {
						missingEndpointEdges++
						return nil
					}
					return add(store_pebble.RebuildContractBatch{Edges: []*graph.Edge{edge}})
				})
				if err != nil {
					return fmt.Errorf("%w: contract matches: %w", store_pebble.ErrContractsSeal, err)
				}
				r.idx.logger.Info("rebuild contract matches",
					zap.Int("exact_bucket_max", matches.ExactBucketMax), zap.Int("rpc_service_max", matches.RPCServiceMax),
					zap.Int("trpc_procedure_max", matches.TRPCProcedureMax), zap.Int("outside_service_consumers", matches.ServiceConsumers),
					zap.Int("outside_service_providers", matches.ServiceProviders),
					zap.Int("unresolved_missing_endpoint", missingEndpointEdges), zap.Int("unresolved_ambiguous", matches.AmbiguousConsumerRecords))
				// Neither direct Spring delta supplies inputs to the late registry
				// reducers. Classify at the same quiet cut, after D83 election.
				if err := r.captureRebuildSpringBeanCalls(ctx, b, records, add); err != nil {
					return err
				}
				err = r.visitSpringConfig(ctx, view, records, add)
				*r.proofCache = rebuildContractReceiptCache{}
				if err == nil && r.visitIsolationAffected != nil {
					err = r.visitIsolationAffected(add)
				}
				return err
			}, func(batches iter.Seq2[store_pebble.RebuildContractBatch, error], coverage store_pebble.ContractCoverage) error {
				if err := w3ProductContractIDs("late-selected-ids", s.SelectedIDs()); err != nil {
					return err
				}
				active, attempted := true, false
				var sealErr error
				preflight := func(yield func(store_pebble.RebuildContractBatch, error) bool) {
					if !active || attempted {
						yield(store_pebble.RebuildContractBatch{}, fmt.Errorf("%w: inactive or sealed contract preflight", errRebuildContractIDs))
						return
					}
					batches(yield)
				}
				err := use(preflight, func(dir string, base store_pebble.RelationsBase) (tables store_pebble.StageTables, err error) {
					if !active || attempted {
						return tables, fmt.Errorf("%w: inactive or repeated contract seal", errRebuildContractIDs)
					}
					attempted = true
					defer func() { sealErr = err }()
					if err := base.CheckDeferredLanguages(deferred); err != nil {
						return tables, err
					}
					return prepareRebuildContracts(ctx, b, dir, base, early, s.CompleteIDs(), s.SelectedIDs(), batches, coverage, r.extractorOf, r.checkedSpringConfigSizeSkip)
				})
				active = false
				if err == nil && !attempted {
					return fmt.Errorf("%w: contract output was not sealed", errRebuildContractIDs)
				}
				return errors.Join(err, sealErr)
			})
		})
	})
}

func (r rebuildContractReceiptReader) upgradeRebuildBareTypeRefs(ctx context.Context, view store_pebble.RebuildView, records *store_pebble.RebuildContractRecords) error {
	return records.UpgradeBareTypeRefs(func(c contracts.Contract, name string, preferredOnly bool) ([]string, error) {
		langs, err := r.heldTypeCoverage(ctx, view, c, name, func(id string) bool {
			return !preferredOnly || strings.HasPrefix(id, c.RepoPrefix+"/")
		}, true)
		if err != nil {
			return nil, err
		}
		return langs, r.markHeldLanguages(c.FilePath, c.Type, langs)
	})
}

func (r rebuildContractReceiptReader) captureRebuildContractRows(ctx context.Context, view store_pebble.RebuildView,
	records *store_pebble.RebuildContractRecords, selection *store_pebble.RebuildContractSelection,
	add func(store_pebble.RebuildContractBatch) error,
) error {
	var missingOwners int
	err := records.WithOrderedRepresentatives(func(read func(func(store_pebble.RebuildContractRecord) error) error) error {
		var previous string
		return read(func(item store_pebble.RebuildContractRecord) error {
			c := item.Contract
			owner, err := rebuildContractOwner(ctx, view, c)
			if err != nil {
				return err
			}
			if owner == "" {
				missingOwners++ // native counts all elected logical records before D83
			}
			winner := previous != c.ID
			previous = c.ID
			var batch store_pebble.RebuildContractBatch
			for _, e := range appendContractGraphEdges(nil, c, owner) {
				first, err := records.FirstOutputEdge(e)
				if err != nil {
					return err
				}
				if first {
					batch.Edges = append(batch.Edges, e)
				}
			}
			keep, err := r.selectRebuildContractRecord(ctx, view, item, owner)
			if err != nil {
				return err
			}
			if winner && keep {
				if err := selection.SelectID(c.ID); err != nil {
					return err
				}
				batch.Nodes = []*graph.Node{contractGraphNode(c, owner != "")}
			}
			if err := w3ProductContractFacts("record-election", map[string]any{"record":c, "meta_types":store_pebble.W3ProductMetaTypes(c.Meta), "owner":owner, "winner":winner, "keep":keep}); err != nil {
				return err
			}
			selected, err := selection.Selected(c.ID)
			if err != nil {
				return err
			}
			if !keep || !selected {
				// A later sibling must never replace an omitted canonical
				// winner or publish ownership of an absent target.
				return add(store_pebble.RebuildContractBatch{Omitted: []store_pebble.RebuildContractOmission{rebuildContractRecordOmission(c)}})
			}
			if err := records.AddMatchRecord(c); err != nil {
				return fmt.Errorf("%w: contract match record: %w", store_pebble.ErrContractsSeal, err)
			}
			batch.TagV7Fields(item.V7Fields)
			return add(batch)
		})
	})
	if err == nil {
		r.idx.warnMissingContractOwners(missingOwners)
	}
	return err
}

// Native snapshots referenced shapes before any inline writes. Elect the
// canonical registry rows first, then use every proved record (even a sibling
// of an omitted winner), plus independently raw-proved refs from omitted
// records. A ref no proved record supports gets type-file O.
func (r rebuildContractReceiptReader) selectRebuildShapeRefs(ctx context.Context, view store_pebble.RebuildView,
	records *store_pebble.RebuildContractRecords, selection *store_pebble.RebuildContractSelection,
	add func(store_pebble.RebuildContractBatch) error,
) error {
	if err := records.WithOrderedRepresentatives(func(read func(func(store_pebble.RebuildContractRecord) error) error) error {
		return read(func(item store_pebble.RebuildContractRecord) error {
			c := item.Contract
			owner, err := rebuildContractOwner(ctx, view, c)
			if err != nil {
				return err
			}
			keep, err := r.selectRebuildContractRecord(ctx, view, item, owner)
			if err != nil {
				return err
			}
			refs := rebuildShapeRefCoverage(item)
			if len(refs) == 0 {
				return nil
			}
			if !keep {
				raw, err := r.rawRebuildShapeRefs(ctx, c)
				if err != nil {
					return err
				}
				for id := range refs {
					if _, ok := raw[id]; !ok {
						delete(refs, id)
					}
				}
			}
			for _, id := range slices.Sorted(maps.Keys(refs)) {
				if err := selection.RememberShapeRef(id); err != nil {
					return err
				}
				if err := selection.RememberShapeRefCoverage(id, c.Type, refs[id]); err != nil {
					return err
				}
			}
			return nil
		})
	}); err != nil {
		return err
	}
	if err := selection.VisitConditionalShapeRefs(func(id string, kind contracts.ContractType, lang string) error {
		return r.markHeldSelectedShape(ctx, view, kind, id, []string{lang})
	}); err != nil {
		return err
	}
	isolated, err := view.RebuildLinksIsolated()
	if err != nil {
		return err
	}
	return records.VisitRepresentatives(func(item store_pebble.RebuildContractRecord) error {
		refs := rebuildShapeRefCoverage(item)
		for _, id := range slices.Sorted(maps.Keys(refs)) {
			o := rebuildContractRecordOmission(item.Contract)
			if isolated {
				file, language, err := heldShapeFile(view, id)
				if err != nil {
					return err
				}
				if file != "" {
					if r.markIsolationAffected != nil {
						if err := r.markIsolationAffected(item.FilePath, item.Type, language); err != nil {
							return err
						}
					}
					if err := add(store_pebble.RebuildContractBatch{Omitted: []store_pebble.RebuildContractOmission{rebuildShapeOmission(o, item.RepoPrefix, file, id)}}); err != nil {
						return err
					}
					continue
				}
			}
			selected, err := selection.HasShapeRef(id)
			if err != nil {
				return err
			}
			if selected {
				continue
			}
			n, err := view.Node(ctx, id)
			if err != nil {
				return err
			}
			if n == nil || !rebuildShapeCandidate(n.FilePath, n.Kind, n.StartLine) {
				continue // absent from both this cut and the held shape candidates
			}
			if err := add(store_pebble.RebuildContractBatch{Omitted: []store_pebble.RebuildContractOmission{rebuildShapeOmission(o, n.RepoPrefix, n.FilePath, id)}}); err != nil {
				return err
			}
		}
		return nil
	})
}
