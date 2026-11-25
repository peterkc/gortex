package indexer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
	"go.uber.org/zap"
)

type t202Result struct {
	Status         string                            `json:"status"`
	Error          string                            `json:"error,omitempty"`
	Corpus         string                            `json:"corpus"`
	Commit         string                            `json:"commit"`
	Exported       int                               `json:"exported"`
	ManifestSHA    string                            `json:"manifest_sha256"`
	ConfigSHA      string                            `json:"config_sha256"`
	IndexConfigSHA string                            `json:"index_config_sha256"`
	InputRoot      string                            `json:"b2_input_root"`
	FrozenInputs   string                            `json:"frozen_inputs"`
	Recipe         string                            `json:"recipe"`
	ProvidersOff   bool                              `json:"providers_off"`
	PathSHA        string                            `json:"path_set_sha256"`
	Admitted       uint64                            `json:"admitted"`
	SelectedFiles  uint64                            `json:"selected_files"`
	StageOffers    int                               `json:"stage_offers"`
	Report         resolver.RebuildMainRefusalReport `json:"report"`
}

func TestRebuildT202MainRefusalCorpus(t *testing.T) {
	r := t202Result{Corpus: os.Getenv("T202_CORPUS"), Status: "incomplete"}
	r.Report.TraceArm = os.Getenv("T202_V3_ARM")
	if r.Corpus == "" {
		t.Skip("requires the private D18 corpus inputs")
	}
	out := os.Getenv("T202_CENSUS_OUT")
	require.True(t, filepath.IsAbs(out) && filepath.Clean(out) == out, "invalid output path %q", out)
	// Reserve the output once. Later checkpoints replace only this run's
	// private file, never a prior run. Persist an incomplete envelope before
	// doing any expensive work, including freezing the corpus.
	require.NoError(t, r.reserveCheckpoint(out))
	var checkpointErr error
	switch os.Getenv("T202_MODE") {
	case "prefix":
		r.Report.PrefixPages = 100
	case "full":
		r.Report.ShadowC = r.Report.TraceArm == ""
		r.Report.FullTrace = r.Report.TraceArm != ""
		r.Report.MilestoneAt = 100
		r.Report.MilestoneCheck = verifyP0Page100
	default:
		t.Fatal("T202_MODE must be prefix or full")
	}
	link := rebuildTestLinkOptions(t)
	require.NoError(t, r.configureTrace(&link, os.Getenv("T202_TRACE_REFERENCE")))
	fullReference := os.Getenv("T202_FULL_REFERENCE")
	if r.Report.FullTrace {
		var err error
		r.Report.ExpectedRefusals, err = loadT202FullRefusals(fullReference)
		require.NoError(t, err)
	} else {
		require.Empty(t, fullReference, "full reference requires full v3 mode")
	}
	r.Report.Checkpoint = func(*resolver.RebuildMainRefusalReport) error {
		checkpointErr = r.writeCheckpoint(out)
		return checkpointErr
	}
	deadline, ok := t.Deadline()
	require.True(t, ok, "the corpus diagnostic requires a hard test timeout")
	// Leave time for cooperative cancellation, child reap and the terminal
	// checkpoint before the unchanged outer Go test alarm.
	ctx, cancel := context.WithDeadline(t.Context(), deadline.Add(-30*time.Second))
	defer cancel()
	t.Setenv("GORTEX_TEST_REBUILD_BUILD_CHILD", "1")
	runErr := r.run(ctx, t, os.Getenv("T202_CHECKOUT"), os.Getenv("T202_MANIFEST"), link)
	if runErr == nil {
		p := &r.Report
		if p.FullTrace {
			runErr = verifyT202V3Full(p)
		}
		if (p.PrefixPages == 100 && (!p.PrefixSuccess || p.Complete || p.TotalPending != nil || p.PagesApplied != 100)) ||
			(p.PrefixPages == 0 && (!p.Complete || p.PrefixSuccess || p.TotalPending == nil || *p.TotalPending != p.Visited)) || p.Selected > p.Visited || p.Processed != p.Selected || p.Moved > p.Processed || uint64(len(p.Refusals)) > p.Processed-p.Moved ||
			p.CandidateRequestsSent > p.CandidateRequestsSubmitted || p.ChildFramesSent != p.ChildRoundTrips ||
			p.TypePrimaryCalls > p.CandidateCalls || p.TypePrimaryPositions > p.CandidateRequestsSubmitted || r.StageOffers != 0 {
			runErr = errors.Join(runErr, errors.New("incomplete sweep or inconsistent diagnostic counts"))
		}
	}
	if runErr != nil {
		r.Report.PrefixSuccess, r.Report.Complete = false, false
		r.Report.TotalPending = nil
		r.Error = runErr.Error()
		// Preserve room for every refusal. Identify an oversized terminal error
		// explicitly rather than silently truncating it or losing the report.
		if len(r.Error) > 1<<20 {
			r.Error = fmt.Sprintf("hard error exceeds 1 MiB: %d bytes sha256=%x", len(r.Error), sha256.Sum256([]byte(r.Error)))
		}
	} else if r.Report.PrefixSuccess {
		r.Status = "prefix-success"
	} else {
		r.Status = "complete"
	}
	// Even cancellation uses the uncanceled synchronous writer. A failed
	// checkpoint is a hard stop, not a reason to retry a failed writer.
	if checkpointErr == nil {
		checkpointErr = r.writeCheckpoint(out)
	}
	require.NoError(t, errors.Join(checkpointErr, runErr))
}

