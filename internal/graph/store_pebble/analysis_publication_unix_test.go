//go:build darwin || linux

package store_pebble

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestAnalysisNonGraphWritesAndIdenticalGraphRowsKeepActive(t *testing.T) {
	for _, kind := range []string{"metadata", "baseline", "input", "producer", "binding", "node-rewrite", "edge-rewrite", "batch-duplicates", "batch-cancelled", "rollback"} {
		t.Run(kind, func(t *testing.T) {
			c := newCatalog(t)
			s := scopedAnalysis(c.primary)
			a := node("a", "A", "a.go", "R", "go", graph.KindFunction)
			b := node("b", "B", "b.go", "R", "go", graph.KindFunction)
			e := edge("a", "b")
			s.AddBatch([]*graph.Node{a, b}, []*graph.Edge{e})
			id := emptyAnalysis(t, s, true)
			revision := s.AnalysisMutationRevision()
			payload := s.PayloadInputRevision()
			activeBefore, err := (baseRows{c.primary.db}).get(analysisKey(s.ViewGeneration(), 0, 'A'))
			checkContract(t, err)
			if len(activeBefore) == 0 {
				t.Fatal("fixture has no active analysis pointer")
			}
			switch kind {
			case "metadata":
				checkContract(t, s.SetFileMetas("R", []graph.FileMetaRow{{FilePath: "a.go", ContentHash: "changed"}}))
			case "baseline":
				checkContract(t, s.SetContractBoundaryReceiptBaselineContext(context.Background(), graph.ContractBoundaryReceiptBaseline{RepoPrefix: "R", Version: "v", Fingerprint: "f"}))
			case "input":
				contractPrimary(t, c, "R", "actor", "new")
			case "producer":
				checkContract(t, s.SetProducerState(storage.ProducerCompleteness{Producer: "example", State: storage.ProducerStateComplete}))
			case "binding":
				checkContract(t, s.ReplaceSemanticBindingTypes("R", []graph.SemanticBindingType{{Site: graph.SemanticBindingSite{FilePath: "a.go", Line: 1, Name: "x"}, TypeName: "int"}}))
			case "node-rewrite":
				s.AddNode(a)
			case "edge-rewrite":
				s.PersistEdgeAttributes(e)
			case "batch-duplicates":
				s.AddBatch([]*graph.Node{a, a}, []*graph.Edge{e, e})
			case "batch-cancelled", "rollback":
				changed := *a
				changed.Name = "changed"
				err := s.write(func(w *baseWrite) error {
					if err := w.putNode(&changed); err != nil {
						return err
					}
					if kind == "rollback" {
						staged, err := w.nodeByID(a.ID)
						if err != nil {
							return err
						}
						if staged == nil || staged.Name != "changed" {
							t.Fatal("rollback did not stage a graph change")
						}
						return &rejectedWrite{storage.ErrCatalogStaleGuard}
					}
					return w.putNode(a)
				})
				if kind == "rollback" {
					if !errors.Is(err, storage.ErrCatalogStaleGuard) {
						t.Fatal(err)
					}
				} else {
					checkContract(t, err)
				}
				if got := s.GetNode("a"); got == nil || got.Name != "A" {
					t.Fatal("cancelled write changed node", got)
				}
			}
			if kind == "rollback" {
				activeAfter, err := (baseRows{c.primary.db}).get(analysisKey(s.ViewGeneration(), 0, 'A'))
				checkContract(t, err)
				if !bytes.Equal(activeBefore, activeAfter) {
					t.Fatal("rollback invalidated the physical active analysis pointer")
				}
			}
			if s.AnalysisMutationRevision() != revision {
				t.Fatal("non-graph change moved analysis revision")
			}
			h, found, err := s.LoadActiveAnalysisHeader(7)
			checkContract(t, err)
			if !found || h.GenerationID != id {
				t.Fatal("non-graph change dropped active analysis", h, found)
			}
			if kind != "edge-rewrite" && kind != "rollback" && s.PayloadInputRevision() == payload {
				t.Fatal("payload witness did not observe native rewrite")
			}
		})
	}
}
func TestAnalysisBatchDoesNotHoldPrimaryReadMutex(t *testing.T) {
	c := newCatalog(t)
	s := scopedAnalysis(c.primary)
	c.primary.AddNode(node("a", "A", "a.go", "R", "go", graph.KindFunction))
	read := make(chan string, 1)
	s.identity.writeMu.Lock()
	err := s.analysisBatch(context.Background(), func(w *baseWrite) error {
		go func() { read <- c.primary.GetNode("a").Name }()
		select {
		case name := <-read:
			if name != "A" {
				t.Error(name)
			}
			return analysisPut(w, analysisKey(0, 1, 'a'), []byte{1})
		case <-time.After(time.Second):
			return errors.New("primary read blocked behind analysis mutex")
		}
	})
	s.identity.writeMu.Unlock()
	checkContract(t, err)
}
func TestBasePublicationCanonicalizesRecordBeforeAttachmentAdvance(t *testing.T) {
	ctx := context.Background()
	c := newCatalog(t)
	req := requestFor(c, "json-record", "one")
	req.Expected.Records["record"] = recordGuard{}
	b := startBuild(t, c, req, "First")
	changes := changesFor(b.Version)
	changes.Records["record"] = catalogRecord{Revision: 1, Fingerprint: "fingerprint", Value: json.RawMessage("{ \"x\" : \"<tag>\" }")}
	sealed := sealBuild(t, c, b)
	prepared, err := c.Prepare(ctx, sealed, changes)
	checkContract(t, err)
	checkContract(t, prepared.Publish(ctx, 1))
	if string(c.manifest.Records["record"].Value) != `{"x":"\u003ctag\u003e"}` {
		t.Fatal("record was not canonicalized", string(c.manifest.Records["record"].Value))
	}
	source, state, work := contractCore(t, c, "S", "actor", "input")
	_, base := baseReplacementForAttachment(t, c, state)
	target := contractTarget(t, c, source, state, []graph.ContractWork{work}, "canonical-record-attachment")
	_, err = c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 2)
	checkContract(t, err)
	checkContract(t, base.Publish(ctx, 3))
}
func TestBasePublicationRejectsMalformedAttachmentOperation(t *testing.T) {
	for _, kind := range []string{"operation-key", "operation-name", "input-digest", "publication-digest", "epoch-low", "epoch-high", "versions", "extra-operation"} {
		t.Run(kind, func(t *testing.T) {
			c := newCatalog(t)
			ctx := context.Background()
			source, state, work := contractCore(t, c, "R", "actor", "old")
			_, base := baseReplacementForAttachment(t, c, state)
			target := contractTarget(t, c, source, state, []graph.ContractWork{work}, "shape-attachment")
			_, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 1)
			checkContract(t, err)
			for key, row := range c.manifest.Operations {
				if !strings.HasPrefix(key, "contract-attachments-") {
					continue
				}
				switch kind {
				case "operation-key":
					delete(c.manifest.Operations, key)
					key = "unrelated-operation"
				case "operation-name":
					row.Operation = "wrong"
				case "input-digest":
					row.InputDigest = "not-a-digest"
				case "publication-digest":
					row.PublicationDigest = digest([]byte("different"))
				case "epoch-low":
					row.Epoch = 0
				case "epoch-high":
					row.Epoch = c.manifest.Epoch + 1
				case "versions":
					row.Versions = map[string]versionRef{}
				case "extra-operation":
					extra := row
					extra.InputDigest = digest([]byte("extra"))
					extra.PublicationDigest = extra.InputDigest
					extra.Operation = "contract-attachments-" + extra.InputDigest
					c.manifest.Operations[extra.Operation] = extra
				}
				c.manifest.Operations[key] = row
				break
			}
			before := catalogState(t, c)
			if err := base.Publish(ctx, 2); !errors.Is(err, storage.ErrCatalogStaleGuard) || before != catalogState(t, c) {
				t.Fatal(kind, err)
			}
		})
	}
}
func TestBasePublicationRejectsNonNativeAttachmentLocator(t *testing.T) {
	for _, kind := range []string{"missing-native", "different-seal"} {
		t.Run(kind, func(t *testing.T) {
			c := newCatalog(t)
			ctx := context.Background()
			source, state, work := contractCore(t, c, "R", "actor", "old")
			_, base := baseReplacementForAttachment(t, c, state)
			target := contractTarget(t, c, source, state, []graph.ContractWork{work}, "native-attachment")
			_, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 1)
			checkContract(t, err)
			id := target.Attachment.PayloadGeneration
			if kind == "missing-native" {
				delete(c.generations, id)
			} else {
				ref := c.manifest.SealedGenerations[id]
				ref.Seal = digest([]byte("changed"))
				c.manifest.SealedGenerations[id] = ref
			}
			before := catalogState(t, c)
			if err := base.Publish(ctx, 2); !errors.Is(err, storage.ErrCatalogStaleGuard) || catalogState(t, c) != before {
				t.Fatal(kind, err)
			}
		})
	}
}
func TestBasePublicationRejectsExpectedManifestWithEqualEpoch(t *testing.T) {
	c := newCatalog(t)
	source, state, work := contractCore(t, c, "R", "actor", "old")
	req := requestFor(c, "equal-epoch-base", "next")
	defer releaseUnusedGuard(req.Expected)
	target := contractTarget(t, c, source, state, []graph.ContractWork{work}, "epoch-attachment")
	_, err := c.primary.PublishContractAttachmentsWithInputsContext(t.Context(), []storage.ContractAttachmentPublishTarget{target}, 1)
	checkContract(t, err)
	// A caller cannot relabel an old captured snapshot as the current epoch.
	req.Expected.Manifest = c.pointer.Active
	before, files := catalogState(t, c), fileNames(t, c.root)
	_, err = c.Begin(t.Context(), req)
	wantKind(t, err, staleGuard)
	if !errors.Is(err, storage.ErrCatalogStaleGuard) || before != catalogState(t, c) || !slices.Equal(files, fileNames(t, c.root)) {
		t.Fatal("forged equal-epoch authority accepted or wrote state", err)
	}
}

