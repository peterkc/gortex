package store_pebble

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

func TestMetadataScopeReplacementAndPaging(t *testing.T) {
	s := newBase(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, repo := range []string{"R", "S"} {
		check(s.SetFileMetas(repo, []graph.FileMetaRow{{FilePath: "a.go", ContentHash: repo, Size: 10}, {FilePath: "z.go", ContentHash: "z"}}))
		check(s.BulkSetFileMtimes(repo, map[string]int64{"a.go": 1, "z.go": 2}))
		check(s.ReplaceFileIndexFailures(repo, []graph.FileIndexFailure{{Path: "failed.go", Error: repo}}))
	}
	check(s.ReplaceFileMetas("R", []graph.FileMetaRow{{FilePath: "b.go", ContentHash: "B"}}))
	check(s.DeleteFileMetasByFiles("S", []string{"z.go"}))
	metas, err := s.FileMetasByPaths("S", []string{"a.go", "z.go", "missing"})
	if err != nil || len(metas) != 1 || metas["a.go"].ContentHash != "S" {
		t.Fatalf("metadata scope=%v err=%v", metas, err)
	}
	r, err := s.FileMetasForRepo("R")
	if err != nil || len(r) != 1 || r[0].FilePath != "b.go" {
		t.Fatalf("replace=%v err=%v", r, err)
	}
	check(s.ReplaceFileMetas("R", nil))
	r, err = s.FileMetasForRepo("R")
	if err != nil || r == nil || len(r) != 0 {
		t.Fatal("empty replacement did not clear metadata")
	}
	high, err := s.FileReceiptHighWater("S")
	if err != nil || high != "z.go" {
		t.Fatalf("high=%q err=%v", high, err)
	}
	page, err := s.FileReceiptPage("S", "a.go", high, 1, false)
	if err != nil || !reflect.DeepEqual(page, []graph.FileReceipt{{FilePath: "z.go", MtimeNS: 2}}) {
		t.Fatalf("page=%v err=%v", page, err)
	}
	check(s.ReplaceFileMtimes("R", nil))
	if len(s.LoadFileMtimes("R")) != 2 {
		t.Fatal("empty mtime replacement erased receipt inventory")
	}
	check(s.ReplaceFileMtimes("R", map[string]int64{"b.go": 3}))
	check(s.DeleteFileMtimes("R", []string{"b.go"}))
	if len(s.LoadFileMtimes("R")) != 0 {
		t.Fatal("mtime replace/delete left stale entries")
	}
	if _, err = s.FileReceiptPage("R", "", "", 0, true); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal("unbounded receipt page accepted")
	}
	// File replacement retains the failure ledger; repo eviction clears only
	// the exact calling generation/repo, even with no graph node for the file.
	s.EvictFile("failed.go")
	failures, err := s.FileIndexFailuresForRepo("R")
	if err != nil || len(failures) != 1 {
		t.Fatal("file eviction dropped its failure receipt")
	}
	s.EvictRepo("R")
	failures, err = s.FileIndexFailuresForRepo("R")
	if err != nil || len(failures) != 0 {
		t.Fatal("repo eviction retained failure receipt")
	}
	failures, err = s.FileIndexFailuresForRepo("S")
	if err != nil || len(failures) != 1 || failures[0].Error != "S" {
		t.Fatal("repo eviction touched another repo")
	}
}
func TestRefFactsConstantsCloneAndEnrichmentReplacement(t *testing.T) {
	s := newBase(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	a := node("R:a", "A", "a.go", "R", "go", graph.KindFunction)
	a.Meta["clone_shingles"] = []uint64{3, 9}
	a.Meta["clone_tokens"] = int64(12)
	a.Meta["clone_sig"] = "original"
	s.AddNode(a)
	if !reflect.DeepEqual(a.Meta["clone_shingles"], []uint64{3, 9}) {
		t.Fatal("clone extraction changed caller metadata")
	}
	corpus, err := s.CloneCorpusPage("R", "", 1)
	if err != nil || len(corpus) != 1 || corpus[0].TokenCount != 12 || !corpus[0].Finalized {
		t.Fatalf("parser corpus=%v err=%v", corpus, err)
	}
	if _, found := s.GetNode(a.ID).Meta["clone_shingles"]; found {
		t.Fatal("parser transport duplicated into durable node payload")
	}
	check(s.BulkSetCloneSignatures("R", []graph.CloneCorpusSignatureUpdate{{NodeID: a.ID, Signature: "new"}}))
	if s.GetNode(a.ID).Meta["clone_sig"] != "new" {
		t.Fatal("signature update not hydrated")
	}
	check(s.ResetCloneCorpus("R"))
	if _, found := s.GetNode(a.ID).Meta["clone_sig"]; found {
		t.Fatal("reset resurrected stale node signature")
	}
	initialized, err := s.CloneCorpusInitialized("R")
	if err != nil || initialized {
		t.Fatal("reset retained initialization")
	}
	check(s.ReplaceCloneCorpus("R", nil))
	initialized, err = s.CloneCorpusInitialized("R")
	if err != nil || !initialized {
		t.Fatal("empty authoritative clone corpus was not recorded")
	}
	if _, err = s.CloneCorpusPage("R", "", 0); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal("unbounded clone page accepted")
	}
	f := graph.RefFact{FromID: a.ID, ToID: "R:z", Kind: "calls", FilePath: "a.go", Line: 1, Candidates: []string{"R:z"}}
	check(s.BulkSetRefFacts("R", []graph.RefFact{f}))
	f.FilePath = "b.go"
	check(s.BulkSetRefFacts("R", []graph.RefFact{f}))
	old, err := s.LoadRefFactsByFiles("R", []string{"a.go"})
	if err != nil || len(old) != 0 {
		t.Fatal("ref update retained stale file index")
	}
	current, err := s.LoadRefFactsByTargets("R", []string{"R:z", "R:z"})
	if err != nil || len(current) != 1 || len(current["b.go"]) != 1 {
		t.Fatal("ref target lookup duplicated a fact")
	}
	check(s.BulkSetRefFacts("S", []graph.RefFact{f}))
	check(s.DeleteRefFactsByFiles("R", []string{"b.go"}))
	current, err = s.LoadRefFactsByTargets("S", []string{"R:z"})
	if err != nil || len(current) != 1 {
		t.Fatal("ref delete crossed repo ownership")
	}
	check(s.BulkSetConstantValues("R", []graph.ConstantValueRow{{NodeID: a.ID, FilePath: "a.go", Value: "one"}}))
	check(s.BulkSetConstantValues("R", []graph.ConstantValueRow{{NodeID: a.ID, FilePath: "b.go", Value: "two"}}))
	check(s.DeleteConstantValuesByFiles("R", []string{"a.go"}))
	values, err := s.ConstantValuesByNodeIDs([]string{a.ID})
	if err != nil || values[a.ID] != "two" {
		t.Fatal("constant file move retained stale ownership")
	}
	check(s.ReplaceConstantValues("R", nil))
	values, err = s.ConstantValuesByNodeIDs([]string{a.ID})
	if err != nil || len(values) != 0 {
		t.Fatal("empty constant replacement did not clear rows")
	}
	check(s.BulkSetChurn("R", []graph.ChurnEnrichment{{NodeID: a.ID, CommitCount: 5}}))
	check(s.DeleteChurn([]string{a.ID}))
	if len(s.ChurnRows("R")) != 0 {
		t.Fatal("churn delete left repo references")
	}
	check(s.BulkSetCoverage("R", []graph.CoverageEnrichment{{NodeID: a.ID, Hit: 1}}))
	check(s.DeleteCoverage([]string{a.ID}))
	if len(s.CoverageRows("")) != 0 {
		t.Fatal("coverage delete left primary")
	}
	check(s.BulkSetReleases("R", []graph.ReleaseEnrichment{{NodeID: a.ID, AddedIn: "v1"}}))
	check(s.DeleteReleases([]string{a.ID}))
	if len(s.ReleaseRows("R")) != 0 {
		t.Fatal("release delete left rows")
	}
	check(s.BulkSetBlame("R", []graph.BlameEnrichment{{NodeID: a.ID, Commit: "sha"}}))
	check(s.DeleteBlame([]string{a.ID}))
	if len(s.BlameRows("R")) != 0 {
		t.Fatal("blame delete left rows")
	}
}
func TestInputManifestAndProducerValueRefusals(t *testing.T) {
	s := newBase(t)
	good := storage.InputManifestEntry{FilePath: "a.go", State: storage.InputManifestPresent, Admission: storage.InputManifestAdmitted}
	for _, test := range []struct {
		name    string
		meta    storage.InputManifestMeta
		entries []storage.InputManifestEntry
	}{
		{"version", storage.InputManifestMeta{ManifestVersion: 2, PolicyDigest: "p"}, nil},
		{"policy", storage.InputManifestMeta{}, nil},
		{"count", storage.InputManifestMeta{PolicyDigest: "p", EntryCount: 2}, []storage.InputManifestEntry{good}},
		{"duplicate", storage.InputManifestMeta{PolicyDigest: "p"}, []storage.InputManifestEntry{good, good}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := s.WriteInputManifest(context.Background(), test.meta, test.entries); !errors.Is(err, storage.ErrInputManifestInvalid) {
				t.Fatalf("error=%v", err)
			}
		})
	}
	for _, p := range []string{"", ".", "..", "/a", "../a", `a\b`, "a/../b"} {
		entry := good
		entry.FilePath = p
		if err := s.WriteInputManifest(context.Background(), storage.InputManifestMeta{PolicyDigest: "p"}, []storage.InputManifestEntry{entry}); !errors.Is(err, storage.ErrInputManifestInvalid) {
			t.Fatalf("path %q accepted", p)
		}
	}
	for _, field := range []string{"state", "admission"} {
		entry := good
		if field == "state" {
			entry.State = "invalid"
		} else {
			entry.Admission = "invalid"
		}
		if err := s.WriteInputManifest(context.Background(), storage.InputManifestMeta{PolicyDigest: "p"}, []storage.InputManifestEntry{entry}); !errors.Is(err, storage.ErrInputManifestInvalid) {
			t.Fatal("unknown manifest enum accepted")
		}
	}
	for _, row := range []storage.ProducerCompleteness{{Producer: "", State: storage.ProducerStateComplete}, {Producer: "p", State: "invalid"}} {
		if err := s.SetProducerStates([]storage.ProducerCompleteness{{Producer: "good", State: storage.ProducerStateComplete}, row}); !errors.Is(err, storage.ErrGenerationMaskInvalidValue) {
			t.Fatal("bad producer accepted")
		}
	}
	states, err := s.ProducerStates()
	if err != nil || len(states) != 0 {
		t.Fatal("invalid producer batch wrote a partial row")
	}
	if err = s.WriteInputManifest(context.Background(), storage.InputManifestMeta{PolicyDigest: "p", IsFull: true}, nil); err != nil {
		t.Fatal(err)
	}
	meta, entries, found, err := s.InputManifest(context.Background())
	if err != nil || !found || meta.EntryCount != 0 || entries == nil {
		t.Fatal("empty manifest completion not persisted")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err = s.FileMetasForRepoContext(ctx, "R"); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled read accepted")
	}
	if err = s.WriteDerivationStamps(ctx, map[string]int{"p": 1}); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled stamp write accepted")
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = s.FileMetasForRepo("R"); err == nil {
		t.Fatal("closed metadata read accepted")
	}
}
func TestBaseCapabilitiesNotSearchSuccess(t *testing.T) {
	s := newBase(t)
	calls := map[string]func() error{
		"UpsertSymbolFTS":               func() error { return s.UpsertSymbolFTS("", "") },
		"BulkUpsertSymbolFTS":           func() error { return s.BulkUpsertSymbolFTS("", nil) },
		"BatchUpsertSymbolFTS":          func() error { return s.BatchUpsertSymbolFTS(nil) },
		"BuildSymbolIndex":              s.BuildSymbolIndex,
		"SearchSymbols":                 func() error { _, err := s.SearchSymbols("", 1); return err },
		"SymbolFTSCount":                func() error { _, err := s.SymbolFTSCount(); return err },
		"GetSymbolFTSNormalization":     func() error { _, _, err := s.GetSymbolFTSNormalization(""); return err },
		"SetSymbolFTSNormalization":     func() error { return s.SetSymbolFTSNormalization("", "") },
		"ResetSymbolFTS":                func() error { return s.ResetSymbolFTS("") },
		"BatchDeleteSymbolFTS":          func() error { return s.BatchDeleteSymbolFTS(nil) },
		"ReplaceSymbolFTS":              func() error { return s.ReplaceSymbolFTS("", nil) },
		"WipeContent":                   func() error { return s.WipeContent("") },
		"WipeContentFile":               func() error { return s.WipeContentFile("") },
		"AppendContent":                 func() error { return s.AppendContent("", nil) },
		"SearchContent":                 func() error { _, err := s.SearchContent("", "", 1); return err },
		"BuildContentIndex":             s.BuildContentIndex,
		"ScanContent":                   func() error { return s.ScanContent("", nil) },
		"ReplaceContentFiles":           func() error { return s.ReplaceContentFiles("", nil) },
		"SearchSymbolBundles":           func() error { _, err := s.SearchSymbolBundles("", 1); return err },
		"SearchSymbolBundlesRepoScoped": func() error { _, err := s.SearchSymbolBundlesRepoScoped("", nil, 1); return err },
		"UpsertEmbedding":               func() error { return s.UpsertEmbedding("", nil) },
		"BulkUpsertEmbeddings":          func() error { return s.BulkUpsertEmbeddings(nil) },
		"BuildVectorIndex":              func() error { return s.BuildVectorIndex(1) },
		"SimilarTo":                     func() error { _, err := s.SimilarTo(nil, 1); return err },
		"ReplaceVectorCorpus":           func() error { _, err := s.ReplaceVectorCorpus(context.Background(), "", 1, nil); return err },
		"VectorCorpusStats":             func() error { _, err := s.VectorCorpusStats(context.Background(), 1); return err },
		"VectorCorpusStatsForRepo":      func() error { _, err := s.VectorCorpusStatsForRepo(context.Background(), "", 1); return err },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			err := call()
			var missing *notBuiltError
			capability := "text search"
			if slices.Contains([]string{"UpsertEmbedding", "BulkUpsertEmbeddings", "BuildVectorIndex", "SimilarTo", "ReplaceVectorCorpus", "VectorCorpusStats", "VectorCorpusStatsForRepo"}, name) {
				capability = "vectors"
			}
			if !errors.As(err, &missing) || !errors.Is(err, errNotBuilt) || missing.Capability != capability {
				t.Fatalf("missing feature passed as success: %v", err)
			}
		})
	}
	if s.NodeCount() != 0 || s.EdgeCount() != 0 {
		t.Fatal("unbuilt capabilities modified the graph")
	}
}
func TestVoidUnbuiltCapabilityRetainsTypedFailure(t *testing.T) {
	s, err := openBase(filepath.Join(t.TempDir(), "base"))
	if err != nil {
		t.Fatal(err)
	}
	func() {
		defer func() {
			p := recover()
			e, ok := p.(error)
			var missing *notBuiltError
			if !ok || !errors.As(e, &missing) || missing.Capability != "vectors" {
				t.Fatalf("void capability did not raise typed failure: %v", p)
			}
		}()
		s.GetEmbeddings(nil)
	}()
	if !errors.Is(s.Err(), errNotBuilt) {
		t.Fatal("void capability failure was not retained")
	}
	if err = s.Close(); !errors.Is(err, errNotBuilt) {
		t.Fatal("close hid retained failure")
	}
}