// H96 equal-prefix receipt: complete original page100, not a row ordinal.
func verifyP0Page100(p *resolver.RebuildMainPrefixMilestone) error {
	return verifyP0Page100Counts(p, true)
}

func verifyP0Page100Counts(p *resolver.RebuildMainPrefixMilestone, verifySent bool) error {
	if p.PagesApplied != 100 || p.Visited != 204800 || p.Selected != 201829 || p.Processed != 201829 || p.Moved != 121003 || p.RefusalCount != 0 ||
		p.OriginalSHA != "95141eea8dcbe7b2599bf1239668f68659e570ad9fe10b1bafc5e25f71894f41" || p.SelectedSHA != "be70dc8be15857b4b736bf5d0d5b95f2e4b6c99368932dcda84769733677f6fb" || p.EffectsSHA != "13a01891bd8f085097c48cbe05f56a7a96d160ff75659617d2704770b0c39d83" || p.RefusalsSHA != "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" ||
		p.CandidateRequestsSubmitted != 202624 || (verifySent && p.CandidateRequestsSent != 178040) || p.ChildFramesSent != p.ChildRoundTrips {
		return errors.New("page-100 milestone differs from H96 equal prefix")
	}
	return nil
}

// The unset arm keeps the H98 diagnostic unchanged. The reference run is
// H98 with tracing and measurement only; every v3 arm also caches raw callers.
func (r *t202Result) configureTrace(link *store_pebble.RebuildLinkOptions, reference string) error {
	if r.Report.TraceArm == "" {
		if reference != "" {
			return errors.New("T202_TRACE_REFERENCE requires T202_V3_ARM")
		}
		return nil
	}
	if r.Report.FullTrace {
		if r.Report.PrefixPages != 0 || r.Report.TraceArm != "512-off" || r.Report.ShadowC {
			return errors.New("full v3 diagnostic requires only 512-off and no C shadow")
		}
	} else if r.Report.PrefixPages != 100 {
		return errors.New("T202_V3_ARM requires prefix mode")
	}
	switch r.Report.TraceArm {
	case "reference":
		if reference != "" {
			return errors.New("reference arm must not load another trace")
		}
	case "512-off":
		link.V3Budget = 512 << 20
	case "512-on":
		link.V3Budget, link.V3LiveReuse = 512<<20, true
	case "32":
		link.V3Budget, link.V3LiveReuse = 32<<20, true
	default:
		return fmt.Errorf("unknown T202_V3_ARM %q", r.Report.TraceArm)
	}
	if link.V3Budget != 0 {
		digests, err := loadT202TraceReference(reference)
		if err != nil {
			return err
		}
		r.Report.TraceExpected = digests
	}
	r.Report.MilestoneAt = 100
	r.Report.MilestoneCheck = func(p *resolver.RebuildMainPrefixMilestone) error {
		return verifyP0Page100Counts(p, link.V3Budget == 0)
	}
	return nil
}