func TestAnalysisNonGraphRetentionSurvivesRestart(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	c, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	s := scopedAnalysis(c.primary)
	a := node("a", "A", "a.go", "R", "go", graph.KindFunction)
	s.AddNode(a)
	id := emptyAnalysis(t, s, true)
	checkContract(t, s.SetFileMetas("R", []graph.FileMetaRow{{FilePath: "a.go", ContentHash: "changed"}}))
	s.AddNode(a)
	checkContract(t, c.Close())
	c, err = openCatalog(root, catalogOptions{})
	checkContract(t, err)
	t.Cleanup(func() { checkContract(t, c.Close()) })
	s = scopedAnalysis(c.primary)
	header, found, err := s.LoadActiveAnalysisHeader(7)
	checkContract(t, err)
	if !found || header.GenerationID != id {
		t.Fatal("non-graph writes dropped active analysis after restart", header, found)
	}
}

func captureExpectedNativeManifest(t *testing.T, c *catalog, manifest catalogManifest) catalogGuard {
	t.Helper()
	desired, err := catalogPebbleManifestRows(manifest)
	checkContract(t, err)
	current, err := catalogPebbleManifestRows(c.manifest)
	checkContract(t, err)
	var planted, restored []catalogPebbleChange
	for key, value := range current {
		if _, ok := desired[key]; !ok {
			planted = append(planted, catalogPebbleChange{Key: "d/" + key, Delete: true})
		}
		restored = append(restored, catalogPebbleChange{Key: "d/" + key, Value: value})
	}
	for key, value := range desired {
		planted = append(planted, catalogPebbleChange{Key: "d/" + key, Value: value})
		if _, ok := current[key]; !ok {
			restored = append(restored, catalogPebbleChange{Key: "d/" + key, Delete: true})
		}
	}
	nativeFixtureLiveRaw(t, c, planted...)
	guard, err := c.captureGuard(map[string]recordGuard{})
	checkContract(t, err)
	nativeFixtureLiveRaw(t, c, restored...)
	return guard
}

