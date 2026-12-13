package indexer

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	sitter "github.com/zzet/gortex/internal/parser/tsitter"
	"github.com/zzet/gortex/internal/parser/tsitter/tsx"
	"github.com/zzet/gortex/internal/parser/tsitter/typescript"
	"github.com/zzet/gortex/internal/progress"
	"go.uber.org/zap"
)

const tsCapturePilotManifestSHA = "66a68a5eb8cadde3353e85791ae1dbf33b750fa1e55331ae3cb0fc443b87e3f0"
const tsCaptureSelector = "^TestTypeScriptImplementsCapture$"

//go:embed testdata/typescript-implements/pilot-manifest.json
var tsCapturePilotManifest []byte

//go:embed testdata/typescript-implements/fixture-manifest.json
var tsCaptureFixtureManifest []byte

type tsCaptureManifest struct {
	Corpus string            `json:"corpus"`
	Commit string            `json:"commit,omitempty"`
	Tree   string            `json:"tree,omitempty"`
	Count  int               `json:"file_count"`
	Files  map[string]string `json:"files"`
}

type tsCaptureFile struct {
	Path     string `json:"path"`
	Language string `json:"language"`
	SHA256   string `json:"sha256"`
}

type tsCaptureNode struct {
	ID        string         `json:"id"`
	Repo      string         `json:"repo"`
	Path      string         `json:"file"`
	Name      string         `json:"name"`
	Kind      graph.NodeKind `json:"kind"`
	Language  string         `json:"language"`
	Flavor    string         `json:"flavor,omitempty"`
	Line      int            `json:"line"`
	EndLine   int            `json:"end_line"`
	Column    int            `json:"column"`
	EndColumn int            `json:"end_column"`
}

func tsCaptureEndpoint(n *graph.Node) *tsCaptureNode {
	if n == nil {
		return nil
	}
	flavor, _ := n.Meta["type_flavor"].(string)
	return &tsCaptureNode{n.ID, n.RepoPrefix, n.FilePath, n.Name, n.Kind, n.Language, flavor,
		n.StartLine, n.EndLine, n.StartColumn, n.EndColumn}
}

type tsCaptureEdge struct {
	*graph.Edge
	Meta           map[string]any `json:"meta"`
	ConfidenceBits string         `json:"confidence_bits"`
}

func tsCaptureFullEdge(e *graph.Edge) tsCaptureEdge {
	return tsCaptureEdge{e, e.Meta, fmt.Sprintf("%016x", math.Float64bits(e.Confidence))}
}

type tsCaptureRows struct {
	Nodes map[string]*tsCaptureNode `json:"endpoints"`
	Edges []tsCaptureEdge           `json:"rows"`
}

type tsCaptureCut struct {
	Name        string                               `json:"name"`
	Witness     *store_pebble.Witness                `json:"witness,omitempty"`
	Publication *store_pebble.LocalPublicationRecord `json:"publication,omitempty"`
	Files       []tsCaptureFile                      `json:"files"`
	Implements  tsCaptureRows                        `json:"implements"`
}

type tsCaptureDecl struct {
	File      string   `json:"file"`
	Name      string   `json:"name"`
	Kind      string   `json:"kind"`
	Start     uint32   `json:"start"`
	End       uint32   `json:"end"`
	NameStart uint32   `json:"name_start"`
	Line      uint32   `json:"line"`
	EndLine   uint32   `json:"end_line"`
	Methods   []string `json:"methods"`
}

type tsCaptureInputs struct {
	Boundary   string                              `json:"boundary"`
	Projection string                              `json:"projection"`
	Owners     map[string]*tsCaptureNode           `json:"owners"`
	Interfaces map[string][]string                 `json:"interface_methods"`
	Methods    map[string][]graph.MemberMethodInfo `json:"member_methods"`
	Existing   tsCaptureRows                       `json:"existing_implements"`
	Membership []tsCaptureEdge                     `json:"membership"`
}

type tsCaptureOffer struct {
	File     string           `json:"file"`
	Language string           `json:"language"`
	SHA256   string           `json:"receipt_sha256"`
	Nodes    []*tsCaptureNode `json:"nodes"`
	Edges    []tsCaptureEdge  `json:"edges"`
}

type tsCaptureArgs struct {
	root, output string
	fixture      bool
}