func loadT202TraceReference(path string) ([]string, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, fmt.Errorf("invalid T202_TRACE_REFERENCE path %q", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, 32<<20))
	if err := errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	if len(raw) >= 32<<20 {
		return nil, errors.New("oversized T202 trace reference")
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, errors.New("empty T202 trace reference")
	}
	var digests []string
	if raw[0] == '[' {
		if err := json.Unmarshal(raw, &digests); err != nil {
			return nil, err
		}
	} else {
		var receipt t202Result
		if err := json.Unmarshal(raw, &receipt); err != nil {
			return nil, err
		}
		p := &receipt.Report
		if receipt.Status != "prefix-success" || receipt.Error != "" || !p.PrefixSuccess || p.Complete || p.TraceArm != "reference" || p.PagesApplied != 100 || p.PartialPageTraceSHA256 != "" || p.TraceMismatch != nil || p.PrefixMilestone == nil {
			return nil, errors.New("T202 reference receipt is not a completed reference prefix")
		}
		if err := verifyP0Page100(p.PrefixMilestone); err != nil {
			return nil, err
		}
		digests = p.PageTraceSHA256
	}
	if len(digests) != 100 {
		return nil, fmt.Errorf("T202 trace reference page count %d, want 100", len(digests))
	}
	for i, digest := range digests {
		if _, err := hex.DecodeString(digest); err != nil || len(digest) != 64 || strings.ToLower(digest) != digest {
			return nil, fmt.Errorf("invalid T202 trace SHA256 at original page %d", i+1)
		}
	}
	return digests, nil
}

// Full evidence was captured by the verified H98 diagnostic. Compare every
// refusal object in order; no JSON-byte normalization changes its semantics.
func loadT202FullRefusals(path string) ([]resolver.RebuildMainRefusal, error) {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return nil, errors.New("invalid T202_FULL_REFERENCE path")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, 32<<20))
	if err = errors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	if fmt.Sprintf("%x", sha256.Sum256(raw)) != "a79b4537fae33657c1af1f54a8eb14b7d3291d23b6b2fadf9a483732edf9f25d" {
		return nil, errors.New("T202 full H98 receipt hash differs")
	}
	var receipt t202Result
	if err = json.Unmarshal(raw, &receipt); err != nil {
		return nil, err
	}
	if receipt.Status != "complete" || receipt.Error != "" || receipt.Report.TotalPending == nil || *receipt.Report.TotalPending != 802667 || !receipt.Report.Complete {
		return nil, errors.New("T202 full H98 receipt incomplete")
	}
	if err := verifyT202V3Full(&receipt.Report); err != nil {
		return nil, err
	}
	return receipt.Report.Refusals, nil
}
func verifyT202V3Full(p *resolver.RebuildMainRefusalReport) error {
	if p.PagesApplied != 392 || p.Visited != 802667 || p.Selected != 799511 || p.Processed != 799511 || p.Moved != 486552 || len(p.Refusals) != 10666 || p.CandidateRequestsSubmitted != 801826 ||
		p.OriginalSHA != "957f4ea54a739a2ef8ca094c41300a68045a23fe4eb4c08f7a4c16fb6795f3c1" || p.SelectedSHA != "0b23705fd3fafb959306a71f5d3e40f69a4810d2120586af1aa9b1386005273b" || p.EffectsSHA != "981e558326284d0764099a8dc7d3292930fdf93bd39f24e2e23b3f857deb25fd" {
		return errors.New("T202 full main counts or digests differ from H98")
	}
	for _, r := range p.Refusals {
		if r.Family != "wildcard_member" {
			return errors.New("T202 full refusal family differs")
		}
	}
	return nil
}