func TestBasePublicationRejectsExpectedManifestWithChangedOldIndexes(t *testing.T) {
	for _, kind := range []string{"inputs", "sources"} {
		t.Run(kind, func(t *testing.T) {
			c := newCatalog(t)
			ctx := context.Background()
			source, state, work := contractCore(t, c, "R", "actor", "old")
			before := cloneManifest(c.manifest)
			if kind == "inputs" {
				before.PublishedInputs["forged-old-index"] = true
			} else {
				before.PublishedSources["forged-old-index"] = true
			}
			req := requestFor(c, "changed-old-index", "next")
			releaseUnusedGuard(req.Expected)
			req.Expected = captureExpectedNativeManifest(t, c, before)
			target := contractTarget(t, c, source, state, []graph.ContractWork{work}, "index-attachment")
			_, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 1)
			checkContract(t, err)
			b := startBuild(t, c, req, "New")
			candidate := sealBuild(t, c, b)
			base, err := c.Prepare(ctx, candidate, changesFor(b.Version))
			checkContract(t, err)
			unchanged := catalogState(t, c)
			if err := base.Publish(ctx, 2); !errors.Is(err, storage.ErrCatalogStaleGuard) || catalogState(t, c) != unchanged {
				t.Fatal("changed old index accepted", err)
			}
		})
	}
}

func TestBasePublicationRejectsAttachmentUsingCandidateGeneration(t *testing.T) {
	c := newCatalog(t)
	ctx := context.Background()
	source, state, work := contractCore(t, c, "R", "actor", "old")
	b, base := baseReplacementForAttachment(t, c, state)
	target := contractTarget(t, c, source, state, []graph.ContractWork{work}, "candidate-attachment")
	_, err := c.primary.PublishContractAttachmentsWithInputsContext(ctx, []storage.ContractAttachmentPublishTarget{target}, 1)
	checkContract(t, err)
	key := contractAttachmentKey(attachmentKeyOf(target.Attachment))
	record := c.manifest.Attachments[key]
	old := record.Attachment.PayloadGeneration
	record.Attachment.PayloadGeneration = b.Store.(*store).ViewGeneration()
	c.manifest.Attachments[key] = record
	delete(c.manifest.SealedGenerations, old)
	c.manifest.SealedGenerations[record.Attachment.PayloadGeneration] = b.attempt.result.reference
	unchanged := catalogState(t, c)
	if err := base.Publish(ctx, 2); !errors.Is(err, storage.ErrCatalogStaleGuard) || catalogState(t, c) != unchanged {
		t.Fatal("candidate generation already attached", err)
	}
}
