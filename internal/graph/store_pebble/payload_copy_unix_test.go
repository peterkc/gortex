//go:build darwin || linux

package store_pebble

import (
	"context"
	"errors"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer"
	"github.com/zzet/gortex/internal/storage"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"
)

var _ indexer.CheckoutGenerationStore = (*store)(nil)
var _ interface {
	CopyPayloadGenerationCooperatively(context.Context, int64, int64, string) (storage.GenerationCopyCounts, error)
} = (*store)(nil)

func copyDestination(t *testing.T, c *catalog, name string) (int64, *store) {
	t.Helper()
	r := fullPayloadRequest()
	r.LayerID = name
	id, s, err := c.primary.BeginPayloadGenerationStore(t.Context(), r)
	checkContract(t, err)
	return id, s.(*store)
}
func TestWholeGenerationCopyCarriesEveryOwnedNamespaceAndContribution(t *testing.T) {
	c := newCatalog(t)
	from, source := copyDestination(t, c, "source")
	source.AddBatch([]*graph.Node{{ID: "R:a", RepoPrefix: "R", FilePath: "R/a.go"}, {ID: "external::s", RepoPrefix: "external"}}, nil)
	checkContract(t, source.addCanonicalEdges([]edgeContribution{{Edge: &graph.Edge{From: "R:a", To: "external::s", Kind: graph.EdgeCalls, FilePath: "R/a.go"}, Owner: "extractor"}, {Edge: &graph.Edge{From: "R:a", To: "external::s", Kind: graph.EdgeCalls, FilePath: "R/a.go"}, Owner: "resolver"}}))
	fillMetadata(t, source, "copy")
	fillContractLedger(t, source, "copy")
	checkContract(t, source.ReplaceSemanticBindingTypes("R", []graph.SemanticBindingType{{Site: graph.SemanticBindingSite{FilePath: "R/a.go", Name: "a", Line: 1}, TypeName: "T"}}))
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), from, 20))
	to, dest := copyDestination(t, c, "destination")
	before := sidecarSnapshot(t, source)
	counts, err := c.primary.CopyGenerationPayloadWhole(t.Context(), from, to)
	checkContract(t, err)
	if counts.Nodes != 2 || counts.Edges != 1 || counts.Rows <= 3 {
		t.Fatal(counts)
	}
	if !reflect.DeepEqual(before, sidecarSnapshot(t, dest)) {
		t.Fatal("metadata not exact")
	}
	if dest.GetNode("external::s") == nil || dest.GetNode("R:a").Meta["clone_sig"] != "copy" {
		t.Fatal("payload omitted")
	}
	checkContract(t, dest.readContext(t.Context(), func(r baseRows) error {
		return r.visitEdgeLocals([]byte{'E'}, func(id uint64) (bool, error) {
			owners, err := r.owners(id)
			if len(owners) != 2 {
				t.Fatal(owners)
			}
			return true, err
		})
	}))
	if _, err := c.primary.CopyGenerationPayloadWhole(t.Context(), from, to); !errors.Is(err, storage.ErrGenerationBulkLoadPopulated) {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, sidecarSnapshot(t, source)) {
		t.Fatal("source changed")
	}
	checkContract(t, c.primary.PublishPayloadGeneration(t.Context(), to, 30))
	if _, err := c.primary.CopyGenerationPayloadWhole(t.Context(), from, to); !errors.Is(err, storage.ErrPayloadGenerationSealed) {
		t.Fatal(err)
	}
	root := c.root
	checkContract(t, c.Close())
	reopened, err := openCatalog(root, catalogOptions{})
	checkContract(t, err)
	t.Cleanup(func() { checkContract(t, reopened.Close()) })
	borrowed, err := reopened.primary.generationStore(to)
	checkContract(t, err)
	if !reflect.DeepEqual(before, sidecarSnapshot(t, borrowed)) || borrowed.GetNode("external::s") == nil {
		t.Fatal("restart lost copy")
	}
}
func TestCooperativeRepositoryCopyMatchesSQLiteCountsAndSourceOwnership(t *testing.T) {
	c := newCatalog(t)
	sqlite, err := store_sqlite.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	checkContract(t, err)
	t.Cleanup(func() { checkContract(t, sqlite.Close()) })
	for _, s := range []graph.Store{c.primary, sqlite} {
		s.AddBatch([]*graph.Node{{ID: "R:a", RepoPrefix: "R"}, {ID: "S:b", RepoPrefix: "S"}}, []*graph.Edge{{From: "R:a", To: "S:b", Kind: graph.EdgeCalls}, {From: "S:b", To: "R:a", Kind: graph.EdgeCalls}})
	}
	checkContract(t, c.primary.SetFileMetas("R", []graph.FileMetaRow{{FilePath: "R/a", ContentHash: "hash"}}))
	checkContract(t, sqlite.SetFileMetas("R", []graph.FileMetaRow{{FilePath: "R/a", ContentHash: "hash"}}))
	checkContract(t, c.primary.SetFileMetas("S", []graph.FileMetaRow{{FilePath: "S/decoy", ContentHash: "other"}}))
	checkContract(t, sqlite.SetFileMetas("S", []graph.FileMetaRow{{FilePath: "S/decoy", ContentHash: "other"}}))
	r := fullPayloadRequest()
	to, dest := copyDestination(t, c, "scoped")
	st, _, err := sqlite.BeginPayloadGenerationStore(t.Context(), r)
	checkContract(t, err)
	announced := c.primary.AnnounceWrite()
	defer announced()
	got, err := c.primary.CopyPayloadGenerationCooperatively(t.Context(), 0, to, "R")
	checkContract(t, err)
	want, err := sqlite.CopyPayloadGenerationCooperatively(t.Context(), 0, st, "R")
	checkContract(t, err)
	want.WALBytes = 0
	if got != want || got != (storage.GenerationCopyCounts{Nodes: 1, Edges: 1, Rows: 3}) {
		t.Fatalf("got %+v want %+v", got, want)
	}
	if dest.GetNode("S:b") != nil || len(dest.AllEdges()) != 1 || dest.AllEdges()[0].From != "R:a" {
		t.Fatal("source ownership lost")
	}
}
func TestGenerationCopiesRejectInvalidAndCancelledRequestsWithoutPayload(t *testing.T) {
	c := newCatalog(t)
	from, _ := copyDestination(t, c, "from")
	to, dest := copyDestination(t, c, "to")
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, test := range []struct {
		ctx      context.Context
		from, to int64
		repo     string
		whole    bool
		want     error
	}{
		{nil, from, to, "R", false, storage.ErrCatalogInvalidValue}, {cancelled, from, to, "R", false, context.Canceled},
		{t.Context(), from, 0, "R", false, storage.ErrCatalogInvalidValue}, {t.Context(), -1, to, "R", false, storage.ErrCatalogInvalidValue}, {t.Context(), from, from, "R", false, storage.ErrCatalogInvalidValue},
		{t.Context(), from, to, "", false, storage.ErrCatalogInvalidValue},
		{t.Context(), 9999, to, "R", false, storage.ErrCatalogNotFound},
		{t.Context(), from, 9999, "R", false, storage.ErrPayloadGenerationSealed}, {t.Context(), 0, to, "", true, storage.ErrCatalogInvalidValue},
	} {
		var err error
		if test.whole {
			_, err = c.primary.CopyGenerationPayloadWhole(test.ctx, test.from, test.to)
		} else {
			_, err = c.primary.CopyPayloadGenerationCooperatively(test.ctx, test.from, test.to, test.repo)
		}
		if !errors.Is(err, test.want) {
			t.Fatalf("%+v got %v", test, err)
		}
		if dest.NodeCount() != 0 || dest.EdgeCount() != 0 || len(sidecarSnapshot(t, dest)) != 0 {
			t.Fatal("refusal wrote payload")
		}
	}

	var nilStore *store
	if _, err := nilStore.CopyGenerationPayloadWhole(t.Context(), from, to); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	unbound := newBase(t)
	if _, err := unbound.CopyGenerationPayloadWhole(t.Context(), from, to); !errors.Is(err, storage.ErrCatalogInvalidValue) {
		t.Fatal(err)
	}
	checkContract(t, c.generations[from].attempt.payload.SetFileMetas("R", []graph.FileMetaRow{{FilePath: "R/a", ContentHash: "source"}}))
	checkContract(t, dest.SetFileMetas("R", []graph.FileMetaRow{{FilePath: "R/a", ContentHash: "destination"}}))
	before := sidecarSnapshot(t, dest)
	if _, err := c.primary.CopyGenerationPayloadWhole(t.Context(), from, to); !errors.Is(err, storage.ErrGenerationBulkLoadPopulated) {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, sidecarSnapshot(t, dest)) {
		t.Fatal("metadata collision partially overwrote destination")
	}
}