func TestRebuildT202V3TraceReference(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reference.json")
	digests := make([]string, 100)
	for i := range digests {
		digests[i] = fmt.Sprintf("%064x", i+1)
	}
	write := func(value any) {
		t.Helper()
		raw, err := json.Marshal(value)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, raw, 0600))
	}
	write(digests)
	for _, tc := range []struct {
		arm    string
		budget int64
		reuse  bool
	}{{"512-off", 512 << 20, false}, {"512-on", 512 << 20, true}, {"32", 32 << 20, true}} {
		r := t202Result{Report: resolver.RebuildMainRefusalReport{PrefixPages: 100, TraceArm: tc.arm}}
		var opts store_pebble.RebuildLinkOptions
		require.NoError(t, r.configureTrace(&opts, path))
		require.Equal(t, tc.budget, opts.V3Budget)
		require.Equal(t, tc.reuse, opts.V3LiveReuse)
		require.Equal(t, digests, r.Report.TraceExpected)
	}
	var opts store_pebble.RebuildLinkOptions
	r := t202Result{Report: resolver.RebuildMainRefusalReport{PrefixPages: 100, TraceArm: "reference"}}
	require.NoError(t, r.configureTrace(&opts, ""))
	require.Zero(t, opts.V3Budget)
	require.Error(t, r.configureTrace(&opts, path))
	_, err := loadT202TraceReference("relative.json")
	require.Error(t, err)
	write(digests[:99])
	_, err = loadT202TraceReference(path)
	require.ErrorContains(t, err, "page count")
	digests[0] = "bad hash"
	write(digests)
	_, err = loadT202TraceReference(path)
	require.ErrorContains(t, err, "original page 1")
	write(t202Result{Status: "incomplete"})
	_, err = loadT202TraceReference(path)
	require.ErrorContains(t, err, "not a completed reference prefix")
}

func (r *t202Result) reserveCheckpoint(out string) error {
	f, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return r.writeCheckpoint(out)
}

func (r *t202Result) writeCheckpoint(out string) (err error) {
	// Preserve every retained refusal, including on hard failure. Replace
	// the previous checkpoint only after a complete bounded write and sync.
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	if len(data) >= 32<<20 {
		return fmt.Errorf("T202 output size %d exceeds bound", len(data))
	}
	f, err := os.CreateTemp(filepath.Dir(out), ".t202-checkpoint-")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			if cleanup := os.Remove(f.Name()); cleanup != nil && !errors.Is(cleanup, os.ErrNotExist) {
				err = errors.Join(err, cleanup)
			}
		}
	}()
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), out)
}

func TestRebuildT203Checkpoint(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, "census.json")
	r := t202Result{Corpus: "test", Status: "incomplete"}
	require.NoError(t, r.reserveCheckpoint(out))
	initial, err := os.ReadFile(out)
	require.NoError(t, err)
	require.ErrorIs(t, r.reserveCheckpoint(out), os.ErrExist)
	unchanged, err := os.ReadFile(out)
	require.NoError(t, err)
	require.Equal(t, initial, unchanged)

	r.Report.Visited, r.Report.Selected, r.Report.Processed = 8, 2, 1
	r.Report.Refusals = []resolver.RebuildMainRefusal{{Family: "test", Key: graph.EdgeIdentity{From: "a", To: "unresolved::X", Kind: graph.EdgeCalls, FilePath: "a.go", Line: 5}, Error: "refused"}}
	require.NoError(t, r.writeCheckpoint(out))
	partial, err := os.ReadFile(out)
	require.NoError(t, err)
	var saved t202Result
	require.NoError(t, json.Unmarshal(partial, &saved))
	require.Equal(t, r, saved)
	mode, err := os.Stat(out)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), mode.Mode().Perm())

	r.Error = strings.Repeat("x", 32<<20)
	require.ErrorContains(t, r.writeCheckpoint(out), "exceeds bound")
	after, err := os.ReadFile(out)
	require.NoError(t, err)
	require.Equal(t, partial, after, "oversized write cannot destroy the prior incomplete report")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
}