func TestMetadataKeysetPagesSkipEarlierPayloads(t *testing.T) {
	s := newBase(t)
	if err := s.BulkSetFileMtimes("R", map[string]int64{"a.go": 1, "z.go": 2}); err != nil {
		t.Fatal(err)
	}
	if err := s.BulkSetCloneCorpus("R", []graph.CloneCorpusRow{{NodeID: "R:a"}, {NodeID: "R:z", Signature: "Z", Finalized: true}}); err != nil {
		t.Fatal(err)
	}
	if err := s.write(func(w *baseWrite) error {
		if err := w.b.Set(sidecarKey(fileMtimeNS, "R", "a.go"), []byte("invalid"), nil); err != nil {
			return err
		}
		return w.b.Set(sidecarKey(cloneNS, "R", "R:a"), []byte("invalid"), nil)
	}); err != nil {
		t.Fatal(err)
	}
	page, err := s.FileReceiptPage("R", "a.go", "z.go", 1, false)
	if err != nil || !reflect.DeepEqual(page, []graph.FileReceipt{{FilePath: "z.go", MtimeNS: 2}}) {
		t.Fatalf("receipt seek decoded an earlier page: %v %v", page, err)
	}
	clones, err := s.CloneCorpusPage("R", "R:a", 1)
	if err != nil || len(clones) != 1 || clones[0].NodeID != "R:z" {
		t.Fatalf("clone seek decoded an earlier page: %v %v", clones, err)
	}
	page, err = s.FileReceiptPage("R", "z.go", "z.go", 1, false)
	if err != nil || len(page) != 0 {
		t.Fatal("completed receipt page did not stop")
	}
}