func TestCooperativeCopyYieldsToRealQueuedWriterBeforeCommit(t *testing.T) {
	c := newCatalog(t)
	to, dest := copyDestination(t, c, "to")
	c.primary.AddNode(&graph.Node{ID: "R:a", RepoPrefix: "R"})
	// Destination admission is inside the held owner gate. Stop there until a
	// real payload writer queues, without timer-based ordering or fake demand.
	original := dest.admit
	entered := make(chan struct{})
	resume := make(chan struct{})
	dest.admit = func() error {
		close(entered)
		select {
		case <-resume:
		case <-time.After(3 * time.Second):
			return errors.New("test admission deadline")
		}
		return original()
	}
	copied := make(chan error, 1)
	go func() { _, err := c.primary.CopyPayloadGenerationCooperatively(t.Context(), 0, to, "R"); copied <- err }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("copy did not enter")
	}
	written := make(chan error, 1)
	go func() { written <- c.primary.AddBatchChecked([]*graph.Node{{ID: "R:writer", RepoPrefix: "R"}}, nil) }()
	deadline := time.Now().Add(3 * time.Second)
	for c.identity.writeMu.waiters.Load() == 0 && time.Now().Before(deadline) {
		runtime.Gosched()
	}
	queued := c.identity.writeMu.waiters.Load() > 0
	close(resume)
	select {
	case err := <-copied:
		if !errors.Is(err, storage.ErrGenerationCopyYielded) {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("copy did not finish")
	}
	select {
	case err := <-written:
		checkContract(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("writer did not finish")
	}
	if !queued || dest.NodeCount() != 0 || len(sidecarSnapshot(t, dest)) != 0 {
		t.Fatal("copy did not roll back")
	}
	dest.admit = original
}

func TestGenerationCopyRejectsNodeOnlyPopulatedDestination(t *testing.T) {
	c := newCatalog(t)
	from, source := copyDestination(t, c, "source")
	source.AddNode(&graph.Node{ID: "R:a", RepoPrefix: "R"})
	to, dest := copyDestination(t, c, "destination")
	dest.AddNode(&graph.Node{ID: "R:b", RepoPrefix: "R"})
	if _, err := c.primary.CopyGenerationPayloadWhole(t.Context(), from, to); !errors.Is(err, storage.ErrGenerationBulkLoadPopulated) {
		t.Fatal(err)
	}
	if dest.GetNode("R:a") != nil || dest.NodeCount() != 1 {
		t.Fatal("populated copy changed payload")
	}
}

type nativeGenerationPayloadConsumer interface {
	EvictFiles(filePaths []string) (nodesRemoved, edgesRemoved int)
	DeleteFileMetasByFiles(repoPrefix string, files []string) error
	EndGenerationBulkLoad() error
	BeginGenerationBulkLoad(generationID int64) (bool, error)
	SharesSymbolSearchCore(other any) bool
	EdgeSourceMasksContext(ctx context.Context) ([]storage.EdgeSourceMask, error)
	OpenContractCoreWindows(repo string) []storage.ContractCoreWindow
	ViewGenerationRecord(context.Context, int64) (storage.ViewGeneration, bool, error)
	CaptureContractPublicationSourceStore(ctx context.Context, expected graph.ContractInputState, witnesses []graph.ContractInputWitness) (graph.Store, error)
	ContractReceiptEvents() (uint64, <-chan struct{})
	ContractCoreWindowLastClose(repo, checkout, path string, before time.Time) (storage.ContractCoreWindowClose, bool)
	ContractCoreWindowClosedAt(repo, checkout, path string, seq uint64) (time.Time, bool)
	AcceptContractInputMutationWithBaselineContext(ctx context.Context, expected graph.ContractInputState, baseline graph.ContractBoundaryReceiptBaseline) error
	GetContractAttachmentContext(ctx context.Context, key graph.ContractAttachmentKey) (*graph.ContractAttachment, error)
	PublishContractAttachmentsWithInputsContext(ctx context.Context, targets []storage.ContractAttachmentPublishTarget, publishedAt int64) ([]storage.ContractAttachmentPublication, error)
	SetSymbolFTSNormalization(repoPrefix, mode string) error
	SetProducerState(row storage.ProducerCompleteness) error
	DerivationStamps(ctx context.Context) (map[string]int, error)
	AllEdgesLight(kinds ...graph.EdgeKind) []*graph.Edge
	AllNodesLight() []*graph.Node
	BatchUpsertSymbolFTS(items []graph.SymbolFTSItem) error
	BulkSetCloneCorpus(repoPrefix string, rows []graph.CloneCorpusRow) error
	CloneCorpusPage(repoPrefix, afterNodeID string, limit int) ([]graph.CloneCorpusRow, error)
	FileMetasForRepo(repoPrefix string) ([]graph.FileMetaRow, error)
	GetRepoNodesLight(repoPrefix string) []*graph.Node
	LoadRefFactsByFiles(repoPrefix string, files []string) ([]graph.RefFact, error)
	LoadRefFactsByTargets(repoPrefix string, targetIDs []string) (map[string][]graph.RefFact, error)
	ScanRepoMemoryEstimates(ctx context.Context) (map[string]graph.RepoMemoryEstimate, error)
	graph.Store
	nativeContractCoreConsumer
	AddBatchChecked(nodes []*graph.Node, edges []*graph.Edge) error
	CaptureContractProjectionClock(ctx context.Context) (storage.ContractProjectionCursor, error)
	ContractBoundaryReceiptBaselineContext(ctx context.Context, repo, actor string) (*graph.ContractBoundaryReceiptBaseline, error)
	ContractBoundaryReceiptContext(ctx context.Context, repo, actor, file string) (*graph.ContractBoundaryReceipt, bool, error)
	ContractBoundaryReceiptStampsContext(ctx context.Context, repo, actor string, paths []string) (map[string]storage.ContractBoundaryReceiptStamp, error)
	ContractInputStatesForRepoContext(ctx context.Context, repo string) ([]graph.ContractInputState, error)
	ContractProjectionFootprintContext(ctx context.Context, budgetBytes int64) (storage.ContractProjectionFootprint, error)
	ContractReceiptWriteSample(repo string) (begun, done uint64)
	ContractReceiptWriteStates(repo, checkout string, paths []string) map[string]storage.ContractReceiptWriteState
	ContractSeedEdgesContext(ctx context.Context, repo string) ([]*graph.Edge, error)
	ContractSeedNodesContext(ctx context.Context, repo string) ([]*graph.Node, error)
	FileMasksContext(ctx context.Context) ([]storage.FileMask, error)
	FileMasksForContext(ctx context.Context, repo string, paths []string) ([]storage.FileMask, error)
	FileMetasForRepoContext(ctx context.Context, repoPrefix string) ([]graph.FileMetaRow, error)
	GetRepoIndexState(repoPrefix string) (graph.RepoIndexState, bool, error)
	InputManifest(ctx context.Context) (storage.InputManifestMeta, []storage.InputManifestEntry, bool, error)
	IsNilGenerationHandle() bool
	NodeIdentityMasksContext(ctx context.Context) ([]storage.NodeIdentityMask, error)
	PayloadInputRevision() storage.PayloadInputRevision
	PayloadInputRevisionContext(ctx context.Context) (storage.PayloadInputRevision, error)
	ProducerStates() ([]storage.ProducerCompleteness, error)
	PublishedRepoLanguageCountsContext(ctx context.Context, repoPrefix string) (map[string]int, error)
	RemoveEdgesExact(edges []*graph.Edge) int
	RepoLanguageCountsContext(ctx context.Context, repoPrefixes []string) (map[string]map[string]int, error)
	SetEdgeSourceMasks(masks []storage.EdgeSourceMask) error
	SetFileMasks(masks []storage.FileMask) error
	SetNodeIdentityReplacements(nodeIDs []string) error
	SetNodeTombstones(nodeIDs []string) error
	SetProducerStates(rows []storage.ProducerCompleteness) error
	SetRepoIndexState(st graph.RepoIndexState) error
	SymbolSearchCoreKey() any
	VisitContractBoundaryReceiptsContext(ctx context.Context, repo, actor string, files []string, visit func(graph.ContractBoundaryReceipt) error) error
	WALWriteMark() storage.WALWriteMark
	WriteDerivationStamps(ctx context.Context, stamps map[string]int) error
	WriteInputManifest(ctx context.Context, meta storage.InputManifestMeta, entries []storage.InputManifestEntry) error
	WriteMark() storage.VFSIOMark
}
type nativeContractCoreConsumer interface {
	PendingContractWorkForScopeContext(ctx context.Context, repo, checkout string) ([]graph.ContractWork, error)
	AcceptContractBoundaryReceiptsContext(ctx context.Context, expected []graph.ContractBoundaryReceipt) error
	AcceptContractInputMutationWithReceiptsContext(ctx context.Context, expected graph.ContractInputState, receipts []graph.ContractBoundaryReceipt) error
	BeginContractInputMutationContext(ctx context.Context, expected *graph.ContractInputState, next graph.ContractInputState, work []graph.ContractWork) error
	BeginContractInputMutationWithReceiptsContext(ctx context.Context, expected *graph.ContractInputState, next graph.ContractInputState, work []graph.ContractWork, receipts []graph.ContractBoundaryReceipt) error
	ContractBoundaryReceiptForVersionContext(ctx context.Context, repo, actor, file, version string) (*graph.ContractBoundaryReceipt, bool, error)
	ContractBoundaryReceiptsForLookupKeysContext(ctx context.Context, keys []string, limit int) ([]graph.ContractBoundaryReceipt, error)
	ContractBoundaryReceiptsForPathsContext(ctx context.Context, repo, actor string, paths []string) (map[string]*graph.ContractBoundaryReceipt, error)
	ContractCoreWindowGaps(repo string, paths []string, since time.Time) []storage.ContractCoreWindowGap
	ContractInputStateContext(ctx context.Context, repo, checkout string) (graph.ContractInputState, bool, error)
	ContractReceiptWriteSeqs(repo, checkout string, paths []string) map[string]uint64
	EndContractCoreWrites(repo, checkout string, seqs map[string]uint64)
	OrphanContractCoreWrites(repo, checkout string, seqs map[string]uint64)
	RestartContractFullRootCensusContext(ctx context.Context, expected, next graph.ContractInputState, work []graph.ContractWork) error
	SetContractBoundaryReceiptBaselineContext(ctx context.Context, row graph.ContractBoundaryReceiptBaseline) error
	SetContractBoundaryReceiptsContext(ctx context.Context, rows []graph.ContractBoundaryReceipt) error
	SetContractBoundaryReceiptsWithSourcesContext(ctx context.Context, rows []graph.ContractBoundaryReceipt, sources []graph.ContractBoundaryReceiptSource) error
	SetContractInputStateWithWorkContext(ctx context.Context, expected *graph.ContractInputState, next graph.ContractInputState, work []graph.ContractWork) error
	SetContractInputStateWithWorkReceiptsAndSourcesContext(ctx context.Context, expected *graph.ContractInputState, next graph.ContractInputState, work []graph.ContractWork, receipts []graph.ContractBoundaryReceipt, sources []graph.ContractBoundaryReceiptSource) error
	SettleContractReceiptWrites(repo, checkout string, seqs map[string]uint64)
	ViewGeneration() int64
}

var _ nativeGenerationPayloadConsumer = (*store)(nil)

func TestGenerationCopyRejectsMalformedSidecarKeys(t *testing.T) {
	for _, key := range [][]byte{sidecarKey(fileMetaNS), sidecarKey(contractReceiptKeyNS, "kind", "key")} {
		if _, _, err := copySidecarScope(key, []byte(`{}`), "R"); err == nil {
			t.Fatal("malformed key accepted", key)
		}
	}
}
func TestCooperativeCopyCountsContractMembershipsLikeSQLite(t *testing.T) {
	c := newCatalog(t)
	sqlite, err := store_sqlite.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	checkContract(t, err)
	t.Cleanup(func() { checkContract(t, sqlite.Close()) })
	from, source := copyDestination(t, c, "ledger-source")
	sfrom, ssh, err := sqlite.BeginPayloadGenerationStore(t.Context(), fullPayloadRequest())
	checkContract(t, err)
	type ledger interface {
		SetContractInputStateWithWorkAndReceiptsContext(context.Context, *graph.ContractInputState, graph.ContractInputState, []graph.ContractWork, []graph.ContractBoundaryReceipt) error
		SetContractBoundaryReceiptBaselineContext(context.Context, graph.ContractBoundaryReceiptBaseline) error
		SetContractState(graph.ContractState) error
	}
	for _, s := range []ledger{source, ssh.(*store_sqlite.Store)} {
		state := graph.ContractInputState{RepoPrefix: "R", CheckoutID: "actor", InputVersion: "input-v1", InputFingerprint: "copy", Accepted: true}
		work := workFixture("debt-copy")
		work.CheckoutID = "actor"
		row := receiptFixture("nested/a.go", "copy")
		row.CheckoutID = "actor"
		row.Accepted = true
		checkContract(t, s.SetContractInputStateWithWorkAndReceiptsContext(t.Context(), nil, state, []graph.ContractWork{work}, []graph.ContractBoundaryReceipt{row}))
		checkContract(t, s.SetContractBoundaryReceiptBaselineContext(t.Context(), graph.ContractBoundaryReceiptBaseline{RepoPrefix: "R", CheckoutID: "actor", Version: "boundary-v1", Fingerprint: "complete-copy"}))
		checkContract(t, s.SetContractState(graph.ContractState{RepoPrefix: "R", IndexedSHA: "copy", CompletedAt: 123}))
	}
	to, dest := copyDestination(t, c, "ledger-copy")
	sid, _, err := sqlite.BeginPayloadGenerationStore(t.Context(), storage.PayloadGenerationRequest{OwnerKind: "dedicated_graph", GenerationKind: "dedicated", LayerID: "copy-target"})
	checkContract(t, err)
	got, err := c.primary.CopyPayloadGenerationCooperatively(t.Context(), from, to, "R")
	checkContract(t, err)
	want, err := sqlite.CopyPayloadGenerationCooperatively(t.Context(), sfrom, sid, "R")
	checkContract(t, err)
	want.WALBytes = 0
	if got != want {
		t.Fatalf("got %+v want %+v", got, want)
	}
	if !reflect.DeepEqual(sidecarSnapshot(t, source), sidecarSnapshot(t, dest)) {
		t.Fatal("contract metadata changed during copy")
	}
}

func TestPayloadBeforeCommitCancellationRollsBackWholeBatch(t *testing.T) {
	s := newBase(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	before := s.MutationRevision()
	err := s.write(func(w *baseWrite) error {
		if err := w.putNode(&graph.Node{ID: "R:a", RepoPrefix: "R"}); err != nil {
			return err
		}
		w.beforeCommit = func() error { cancel(); return &rejectedWrite{ctx.Err()} }
		return nil
	})
	if !errors.Is(err, context.Canceled) || s.NodeCount() != 0 || s.MutationRevision() != before || s.Err() != nil {
		t.Fatal(err, s.NodeCount(), s.MutationRevision(), s.Err())
	}
}