func (r *t202Result) run(ctx context.Context, t *testing.T, root, manifest string, link store_pebble.RebuildLinkOptions) (result error) {
	if r.Corpus != "gortex" {
		return fmt.Errorf("unknown corpus %q", r.Corpus)
	}
	for _, p := range []string{root, manifest} {
		if !filepath.IsAbs(p) || filepath.Clean(p) != p {
			return fmt.Errorf("invalid input path %q", p)
		}
	}
	raw, err := os.ReadFile(manifest)
	if err != nil {
		return err
	}
	r.ManifestSHA = fmt.Sprintf("%x", sha256.Sum256(raw))
	if r.ManifestSHA != "e804ea95cb4ff842fe1c382cdfb8d8eb6271ca8ddf98c385d87f977a847d4af6" {
		return errors.New("P0 manifest hash differs")
	}
	var pin struct {
		Commit    string            `json:"commit"`
		FileCount int               `json:"file_count"`
		Files     map[string]string `json:"files"`
	}
	if err := json.Unmarshal(raw, &pin); err != nil {
		return err
	}
	r.Commit, r.Exported = pin.Commit, pin.FileCount
	if r.Commit != "bac1db5d89d0b8fa2fa4a73628cefa98293e1e69" || r.Exported != 8117 || len(pin.Files) != r.Exported {
		return errors.New("P0 manifest identity or file count differs")
	}
	if err := t202CheckCorpusTree(ctx, root, pin.Files); err != nil {
		return err
	}
	path := filepath.Join(root, ".gortex.yaml")
	raw, err = os.ReadFile(path)
	if err != nil {
		return err
	}
	r.ConfigSHA = fmt.Sprintf("%x", sha256.Sum256(raw))
	if r.ConfigSHA != "29cda5fd2b6fb92edde9f5755efa0d757e1ca0fabe1d71c6f874214b74f23484" {
		return errors.New("P0 config hash differs")
	}
	loaded, err := config.Load(path)
	if err != nil {
		return err
	}
	cfg := loaded.Index
	reg := parser.NewRegistry()
	logger := zap.NewNop()
	languages.RegisterAll(reg)
	languages.RegisterCustomGrammars(reg, cfg.Grammars, logger)
	languages.RegisterExtractorPlugins(reg, cfg.ExtractorPlugins, logger)
	languages.RegisterFallbackChunkers(reg, cfg.FallbackChunkers, logger)
	idx := New(graph.New(), reg, cfg, logger)
	t.Cleanup(idx.Close)
	if err := idx.checkRebuildProvidersOff(); err != nil {
		return err
	}
	src, err := source.NewFilesystemSource(root)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, src.Close()) }()
	if err := checkRebuildGitWorktreeRoot(src.FrozenRoot()); err != nil {
		return err
	}
	idx.SetRootPath(root)
	idx.SetContentSource(src)
	// Keep the T180 witness and extractor recipe seeds byte-for-byte.
	req := rebuildBuildRequest{
		Root: root, ParseDir: t.TempDir(), ParseLimit: 64 << 20, Incarnation: rebuildTestIncarnation,
		Policy: freezeRebuildParsePolicy(root, cfg), Recipes: make(map[string]rebuildDigest),
		Bounds:  rebuildTransformBounds{CaptureBytes: 1 << 20, FileBytes: 64 << 20},
		Witness: store_pebble.Witness{Recipe: store_pebble.HeadDigest(sha256.Sum256([]byte("t180-h85-diagnostic"))), Profile: store_pebble.FullProfile, Stage: store_pebble.StageManifest},
	}
	for _, lang := range reg.SupportedLanguages() {
		req.Recipes[lang] = rebuildDigest(sha256.Sum256([]byte("t180-h85-extractor:" + lang)))
	}

	req.Config, err = json.Marshal(cfg)
	if err != nil {
		return err
	}
	// T175 hashed the entire typed index config as a recursively sorted JSON object.
	var obj map[string]any
	if err := json.Unmarshal(req.Config, &obj); err != nil {
		return err
	}
	canonical, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	r.IndexConfigSHA = fmt.Sprintf("%x", sha256.Sum256(canonical))
	if r.IndexConfigSHA != "5ca9b31599d9fd6c57eda2e93fc1ed69dff4a827392ee90049018bb8397b4a7a" {
		return errors.New("T175 effective index config differs")
	}
	gate := idx.newContentAdmissionGate()
	return withRebuildCheckoutBuildInputs(ctx, t.TempDir(), src, req, idx.excludeMatcher(), true,
		func(key string, mode fs.FileMode, member rebuildGitMember, raw *int64, emit func(rebuildSidecarRow) error) (rebuildCheckoutLeaf, error) {
			return idx.freezeRebuildCheckoutLeaf(ctx, src.FrozenRoot(), key, mode, member, gate, int64(req.Bounds.FileBytes), raw, emit)
		}, func(epoch rebuildCheckoutInputs, raw *int64, emit func(rebuildSidecarRow) error) (string, error) {
			return captureRebuildCheckoutFacts(ctx, src, epoch, true, cfg.Coverage.IsEnabled("modules"), raw, emit)
		}, func(lease string, bound rebuildBuildRequest, inputs []rebuildInput) error {
			r.FrozenInputs = fmt.Sprintf("%x", bound.Witness.FrozenInputs)
			r.InputRoot = fmt.Sprintf("%x", bound.Witness.Input)
			r.Recipe = fmt.Sprintf("%x", bound.Witness.Recipe)
			r.ProvidersOff = bound.ProvidersOff
			if r.InputRoot != "679c17d66fd2267f9d444b884c886922de9b3465abf6fcd0f3f19c19b4183f63" ||
				r.FrozenInputs != "e71caad8497b9f8922e2e64573d081175267332616f1dbec08d1e1f1d4150848" ||
				r.Recipe != "f995726e6be5021d89894c5e8f89485d2d6f0ec429f3790b53e904c89ee46588" || !r.ProvidersOff {
				return errors.New("P0 frozen input or recipe differs from T205")
			}
			if err := writeRebuildBuildRequest(ctx, lease, bound, cfg, inputs); err != nil {
				return err
			}

			return buildRebuildStagesWithDiagnostic(ctx, lease, logger, store_pebble.OpenBuild, link, func(offer store_pebble.StageTables) error {
				r.StageOffers++
				return fmt.Errorf("T202 offered %v", offer.Witness.Stage)
			}, &r.Report, r.checkCensus)
		})
}