// A nil result without an error means the capture was not requested.
func tsCaptureLookupArgs() (*tsCaptureArgs, error) {
	root, hasRoot := os.LookupEnv("GORTEX_TS_CAPTURE_ROOT")
	output, hasOutput := os.LookupEnv("GORTEX_TS_CAPTURE_OUT")
	mode, hasMode := os.LookupEnv("GORTEX_TS_CAPTURE_FIXTURE")
	if !hasRoot && !hasOutput && !hasMode {
		return nil, nil
	}
	if !filepath.IsAbs(root) {
		return nil, fmt.Errorf("GORTEX_TS_CAPTURE_ROOT must be an absolute directory")
	}
	if !filepath.IsAbs(output) {
		return nil, fmt.Errorf("GORTEX_TS_CAPTURE_OUT must be an absolute empty directory")
	}
	if hasMode && mode != "1" {
		return nil, fmt.Errorf("GORTEX_TS_CAPTURE_FIXTURE must be 1, got %q", mode)
	}
	return &tsCaptureArgs{root: root, output: output, fixture: hasMode}, nil
}

func tsCaptureCheckPilotManifest(body []byte) error {
	if got := tsCaptureSHA(body); got != tsCapturePilotManifestSHA {
		return fmt.Errorf("pilot manifest digest mismatch: got %s, want %s", got, tsCapturePilotManifestSHA)
	}
	return nil
}

func tsCaptureCheckOutput(output string) error {
	entries, err := os.ReadDir(output)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("capture output must be empty")
	}
	return nil
}

type tsCaptureTiming struct {
	NativeIndexAndDrainSeconds float64 `json:"native_index_and_drain_seconds"`
	RebuildSelectedSeconds     float64 `json:"rebuild_selected_seconds"`
	RebuildReopenReadSeconds   float64 `json:"rebuild_reopen_read_seconds"`
}

type tsCaptureCode string

type tsCaptureStep string

const (
	captureSetup    tsCaptureStep = "setup"
	captureNative   tsCaptureStep = "native_index_and_drain"
	captureSelected tsCaptureStep = "rebuild_selected"
	captureReopened tsCaptureStep = "rebuild_reopen_read"
	captureOffers   tsCaptureStep = "parse_offers"
	captureOutput   tsCaptureStep = "output"
	captureCleanup  tsCaptureStep = "cleanup"
)

type tsCaptureRun struct {
	start   time.Time
	step    tsCaptureStep
	fatal   func(...any)
	refused bool
}

func tsCaptureSeconds(d time.Duration) float64 {
	// Keep six-place rounding below the five-digit protocol limit.
	return min(max(d.Seconds(), 0), 99999.999999)
}

func (r *tsCaptureRun) check(ok bool, code tsCaptureCode) {
	if ok || r.refused {
		return
	}
	r.refused = true
	r.fatal(fmt.Sprintf("AC106-REFUSE %s step=%s elapsed=%.6f", code, r.step, tsCaptureSeconds(time.Since(r.start))))
}

func (r *tsCaptureRun) part(t *testing.T, started time.Time) float64 {
	seconds := tsCaptureSeconds(time.Since(started))
	t.Log(tsCapturePartLine(r.step, seconds))
	return seconds
}

func tsCapturePartLine(step tsCaptureStep, seconds float64) string {
	return fmt.Sprintf("AC106-PART %s seconds=%.6f", step, seconds)
}

func (r *tsCaptureRun) tempDir(parent string) string {
	dir, err := os.MkdirTemp(parent, "ts-capture-")
	r.check(err == nil, "scratch_directory")
	return dir
}

func (r *tsCaptureRun) setenv(t *testing.T, key, value string) {
	previous, present := os.LookupEnv(key)
	r.check(os.Setenv(key, value) == nil, "environment_set")
	t.Cleanup(func() {
		r.step = captureCleanup
		var err error
		if present {
			err = os.Setenv(key, previous)
		} else {
			err = os.Unsetenv(key)
		}
		r.check(err == nil, "environment_restore")
	})
}

func (timing tsCaptureTiming) line() string {
	return fmt.Sprintf("capture timing: native_index_and_drain_seconds=%.6f rebuild_selected_seconds=%.6f rebuild_reopen_read_seconds=%.6f",
		timing.NativeIndexAndDrainSeconds, timing.RebuildSelectedSeconds, timing.RebuildReopenReadSeconds)
}

