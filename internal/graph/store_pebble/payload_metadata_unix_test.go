//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func fillMetadata(t *testing.T, s *store, value string) {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(s.SetFileMetas("R", []graph.FileMetaRow{{FilePath: "R/a.go", ContentHash: value, Size: 19, NodeCount: 2, Errors: `[{"line":3}]`}}))
	check(s.BulkSetFileMtimes("R", map[string]int64{"a.go": 42}))
	check(s.ReplaceFileIndexFailures("R", []graph.FileIndexFailure{{Path: "broken.go", Error: "parse", PermissionDenied: true, WorkspaceID: "ws", ProjectID: "project"}}))
	check(s.BulkSetRefFacts("R", []graph.RefFact{{FromID: "R:a", ToID: "R:z", Kind: "calls", RefName: "Target", Line: 3, Origin: "lsp_resolved", Tier: "lsp", Candidates: []string{"R:z", "S:z"}, FilePath: "a.go", Lang: "go"}}))
	check(s.BulkSetConstantValues("R", []graph.ConstantValueRow{{NodeID: "R:a", FilePath: "R/a.go", Value: value}}))
	check(s.BulkSetCloneCorpus("R", []graph.CloneCorpusRow{{NodeID: "R:a", Shingles: []uint64{1, 1 << 63}, Signature: value, TokenCount: 23, Finalized: true}}))
	check(s.SetProducerStates([]storage.ProducerCompleteness{{Producer: "extractor", State: storage.ProducerStateComplete}, {Producer: "empty", State: storage.ProducerStateComplete, Reason: "no outputs"}}))
	check(s.SetRepoIndexState(graph.RepoIndexState{RepoPrefix: "R", IndexedSHA: value, Dirty: true, IndexedAt: 100, WorkspaceFP: "fp", NodeCount: 2, EdgeCount: 1, ExtractorVersions: `{"go":3}`}))
	check(s.WriteInputManifest(context.Background(), storage.InputManifestMeta{IsFull: true, PolicyDigest: "policy"}, []storage.InputManifestEntry{{FilePath: "a.go", State: storage.InputManifestPresent, Admission: storage.InputManifestAdmitted, Mode: "100644", ContentSHA256: value}}))
	check(s.WriteDerivationStamps(context.Background(), map[string]int{"resolver": 7}))
	check(s.SetEnrichmentState(graph.EnrichmentState{RepoPrefix: "R", Provider: "lsp", IndexedSHA: value, CompletedAt: 100, Coverage: 0.75}))
	check(s.BulkSetChurn("R", []graph.ChurnEnrichment{{NodeID: "R:a", CommitCount: 2, AgeDays: 4, ChurnRate: 0.5, LastAuthor: "author", LastCommitAt: "2026-01-02T00:00:00Z", HeadSHA: value, Branch: "main", ComputedAt: "2026-01-03T00:00:00Z"}}))
	check(s.BulkSetCoverage("R", []graph.CoverageEnrichment{{NodeID: "R:a", CoveragePct: 75, NumStmt: 4, Hit: 3}}))
	check(s.BulkSetReleases("R", []graph.ReleaseEnrichment{{NodeID: "R:a", AddedIn: "v1"}}))
	check(s.BulkSetBlame("R", []graph.BlameEnrichment{{NodeID: "R:a", Commit: value, Email: "a@example.invalid", Timestamp: 123}}))
}
func sidecarSnapshot(t *testing.T, s *store) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := s.readContext(context.Background(), func(r baseRows) error {
		return r.scan([]byte{sidecarPrefix}, func(key, raw []byte) (bool, error) { out[string(key)] = string(raw); return true, nil })
	}); err != nil {
		t.Fatal(err)
	}
	return out
}
func TestSealCopiesEveryDeclaredNamespace(t *testing.T) {
	c := newCatalog(t)
	req := requestFor(c, "metadata", "V1")
	req.Inputs.RequiredProducers = []string{"empty", "extractor"}
	b := startBuild(t, c, req, "Metadata")
	s := b.Store.(*store)
	fillMetadata(t, s, "source-1")
	before := sidecarSnapshot(t, s)
	sealed := publishBuild(t, c, b, changesFor(b.Version))
	pin := mustPin(t, c)
	mapped := pin.Reader.(*store)
	if after := sidecarSnapshot(t, mapped); !reflect.DeepEqual(before, after) {
		t.Fatal("S lost or changed a sealed namespace")
	}
	var seal baseSeal
	if _, err := readJSON(filepath.Join(c.root, "objects", sealed.reference.Seal, "seal.json"), &seal); err != nil {
		t.Fatal(err)
	}
	want := []namespaceInventory{
		{"blame", 1}, {"blame_by_repo", 2}, {"churn", 1}, {"churn_by_repo", 2}, {"clone_by_node", 1}, {"clone_corpus", 1}, {"clone_initialized", 1},
		{"constants", 1}, {"constants_by_file", 1}, {"coverage", 1}, {"coverage_by_repo", 2}, {"derivation_stamps", 1}, {"enrichment_state", 1},
		{"file_failures", 1}, {"file_metadata", 1}, {"file_receipts", 1}, {"input_manifest_entries", 1}, {"input_manifest_meta", 1},
		{"producer_completeness", 2}, {"ref_by_file", 1}, {"ref_by_target", 1}, {"ref_facts", 1}, {"releases", 1}, {"releases_by_repo", 2}, {"repository_index_state", 1},
	}
	if !slices.Equal(seal.Namespaces, want) {
		t.Fatalf("seal inventory=%+v, want %+v", seal.Namespaces, want)
	}
	meta, err := mapped.FileMetasForRepo("R")
	if err != nil || !reflect.DeepEqual(meta, []graph.FileMetaRow{{FilePath: "R/a.go", ContentHash: "source-1", Size: 19, NodeCount: 2, Errors: `[{"line":3}]`}}) {
		t.Fatalf("metadata=%+v err=%v", meta, err)
	}
	page, err := mapped.FileReceiptPage("R", "", "a.go", 1, true)
	if err != nil || !reflect.DeepEqual(page, []graph.FileReceipt{{FilePath: "a.go", MtimeNS: 42, ContentHash: "source-1", Size: 19}}) {
		t.Fatalf("receipts=%+v err=%v", page, err)
	}
	facts, err := mapped.LoadRefFactsByTargets("R", []string{"R:z"})
	if err != nil || len(facts) != 1 || len(facts["a.go"]) != 1 || !slices.Equal(facts["a.go"][0].Candidates, []string{"R:z", "S:z"}) {
		t.Fatalf("ref facts=%+v err=%v", facts, err)
	}
	projection, err := mapped.ReadConstantValueProjectionContext(context.Background(), []string{"R:a"}, nil)
	if err != nil || len(projection.Rows) != 1 || projection.Rows["R:a"].Value != "source-1" || projection.Files[graph.ConstantFileKey{RepoPrefix: "R", FilePath: "R/a.go"}].ContentHash != "source-1" {
		t.Fatalf("constant projection=%+v err=%v", projection, err)
	}
	if n := mapped.GetNode("R:a"); n.Meta["clone_sig"] != "source-1" {
		t.Fatal("ordinary node read lost the finalized clone signature")
	}
	clone, err := mapped.CloneCorpusPage("R", "", 1)
	if err != nil || len(clone) != 1 || !slices.Equal(clone[0].Shingles, []uint64{1, 1 << 63}) || !clone[0].Finalized {
		t.Fatalf("clone=%+v err=%v", clone, err)
	}
	if rows := mapped.ChurnRows("R"); len(rows) != 1 || rows[0].HeadSHA != "source-1" {
		t.Fatal("churn did not survive S")
	}
	if rows := mapped.CoverageRows("R"); len(rows) != 1 || rows[0].CoveragePct != 75 {
		t.Fatal("coverage did not survive S")
	}
	if rows := mapped.ReleaseRows("R"); len(rows) != 1 || rows[0].AddedIn != "v1" {
		t.Fatal("release did not survive S")
	}
	if rows := mapped.BlameRows("R"); len(rows) != 1 || rows[0].Timestamp != 123 {
		t.Fatal("blame did not survive S")
	}
	b2 := startBuild(t, c, requestFor(c, "metadata-next", "V2"), "Next")
	fillMetadata(t, b2.Store.(*store), "source-2")
	publishBuild(t, c, b2, changesFor(b2.Version))
	old, _ := mapped.ConstantValuesByNodeIDs([]string{"R:a"})
	current := mustPin(t, c)
	newValues, err := current.Reader.(*store).ConstantValuesByNodeIDs([]string{"R:a"})
	if err != nil || old["R:a"] != "source-1" || newValues["R:a"] != "source-2" {
		t.Fatalf("versions mixed: old=%v new=%v err=%v", old, newValues, err)
	}
	if err := mapped.SetFileMetas("R", nil); err == nil {
		t.Fatal("sealed metadata writer accepted a write")
	}
}
func TestVersionedProducerLedgersAndEmptyCompletion(t *testing.T) {
	for _, state := range []storage.ProducerState{"", storage.ProducerStateBuilding, storage.ProducerStateIncomplete, storage.ProducerStateUnavailable, storage.ProducerStateDisabledByConfig} {
		t.Run(string(state), func(t *testing.T) {
			c := newCatalog(t)
			b0 := startBuild(t, c, requestFor(c, "old", "V0"), "Old")
			publishBuild(t, c, b0, changesFor(b0.Version))
			old := catalogState(t, c)
			req := requestFor(c, "unfinished", "V1")
			req.Inputs.RequiredProducers = []string{"producer"}
			b, err := c.Begin(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			if state != "" {
				if err = b.Store.(*store).SetProducerState(storage.ProducerCompleteness{Producer: "producer", State: state}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = c.Seal(context.Background(), b); !errors.Is(err, storage.ErrPayloadGenerationIncomplete) {
				t.Fatalf("S accepted unfinished required producer: %v", err)
			}
			if catalogState(t, c) != old {
				t.Fatal("producer refusal changed E0")
			}
		})
	}
	c := newCatalog(t)
	req := requestFor(c, "empty-output", "V1")
	req.Inputs.RequiredProducers = []string{"empty"}
	b, err := c.Begin(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	req.Inputs.RequiredProducers[0] = "changed-after-capture"
	if err = b.Store.(*store).SetProducerState(storage.ProducerCompleteness{Producer: "empty", State: storage.ProducerStateComplete}); err != nil {
		t.Fatal(err)
	}
	publishBuild(t, c, b, changesFor(b.Version))
	pin := mustPin(t, c)
	if pin.Reader.NodeCount() != 0 || pin.Reader.EdgeCount() != 0 {
		t.Fatal("empty producer fabricated output")
	}
	states, err := pin.Reader.(*store).ProducerStates()
	if err != nil || !reflect.DeepEqual(states, []storage.ProducerCompleteness{{Producer: "empty", State: storage.ProducerStateComplete}}) {
		t.Fatalf("completion=%+v err=%v", states, err)
	}
}
func TestSealRejectsUnknownAndMalformedNamespaces(t *testing.T) {
	for _, test := range []struct {
		name  string
		key   []byte
		value string
	}{
		{"unknown", []byte{sidecarPrefix, 255}, `{}`},
		{"bad key", []byte{sidecarPrefix, fileMetaNS, 'x'}, `{}`},
		{"bad hex", []byte{sidecarPrefix, fileMetaNS, 'x', '/'}, `{}`},
		{"wrong value", sidecarKey(fileMetaNS, "R", "a.go"), `[]`},
		{"null", sidecarKey(fileMetaNS, "R", "a.go"), `null`},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := newCatalog(t)
			b := startBuild(t, c, requestFor(c, test.name, "V1"), "Bad")
			if err := b.Store.(*store).write(func(w *baseWrite) error { return w.b.Set(test.key, []byte(test.value), nil) }); err != nil {
				t.Fatal(err)
			}
			if _, err := c.Seal(context.Background(), b); err == nil {
				t.Fatal("S silently dropped or certified an invalid namespace")
			}
			if c.pointer.Active != "" {
				t.Fatal("invalid payload changed the active pointer")
			}
		})
	}
}

func TestVoidCapabilityFailureRefusesSealAndPublish(t *testing.T) {
	c, err := openCatalog(filepath.Join(t.TempDir(), "store"), catalogOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil && !errors.Is(err, errNotBuilt) {
			t.Error(err)
		}
	})
	base := startBuild(t, c, requestFor(c, "old", "V0"), "Old")
	publishBuild(t, c, base, changesFor(base.Version))
	before := catalogState(t, c)
	candidate := startBuild(t, c, requestFor(c, "unbuilt-write", "V1"), "New")
	func() {
		defer func() {
			if p := recover(); p == nil {
				t.Fatal("void unsupported capability returned success")
			}
		}()
		candidate.Store.(*store).GetEmbeddings(nil)
	}()
	if _, err = c.Seal(context.Background(), candidate); !errors.Is(err, storage.ErrPayloadGenerationIncomplete) || !errors.Is(err, errNotBuilt) {
		t.Fatalf("S hid retained failure: %v", err)
	}
	if _, err = c.Prepare(context.Background(), candidate.attempt.result, changesFor(candidate.Version)); err == nil {
		t.Fatal("P accepted an incomplete build")
	}
	if catalogState(t, c) != before {
		t.Fatal("failed build changed E0")
	}
}
func TestBuildRequiredProducerIdentityRefusesInvalidNames(t *testing.T) {
	c := newCatalog(t)
	required := requestFor(c, "unbuilt-capability", "V1")
	required.Inputs.RequiredCapabilities = []string{"vectors"}
	_, capabilityErr := c.Begin(context.Background(), required)
	var lifecycle *lifecycleError
	var missing *notBuiltError
	if !errors.As(capabilityErr, &lifecycle) || lifecycle.Version != required.Inputs.Version || !errors.As(capabilityErr, &missing) || missing.Capability != "vectors" {
		t.Fatalf("required capability refusal lost version or kind: %v", capabilityErr)
	}
	for _, names := range [][]string{{""}, {"p", "p"}} {
		req := requestFor(c, "bad-producers", "V1")
		req.Inputs.RequiredProducers = names
		if _, err := c.Begin(context.Background(), req); !errors.Is(err, storage.ErrGenerationMaskInvalidValue) {
			t.Fatalf("required producers %v accepted: %v", names, err)
		}
	}
	if len(c.builds) != 0 {
		t.Fatal("invalid producer identity created a build")
	}
}

func TestSealCopiesMetadataAcrossBoundedBatches(t *testing.T) {
	c := newCatalog(t)
	b, err := c.Begin(context.Background(), requestFor(c, "many-metadata", "V1"))
	if err != nil {
		t.Fatal(err)
	}
	rows := make([]graph.FileMetaRow, 129)
	for i := range rows {
		rows[i] = graph.FileMetaRow{FilePath: fmt.Sprintf("%03d.go", i), Size: i, ContentHash: "hash"}
	}
	if err = b.Store.(*store).SetFileMetas("R", rows); err != nil {
		t.Fatal(err)
	}
	publishBuild(t, c, b, changesFor(b.Version))
	pin := mustPin(t, c)
	got, err := pin.Reader.(*store).FileMetasForRepo("R")
	if err != nil || !reflect.DeepEqual(got, rows) {
		t.Fatalf("bounded copy lost metadata: got %d rows err=%v", len(got), err)
	}
}
func TestRequiredProducerKeyCannotCertifyAnotherProducer(t *testing.T) {
	c := newCatalog(t)
	req := requestFor(c, "wrong-producer", "V1")
	req.Inputs.RequiredProducers = []string{"expected"}
	b, err := c.Begin(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.Store.(*store).write(func(w *baseWrite) error {
		return putSidecar(w, sidecarKey(producerNS, "expected"), storage.ProducerCompleteness{Producer: "other", State: storage.ProducerStateComplete})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Seal(context.Background(), b); !errors.Is(err, storage.ErrPayloadGenerationIncomplete) {
		t.Fatal("mismatched producer certified completion")
	}
}

func TestPrepareRefusesIncompleteProducerInSealedCandidate(t *testing.T) {
	c := newCatalog(t)
	req := requestFor(c, "producer-map", "V1")
	req.Inputs.RequiredProducers = []string{"producer"}
	b := startBuild(t, c, req, "One")
	if err := b.Store.(*store).SetProducerState(storage.ProducerCompleteness{Producer: "producer", State: storage.ProducerStateComplete}); err != nil {
		t.Fatal(err)
	}
	candidate := sealBuild(t, c, b)
	dir := filepath.Join(c.root, "objects", candidate.reference.Seal)
	payload, err := openBase(filepath.Join(dir, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	if err = payload.SetProducerState(storage.ProducerCompleteness{Producer: "producer", State: storage.ProducerStateIncomplete}); err != nil {
		t.Fatal(err)
	}
	if err = payload.Close(); err != nil {
		t.Fatal(err)
	}
	candidate.reference = rewriteTestSeal(t, c, candidate.reference, func(seal *baseSeal) {
		files, err := payloadInventory(dir)
		if err != nil {
			t.Fatal(err)
		}
		seal.Files = files
	})
	before := catalogState(t, c)
	if candidate == nil || b.attempt.result != candidate {
		t.Fatal("fixture lost its sealed candidate")
	}
	if _, err = c.Prepare(context.Background(), candidate, changesFor(b.Version)); !errors.Is(err, storage.ErrPayloadGenerationIncomplete) {
		t.Fatalf("P accepted incomplete sealed producer: %v", err)
	}
	if catalogState(t, c) != before {
		t.Fatal("producer refusal changed E0")
	}
}