func TestSidecarRowsMoveRepositories(t *testing.T) {
	s := newBase(t)
	if err := s.BulkSetConstantValues("R", []graph.ConstantValueRow{{NodeID: "shared", FilePath: "old.go", Value: "old"}, {NodeID: "keep", FilePath: "keep.go", Value: "keep"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.BulkSetConstantValues("S", []graph.ConstantValueRow{{NodeID: "shared", FilePath: "new.go", Value: "new"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteConstantValuesByFiles("R", []string{"old.go"}); err != nil {
		t.Fatal(err)
	}
	projection, err := s.ReadConstantValueProjectionContext(context.Background(), []string{"shared", "keep"}, nil)
	if err != nil || projection.Rows["shared"].RepoPrefix != "S" || projection.Rows["shared"].FilePath != "new.go" || projection.Rows["shared"].Value != "new" || projection.Rows["keep"].Value != "keep" {
		t.Fatalf("constant move=%v %v", projection, err)
	}
	if err := s.ReplaceConstantValues("R", nil); err != nil {
		t.Fatal(err)
	}
	values, err := s.ConstantValuesByNodeIDs([]string{"shared", "keep"})
	if err != nil || len(values) != 1 || values["shared"] != "new" {
		t.Fatal("old repo replacement removed the moved constant")
	}
	for _, pair := range []struct {
		name   string
		write  func(string) error
		read   func(string) int
		remove func() error
	}{
		{"churn", func(repo string) error {
			return s.BulkSetChurn(repo, []graph.ChurnEnrichment{{NodeID: "shared", CommitCount: 7}})
		}, func(repo string) int { return len(s.ChurnRows(repo)) }, func() error { return s.DeleteChurn([]string{"shared"}) }},
		{"coverage", func(repo string) error {
			return s.BulkSetCoverage(repo, []graph.CoverageEnrichment{{NodeID: "shared"}})
		}, func(repo string) int { return len(s.CoverageRows(repo)) }, func() error { return s.DeleteCoverage([]string{"shared"}) }},
		{"releases", func(repo string) error { return s.BulkSetReleases(repo, []graph.ReleaseEnrichment{{NodeID: "shared"}}) }, func(repo string) int { return len(s.ReleaseRows(repo)) }, func() error { return s.DeleteReleases([]string{"shared"}) }},
		{"blame", func(repo string) error { return s.BulkSetBlame(repo, []graph.BlameEnrichment{{NodeID: "shared"}}) }, func(repo string) int { return len(s.BlameRows(repo)) }, func() error { return s.DeleteBlame([]string{"shared"}) }},
	} {
		t.Run(pair.name, func(t *testing.T) {
			if err := pair.write("R"); err != nil {
				t.Fatal(err)
			}
			if err := pair.write("S"); err != nil {
				t.Fatal(err)
			}
			if pair.read("R") != 0 || pair.read("S") != 1 || pair.read("") != 1 {
				t.Fatal("enrichment repo index did not move")
			}
			if err := pair.remove(); err != nil {
				t.Fatal(err)
			}
			if pair.read("S") != 0 {
				t.Fatal("new repo index survived deletion")
			}
		})
	}
}
func TestDanglingRefFactRefusesReadAndDelete(t *testing.T) {
	s, err := openBase(filepath.Join(t.TempDir(), "base"))
	if err != nil {
		t.Fatal(err)
	}
	f := graph.RefFact{FromID: "R:a", ToID: "R:z", Kind: "calls", FilePath: "a.go", Line: 1}
	if err = s.BulkSetRefFacts("R", []graph.RefFact{f}); err != nil {
		t.Fatal(err)
	}
	if err = s.write(func(w *baseWrite) error { return w.b.Delete(refKey("R", f), nil) }); err != nil {
		t.Fatal(err)
	}
	if _, err = s.LoadRefFactsByTargets("R", []string{"R:z"}); err == nil {
		t.Fatal("dangling reference read returned absence")
	}
	if err = s.DeleteRefFactsByFiles("R", []string{"a.go"}); err == nil {
		t.Fatal("dangling reference deletion returned success")
	}
	if err = s.Close(); err == nil {
		t.Fatal("close hid retained invalid deletion")
	}
}