func TestTypeScriptImplementsCapture(t *testing.T) {
	run := &tsCaptureRun{start: time.Now(), step: captureSetup, fatal: t.Fatal}
	args, err := tsCaptureLookupArgs()
	run.check(err == nil, "invalid_arguments")
	if args == nil {
		t.Skip("capture inputs not supplied")
	}
	manifestBytes := tsCapturePilotManifest
	if args.fixture {
		manifestBytes = tsCaptureFixtureManifest
	} else {
		run.check(tsCaptureCheckPilotManifest(manifestBytes) == nil, "pilot_manifest_digest")
	}
	tsCapture(t, run, args, manifestBytes)
}

func tsCapture(t *testing.T, run *tsCaptureRun, args *tsCaptureArgs, manifestBytes []byte) {
	var manifest tsCaptureManifest
	run.check(json.Unmarshal(manifestBytes, &manifest) == nil, "manifest_decode")
	run.check(len(manifest.Files) > 0 && len(manifest.Files) == manifest.Count, "manifest_count")
	run.check(tsCaptureCheckOutput(args.output) == nil, "output_directory")

	// Keep Git membership during capture. The verified input checkout is read-only.
	scratch := run.tempDir("")
	defer func() {
		run.step = captureCleanup
		run.check(os.RemoveAll(scratch) == nil, "scratch_cleanup")
	}()
	corpus, err := filepath.EvalSymlinks(args.root)
	run.check(err == nil, "source_open")
	marker, err := os.Lstat(filepath.Join(corpus, ".git"))
	run.check(err == nil && marker.IsDir(), "corpus_git_directory")
	src, err := source.NewFilesystemSource(corpus)
	run.check(err == nil, "source_open")
	defer func() {
		run.step = captureCleanup
		run.check(src.Close() == nil, "source_close")
	}()
	files, err := tsCaptureCopyCorpus(corpus, "", manifest)
	run.check(err == nil, "corpus_copy")
	decls := tsCaptureDeclarations(run, files)
	run.setenv(t, "GORTEX_TEST_REBUILD_BUILD_CHILD", "1")
	run.setenv(t, "GORTEX_TEST_REBUILD_BUILD_STARTED", "")
	run.check(os.Getenv("GORTEX_SYNTH_EXTERNAL_CALLS") == "" &&
		os.Getenv("GORTEX_RESOLVE_FROM_RECONCILE") == "" &&
		os.Getenv("GORTEX_INDEX_WORKERS") == "", "nondefault_environment")
	parseDir := filepath.Join(filepath.Dir(corpus), "capture-parse")
	run.check(os.Mkdir(parseDir, 0o700) == nil, "parse_directory_create")
	defer func() {
		run.step = captureCleanup
		run.check(os.RemoveAll(parseDir) == nil, "scratch_cleanup")
	}()
	cfg, err := tsCaptureIndexConfig(corpus, scratch)
	run.check(err == nil, "index_config")
	var timing tsCaptureTiming
	run.step = captureNative
	native, nativeInputs := tsCaptureNative(t, run, scratch, corpus, cfg, manifest, files, &timing)
	selected, reopened, first, selectedInputs, offers, request := tsCaptureRebuild(t, run, scratch, parseDir, src, cfg, manifest, files, &timing)
	run.step = captureOutput
	t.Log(timing.line())
	exe, err := os.Executable()
	run.check(err == nil, "binary_path")
	digest := tsCaptureBinarySHA(run, exe)
	run.check(reflect.DeepEqual(selected.Witness, reopened.Witness) &&
		reflect.DeepEqual(selected.Publication, reopened.Publication) &&
		slices.Equal(selected.Files, reopened.Files) &&
		reflect.DeepEqual(selected.Implements, reopened.Implements), "reopened_cut_mismatch")
	receipt := struct {
		Schema          string                   `json:"schema"`
		Manifest        tsCaptureManifest        `json:"manifest"`
		ManifestSHA     string                   `json:"manifest_sha256"`
		Binary          string                   `json:"binary_sha256"`
		Go              string                   `json:"go"`
		Platform        string                   `json:"platform"`
		Selector        string                   `json:"selector"`
		Config          config.IndexConfig       `json:"index_config"`
		Declarations    []tsCaptureDecl          `json:"declarations"`
		Cuts            []tsCaptureCut           `json:"cuts"`
		NativeInputs    tsCaptureInputs          `json:"native_inputs"`
		RebuildFirst    tsCaptureInputs          `json:"rebuild_file_graph_inputs"`
		RebuildSelected tsCaptureInputs          `json:"rebuild_selected_inputs"`
		RebuildOffers   []tsCaptureOffer         `json:"rebuild_parse_offers"`
		RebuildRequest  tsCaptureRequestEvidence `json:"rebuild_request"`
		Timing          tsCaptureTiming          `json:"timing"`
	}{"typescript-implements-capture/v1", manifest, tsCaptureSHA(manifestBytes), digest, runtime.Version(),
		runtime.GOOS + "/" + runtime.GOARCH, tsCaptureSelector, cfg, decls, []tsCaptureCut{native, selected, reopened},
		nativeInputs, first, selectedInputs, offers, request, timing}
	f, err := os.OpenFile(filepath.Join(args.output, "capture.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	run.check(err == nil, "capture_output_open")
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	writeErr := enc.Encode(receipt)
	closeErr := f.Close()
	run.check(writeErr == nil && closeErr == nil, "capture_output_write")
}

func tsCaptureSHA(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

func tsCaptureBinarySHA(run *tsCaptureRun, path string) string {
	f, err := os.Open(path)
	run.check(err == nil, "binary_open")
	h := sha256.New()
	_, readErr := io.Copy(h, f)
	closeErr := f.Close()
	run.check(readErr == nil && closeErr == nil, "binary_read")
	return fmt.Sprintf("%x", h.Sum(nil))
}

func tsCaptureCopyCorpus(root, dest string, manifest tsCaptureManifest) (map[string][]byte, error) {
	files := make(map[string][]byte, manifest.Count)
	err := fs.WalkDir(os.DirFS(root), ".", func(path string, d fs.DirEntry, err error) error {
		if err == nil && dest == "" && path == ".git" && d.IsDir() {
			return fs.SkipDir
		}
		if err != nil || d.IsDir() {
			return err
		}
		expected, ok := manifest.Files[path]
		if !ok || !d.Type().IsRegular() {
			return fmt.Errorf("unexpected source path %q", path)
		}
		body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
		if err != nil {
			return err
		}
		if tsCaptureSHA(body) != expected {
			return fmt.Errorf("source digest mismatch: %s", path)
		}
		files[path] = body
		if dest == "" {
			return nil
		}
		name := filepath.Join(dest, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			return err
		}
		return os.WriteFile(name, body, 0o600)
	})
	if err != nil {
		return nil, err
	}
	if len(files) != manifest.Count {
		return nil, fmt.Errorf("source manifest incomplete: read %d files, want %d", len(files), manifest.Count)
	}
	return files, nil
}

type tsCaptureProgress func(string)

func (report tsCaptureProgress) Report(stage string, _, _ int) { report(stage) }

func tsCaptureNative(t *testing.T, run *tsCaptureRun, scratch, root string, cfg config.IndexConfig, manifest tsCaptureManifest, files map[string][]byte, timing *tsCaptureTiming) (tsCaptureCut, tsCaptureInputs) {
	store, err := store_sqlite.Open(filepath.Join(scratch, "native.sqlite"))
	run.check(err == nil, "native_store_open")
	defer func() { run.check(store.Close() == nil, "native_store_close") }()
	logger := zap.NewNop()
	// This standalone checkout keeps IDs comparable with the rebuild. It uses
	// New without the daemon's per-repo identity, runtime wiring, or providers.
	// The daemon builds its Native registry inline in shared_server.go; first-use
	// review must stop the run if those registrations differ from this helper.
	idx := New(store, newRebuildParserRegistry(cfg, logger), cfg, logger)
	defer idx.Close()
	run.check(idx.checkRebuildProvidersOff() == nil, "providers_enabled")
	var inputs tsCaptureInputs
	ctx := progress.WithReporter(t.Context(), tsCaptureProgress(func(stage string) {
		if stage != "inferring interfaces" {
			return
		}
		run.check(inputs.Boundary == "", "native_boundary_repeated")
		// The resolver reads the shadow until it has drained into SQLite.
		settled := idx.graph
		if compact, ok := settled.(graph.MemberMethodsByType); ok {
			inputs = tsCaptureProducerInputs(run, settled, "native-pre-inference", "compact", compact.MemberMethodsByType())
		} else {
			inputs = tsCaptureProducerInputs(run, settled, "native-pre-inference", "hydrated", tsCaptureJoinedMethods(settled))
		}
	}))
	start := time.Now()
	result, err := idx.IndexCtx(ctx, root)
	run.check(err == nil && result != nil, "native_index")
	run.check(inputs.Boundary != "", "native_boundary_missing")
	timing.NativeIndexAndDrainSeconds = run.part(t, start)
	census, err := store.FileMetasForRepoContext(ctx, idx.RepoPrefix())
	run.check(err == nil, "native_inventory")
	cut := tsCaptureCut{Name: "native", Implements: tsCaptureImplementsRows(run, store)}
	for _, item := range census {
		body, ok := files[item.FilePath]
		run.check(ok, "native_path")
		language, ok := idx.effectiveLanguage(item.FilePath, body)
		run.check(ok, "native_language")
		cut.Files = append(cut.Files, tsCaptureFile{item.FilePath, language, manifest.Files[item.FilePath]})
	}
	run.check(len(cut.Files) > 0, "native_empty")
	tsCaptureSortFiles(cut.Files)
	return cut, inputs
}

func tsCaptureImplementsRows(run *tsCaptureRun, r graph.Reader) tsCaptureRows {
	rows := tsCaptureRows{Nodes: map[string]*tsCaptureNode{}, Edges: []tsCaptureEdge{}}
	for edge := range r.EdgesByKind(graph.EdgeImplements) {
		rows.Edges = append(rows.Edges, tsCaptureFullEdge(edge))
		for _, id := range []string{edge.From, edge.To} {
			if _, known := rows.Nodes[id]; !known {
				rows.Nodes[id] = tsCaptureEndpoint(r.GetNode(id))
			}
		}
	}
	tsCaptureSortEdges(run, rows.Edges)
	return rows
}

func tsCaptureSortEdges(run *tsCaptureRun, edges []tsCaptureEdge) {
	slices.SortFunc(edges, func(a, b tsCaptureEdge) int {
		if k := strings.Compare(a.From, b.From); k != 0 {
			return k
		}
		if k := strings.Compare(a.To, b.To); k != 0 {
			return k
		}
		if k := strings.Compare(a.FilePath, b.FilePath); k != 0 {
			return k
		}
		if a.Line != b.Line {
			return a.Line - b.Line
		}
		aj, aErr := json.Marshal(a)
		bj, bErr := json.Marshal(b)
		run.check(aErr == nil && bErr == nil, "edge_encoding")
		return strings.Compare(string(aj), string(bj))
	})
}

func tsCaptureSortFiles(files []tsCaptureFile) {
	slices.SortFunc(files, func(a, b tsCaptureFile) int { return strings.Compare(a.Path, b.Path) })
}

func tsCaptureJoinedMethods(r graph.Reader) map[string][]graph.MemberMethodInfo {
	methods := map[string][]graph.MemberMethodInfo{}
	for e := range r.EdgesByKind(graph.EdgeMemberOf) {
		n := r.GetNode(e.From)
		if n == nil || n.Kind != graph.KindMethod {
			continue
		}
		methods[e.To] = append(methods[e.To], graph.MemberMethodInfo{
			MethodID: n.ID, Name: n.Name, FilePath: n.FilePath, StartLine: n.StartLine, RepoPrefix: n.RepoPrefix,
		})
	}
	return methods
}

func tsCaptureProducerInputs(run *tsCaptureRun, r graph.Reader, boundary, projection string, methods map[string][]graph.MemberMethodInfo) tsCaptureInputs {
	inputs := tsCaptureInputs{boundary, projection, map[string]*tsCaptureNode{}, map[string][]string{}, methods, tsCaptureImplementsRows(run, r), []tsCaptureEdge{}}
	for e := range r.EdgesByKind(graph.EdgeMemberOf) {
		inputs.Membership = append(inputs.Membership, tsCaptureFullEdge(e))
	}
	tsCaptureSortEdges(run, inputs.Membership)
	for iface := range r.NodesByKind(graph.KindInterface) {
		// Keep the source payload, not a fresh syntax projection.
		names := []string{}
		switch raw := iface.Meta["methods"].(type) {
		case []string:
			names = append(names, raw...)
		case []any:
			for _, item := range raw {
				if name, ok := item.(string); ok {
					names = append(names, name)
				}
			}
		}
		slices.Sort(names)
		inputs.Interfaces[iface.ID] = slices.Compact(names)
		inputs.Owners[iface.ID] = tsCaptureEndpoint(iface)
	}
	for owner, rows := range methods {
		inputs.Owners[owner] = tsCaptureEndpoint(r.GetNode(owner))
		slices.SortFunc(rows, func(a, b graph.MemberMethodInfo) int {
			if k := strings.Compare(a.MethodID, b.MethodID); k != 0 {
				return k
			}
			if k := strings.Compare(a.Name, b.Name); k != 0 {
				return k
			}
			if k := strings.Compare(a.FilePath, b.FilePath); k != 0 {
				return k
			}
			if k := strings.Compare(a.RepoPrefix, b.RepoPrefix); k != 0 {
				return k
			}
			return a.StartLine - b.StartLine
		})
	}
	return inputs
}

func tsCaptureIndexConfig(root, scratch string) (config.IndexConfig, error) {
	// Use the daemon's per-repo merge without importing machine-local settings.
	manager, err := config.NewConfigManager(filepath.Join(scratch, "capture-global.yaml"))
	if err != nil {
		return config.IndexConfig{}, err
	}
	if err := manager.Global().AddRepo(config.RepoEntry{Path: root, Name: "capture"}); err != nil {
		return config.IndexConfig{}, err
	}
	manager.LoadWorkspaceConfig("capture", root)
	cfg := manager.GetRepoConfig("capture").Index
	if raw, set := os.LookupEnv("GORTEX_TS_CAPTURE_WORKERS"); set {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || os.Getenv("CI") != "" || os.Getenv("GITHUB_ACTIONS") != "" {
			return config.IndexConfig{}, fmt.Errorf("invalid local capture worker override")
		}
		cfg.Workers = n
	}
	return cfg, nil
}

func tsCaptureRebuild(t *testing.T, run *tsCaptureRun, scratch, parseDir string, src *source.FilesystemSource, cfg config.IndexConfig, manifest tsCaptureManifest, files map[string][]byte, timing *tsCaptureTiming) (tsCaptureCut, tsCaptureCut, tsCaptureInputs, tsCaptureInputs, []tsCaptureOffer, tsCaptureRequestEvidence) {
	run.step = captureSelected
	ctx := t.Context()
	root := src.FrozenRoot().Name()
	logger := zap.NewNop()
	reg := newRebuildParserRegistry(cfg, logger)
	idx, flat, policy, base, err := newRebuildRouteCapture(root, cfg, logger, reg)
	run.check(err == nil, "rebuild_recipe")
	req := newRebuildRouteRequest(root, policy, base)
	incarnation := rebuildTestIncarnation
	headDir := filepath.Join(scratch, "head")
	exe, err := os.Executable()
	run.check(err == nil, "binary_path")
	var selected, reopened tsCaptureCut
	var first, selectedInputs tsCaptureInputs
	var stages []store_pebble.Stage
	var evidence tsCaptureRequestEvidence
	func() {
		start := time.Now()
		head, err := store_pebble.OpenHead(headDir, incarnation, req.Witness.Profile)
		run.check(err == nil, "rebuild_head_open")
		defer func() { run.check(head.Close() == nil, "rebuild_head_close") }()
		err = idx.captureRebuildCheckout(ctx, src, req, flat, true, run.tempDir(scratch), func(lease string, bound rebuildBuildRequest, inputs []rebuildInput) error {
			bound = completeRebuildRouteRequest(bound, inputs, incarnation, parseDir)
			evidence, err = tsCaptureBuildRequestEvidence(ctx, run, run.tempDir(scratch), bound, idx, inputs)
			run.check(err == nil, "rebuild_request_digest")
			return runRebuildBuildOffers(ctx, exe, []string{"-test.run=^TestRebuildBuildChildEntry$", "--"}, lease, headDir, bound, cfg, inputs,
				func(ctx context.Context, tables store_pebble.StageTables, retain, ack func() error) error {
					if err := retain(); err != nil {
						return err
					}
					if _, err := head.PublishStage(ctx, tables); err != nil {
						return err
					}
					stages = append(stages, tables.Witness.Stage)
					if tables.Witness.Stage == store_pebble.StageFileGraph {
						snap := head.OpenSnapshot()
						defer func() { run.check(snap.Close() == nil, "rebuild_snapshot_close") }()
						first = tsCaptureProducerInputs(run, snap, "rebuild-file-graph", "file-graph-raw", snap.MemberMethodsByType())
						if err := snap.ReadError(); err != nil {
							return err
						}
					}
					return ack()
				}, nil)
		})
		run.check(err == nil, "rebuild_worker")
		order := store_pebble.CoreStages()
		run.check(slices.Equal(order[:], stages), "rebuild_stages")
		selected, selectedInputs = tsCaptureRebuildCut(ctx, run, head, "rebuild-selected", manifest, files, true)
		timing.RebuildSelectedSeconds = run.part(t, start)
	}()
	run.step = captureReopened
	func() {
		start := time.Now()
		head, err := store_pebble.OpenHead(headDir, incarnation, req.Witness.Profile)
		run.check(err == nil, "rebuild_head_open")
		defer func() { run.check(head.Close() == nil, "rebuild_head_close") }()
		reopened, _ = tsCaptureRebuildCut(ctx, run, head, "rebuild-reopened", manifest, files, false)
		timing.RebuildReopenReadSeconds = run.part(t, start)
	}()
	run.step = captureOffers
	offers := tsCaptureParseOffers(run, rebuildParseStore{dir: parseDir, limit: req.ParseLimit})
	return selected, reopened, first, selectedInputs, offers, evidence
}

func tsCaptureRebuildCut(ctx context.Context, run *tsCaptureRun, head *store_pebble.Head, name string, manifest tsCaptureManifest, files map[string][]byte, inputs bool) (tsCaptureCut, tsCaptureInputs) {
	w, publication, err := head.ReconcilePublication(nil)
	run.check(err == nil, "rebuild_publication")
	s := head.OpenSnapshot()
	defer func() { run.check(s.Close() == nil, "rebuild_snapshot_close") }()
	pinned, err := s.Publication()
	run.check(err == nil && reflect.DeepEqual(w, pinned) && w.Profile == store_pebble.FullProfile, "rebuild_witness")
	run.check(s.RequireStage(store_pebble.StageSearch) == nil, "rebuild_search_missing")
	run.check(w.RequireRelationCoverage([]string{"typescript"}) == nil, "rebuild_relation_coverage")
	cut := tsCaptureCut{Name: name, Witness: &w, Publication: &publication, Implements: tsCaptureImplementsRows(run, s)}
	seen := map[string]bool{}
	err = s.ManifestFiles(ctx, func(f store_pebble.ManifestFile) error {
		b, ok := files[f.Path]
		if !ok || seen[f.Path] || f.Kind != 'f' || f.Size != int64(len(b)) || f.Content != store_pebble.HeadDigest(blake3.Sum256(b)) || f.Language == "" {
			return fmt.Errorf("invalid rebuild manifest file %q", f.Path)
		}
		seen[f.Path] = true
		cut.Files = append(cut.Files, tsCaptureFile{f.Path, f.Language, manifest.Files[f.Path]})
		return nil
	})
	run.check(err == nil && len(cut.Files) > 0, "rebuild_inventory")
	tsCaptureSortFiles(cut.Files)
	var tsPaths []string
	for _, item := range cut.Files {
		if item.Language == "typescript" {
			tsPaths = append(tsPaths, item.Path)
		}
	}
	run.check(len(tsPaths) > 0, "rebuild_typescript_missing")
	run.check(s.RequireRelationCoverageContext(ctx, []string{"typescript"}, tsPaths) == nil, "rebuild_file_coverage")
	var observed tsCaptureInputs
	if inputs {
		observed = tsCaptureProducerInputs(run, s, "rebuild-selected-post-inference", "selected-compact", s.MemberMethodsByType())
	}
	run.check(s.ReadError() == nil, "rebuild_snapshot_read")
	return cut, observed
}

func tsCaptureParseOffers(run *tsCaptureRun, store rebuildParseStore) []tsCaptureOffer {
	entries, err := os.ReadDir(store.dir)
	run.check(err == nil && len(entries) > 0, "parse_offers_inventory")
	offers := make([]tsCaptureOffer, 0, len(entries))
	for _, entry := range entries {
		run.check(entry.Type().IsRegular(), "parse_offer_type")
		key, err := hex.DecodeString(entry.Name())
		run.check(err == nil && len(key) == len(rebuildDigest{}), "parse_offer_key")
		raw, err := store.read(rebuildDigest(key))
		run.check(err == nil, "parse_offer_read")
		facts, err := store_pebble.DecodeContractParseFactsBase(raw)
		run.check(err == nil, "parse_offer_decode")
		offer := tsCaptureOffer{File: facts.File.FilePath, Language: facts.EffectiveLanguage, SHA256: tsCaptureSHA(raw)}
		for _, n := range facts.Nodes {
			switch n.Kind {
			case graph.KindMethod, graph.KindType, graph.KindInterface:
				offer.Nodes = append(offer.Nodes, tsCaptureEndpoint(n))
			}
		}
		for _, e := range facts.Edges {
			if e.Kind == graph.EdgeImplements || e.Kind == graph.EdgeMemberOf {
				offer.Edges = append(offer.Edges, tsCaptureFullEdge(e))
			}
		}
		tsCaptureSortEdges(run, offer.Edges)
		offers = append(offers, offer)
	}
	slices.SortFunc(offers, func(a, b tsCaptureOffer) int {
		if k := strings.Compare(a.File, b.File); k != 0 {
			return k
		}
		return strings.Compare(a.SHA256, b.SHA256)
	})
	return offers
}

func tsCaptureDeclarations(run *tsCaptureRun, files map[string][]byte) []tsCaptureDecl {
	var decls []tsCaptureDecl
	for file, body := range files {
		grammar := typescript.GetLanguage()
		switch strings.ToLower(filepath.Ext(file)) {
		case ".ts", ".mts", ".cts":
		case ".tsx":
			grammar = tsx.GetLanguage()
		default:
			continue
		}
		tree, err := parser.ParseFile(body, grammar)
		run.check(err == nil, "declaration_parse")
		func() {
			defer tree.Close()
			var walk func(*sitter.Node, int)
			walk = func(node *sitter.Node, owner int) {
				kind := node.Type()
				name := node.ChildByFieldName("name")
				switch kind {
				case "class_declaration", "abstract_class_declaration", "interface_declaration":
					if kind != "interface_declaration" {
						owner = -1
					}
					if name != nil {
						d := tsCaptureDecl{file, name.Content(body), kind, node.StartByte(), node.EndByte(), name.StartByte(),
							node.StartPoint().Row + 1, node.EndPoint().Row + 1, []string{}}
						if kind == "interface_declaration" {
							b := node.ChildByFieldName("body")
							if b != nil {
								for j := range int(b.NamedChildCount()) {
									member := b.NamedChild(j)
									if k := member.Type(); k != "method_signature" && k != "property_signature" {
										continue
									}
									for i := range int(member.NamedChildCount()) {
										id := member.NamedChild(i)
										if id.Type() == "property_identifier" {
											d.Methods = append(d.Methods, id.Content(body))
											break
										}
									}
								}
							}
						} else {
							owner = len(decls)
						}
						decls = append(decls, d)
					}
				case "method_definition":
					if owner >= 0 && name != nil && name.Type() == "property_identifier" {
						decls[owner].Methods = append(decls[owner].Methods, name.Content(body))
					}
				}
				for j := range int(node.NamedChildCount()) {
					walk(node.NamedChild(j), owner)
				}
			}
			walk(tree.RootNode(), -1)
		}()
	}
	for i := range decls {
		slices.Sort(decls[i].Methods)
		decls[i].Methods = slices.Compact(decls[i].Methods)
	}
	slices.SortFunc(decls, func(a, b tsCaptureDecl) int {
		if k := strings.Compare(a.File, b.File); k != 0 {
			return k
		}
		return int(a.Start) - int(b.Start)
	})
	return decls
}