func (r *t202Result) checkCensus(c *rebuildExtractorCensus) error {
	h := sha256.New()
	for _, path := range slices.Sorted(maps.Keys(c.byPath)) {
		fmt.Fprintf(h, "%d:%s", len(path), path)
	}
	r.PathSHA = fmt.Sprintf("%x", h.Sum(nil))
	r.Admitted = c.admitted
	r.SelectedFiles = c.byID["go"] + c.byID["javascript"] + c.byID["typescript"]
	if r.PathSHA != "24791690e8dc98946bd2ec869247d8caf3712d723308434c9bd8346135a00dc4" || r.Admitted != 3258 || r.SelectedFiles != 2955 {
		return fmt.Errorf("P0 admission differs: %s, %d admitted, %d selected", r.PathSHA, r.Admitted, r.SelectedFiles)
	}
	return nil
}

func t202CheckCorpusTree(ctx context.Context, root string, files map[string]string) error {
	dirs := map[string]bool{".": true}
	for rel := range files {
		if !fs.ValidPath(rel) || rel == "." {
			return fmt.Errorf("invalid P0 path %q", rel)
		}
		for d := filepath.Dir(rel); !dirs[d]; d = filepath.Dir(d) {
			dirs[d] = true
		}
	}
	seen := 0
	err := filepath.WalkDir(root, func(p string, item fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == ".git" && item.IsDir() {
			return filepath.SkipDir // VM wrapper independently checks HEAD and the entire index.
		}
		if item.IsDir() && dirs[rel] {
			return nil
		}
		want, ok := files[rel]
		if !ok || !item.Type().IsRegular() {
			return fmt.Errorf("undeclared or non-regular physical entry %q", rel)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if fmt.Sprintf("%x", sha256.Sum256(b)) != want {
			return fmt.Errorf("P0 bytes differ for %q", rel)
		}
		seen++
		return nil
	})
	if err != nil {
		return err
	}
	if seen != len(files) {
		return fmt.Errorf("P0 file count: seen %d, want %d", seen, len(files))
	}
	return nil
}

// An empty but verified frontier must return successfully at main, not fall
// through to the ordinary worker's errRebuildBuildIncomplete after its tails.
func TestRebuildT202DiagnosticNoOffersOrTail(t *testing.T) {
	ctx := t.Context()
	root, _ := rebuildInputFixture(t)
	lease := t.TempDir()
	cfg := config.Default().Index
	id, err := rebuildInputRoot(nil)
	require.NoError(t, err)
	digest, err := hex.DecodeString(id)
	require.NoError(t, err)
	req := rebuildBuildRequest{
		Root: root, ParseDir: t.TempDir(), ParseLimit: 1 << 20, Incarnation: rebuildTestIncarnation,
		BaseRecipe: store_pebble.HeadDigest{1}, ProvidersOff: true,
		Policy: freezeRebuildParsePolicy(root, cfg), Bounds: rebuildTransformBounds{CaptureBytes: 1024, FileBytes: 1024},
		Witness: store_pebble.Witness{Input: store_pebble.HeadDigest(digest), Stage: store_pebble.StageManifest, Profile: store_pebble.FullProfile},
	}
	req.Witness.Recipe = req.projectRecipe(cfg.Coverage.ClonesThreshold())
	require.NoError(t, writeRebuildBuildRequest(ctx, lease, req, cfg, nil))
	report := resolver.RebuildMainRefusalReport{}
	t.Setenv("GORTEX_TEST_REBUILD_BUILD_CHILD", "1")
	err = buildRebuildStagesWithDiagnostic(ctx, lease, zap.NewNop(), store_pebble.OpenBuild, rebuildTestLinkOptions(t), func(store_pebble.StageTables) error { return errors.New("diagnostic offered a stage") }, &report, nil)
	require.NoError(t, err)
	require.True(t, report.Complete)
	require.Zero(t, report.Visited)
}

func TestRebuildT202LocalReplacementMarker(t *testing.T) {
	row := rebuildGoManifest{Replace: []rebuildGoReplace{{Module: "example.org/lib", Local: true}}}
	_, err := row.rootReplaceBlocked("example.org/lib/sub")
	require.ErrorIs(t, err, errRebuildGoEvidence)
	require.IsType(t, resolver.RebuildMainDiagnosticSemantic(errRebuildGoEvidence), err)
	require.EqualError(t, err, `missing exact frozen Go evidence: local Go replacement for "example.org/lib" needs a canonical directory and tracked-root membership`)
	// A missing go.mod observation shares the sentinel but is not semantic.
	_, err = rebuildGoManifests{}.lookup("go.mod")
	require.ErrorIs(t, err, errRebuildGoEvidence)
	require.NotEqual(t, reflect.TypeOf(resolver.RebuildMainDiagnosticSemantic(errRebuildGoEvidence)), reflect.TypeOf(err))
}

func TestRebuildT202V3FullConfiguration(t *testing.T) {
	digests := make([]string, 100)
	for i := range digests {
		digests[i] = fmt.Sprintf("%064x", i)
	}
	raw, err := json.Marshal(digests)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "trace.json")
	require.NoError(t, os.WriteFile(path, raw, 0600))
	for _, arm := range []string{"512-off", "512-on", "32", "reference"} {
		r := t202Result{Report: resolver.RebuildMainRefusalReport{FullTrace: true, TraceArm: arm}}
		var opts store_pebble.RebuildLinkOptions
		err := r.configureTrace(&opts, path)
		if arm == "512-off" {
			require.NoError(t, err)
			require.EqualValues(t, 512<<20, opts.V3Budget)
			require.False(t, opts.V3LiveReuse)
			require.Equal(t, digests, r.Report.TraceExpected)
		} else {
			require.ErrorContains(t, err, "full v3 diagnostic requires")
		}
	}
	_, err = loadT202FullRefusals(path)
	require.ErrorContains(t, err, "receipt hash differs")
}
