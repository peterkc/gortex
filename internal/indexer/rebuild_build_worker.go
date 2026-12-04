package indexer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph/rebuildfallbackaudit"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/platform"
	"github.com/zzet/gortex/internal/resolver"
	"github.com/zzet/gortex/internal/w3selfeqprobe"
	"go.uber.org/zap"
)

const rebuildStageAck byte = 1

var errRebuildBuildUnsupported = fmt.Errorf("staged rebuild on Windows requires durable sidecar names: %w", errors.ErrUnsupported)

// runRebuildBuild starts a worker in the owner's prepared input lease. The
// process never outlives this call. The caller pins the directory owning
// the published witness for the duration of the run. publish can refuse any stage.
// Refuses on Windows (D124).
func runRebuildBuild(
	ctx context.Context, exe string, args []string, lease, headDir string, req rebuildBuildRequest,
	cfg config.IndexConfig, inputs []rebuildInput, publish func(context.Context, store_pebble.StageTables) error,
) error {
	if runtime.GOOS == "windows" {
		return errRebuildBuildUnsupported
	}
	return runRebuildBuildProcess(ctx, exe, args, lease, headDir, req, cfg, inputs, publish)
}

// runRebuildBuildProcess is the transport, separate from staged-build admission.
func runRebuildBuildProcess(
	ctx context.Context, exe string, args []string, lease, headDir string, req rebuildBuildRequest,
	cfg config.IndexConfig, inputs []rebuildInput, publish func(context.Context, store_pebble.StageTables) error,
) (err error) {
	if !filepath.IsAbs(exe) || !filepath.IsAbs(lease) || !filepath.IsAbs(headDir) || publish == nil {
		return fmt.Errorf("%w: binary, build lease, head directory or publisher", errRebuildBuildWire)
	}
	if err := writeRebuildBuildRequest(ctx, lease, req, cfg, inputs); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, append(append([]string(nil), args...), lease)...)
	platform.ConfigureBackgroundCommand(cmd)
	if audit := w3FallbackOwner; audit != nil && audit.owner.Lease == lease {
		cmd.Env = append(cmd.Environ(), "W3_FALLBACK_CHILD="+audit.digest)
	}
	acks, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer acks.Close()
	out, childOut, err := os.Pipe()
	if err != nil {
		return err
	}
	defer out.Close()
	var diagnostic rebuildWorkerDiagnostic
	cmd.Stdout, cmd.Stderr = childOut, io.MultiWriter(&diagnostic, os.Stderr)
	cmd.WaitDelay = time.Second // bound orphaned stderr after exit, as for transforms
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%w: start process: %w", ErrRebuildWorker, errors.Join(err, childOut.Close()))
	}
	audit := w3FallbackOwner
	if audit != nil && audit.owner.Lease == lease {
		audit.owner.PID = cmd.Process.Pid
	} else {
		audit = nil
	}
	completed := false
	defer func() {
		// On panic or Goexit, the named error may still be nil while the
		// child is blocked waiting for a stage ACK.
		if !completed {
			cancel()
		}
		waitErr := cmd.Wait()
		if cmd.ProcessState != nil {
			if rssErr := w3selfeqprobe.RSS("build", "exit", cmd); rssErr != nil {
				err = errors.Join(err, rssErr)
			}
		}
		if audit != nil {
			audit.waited = completed && waitErr == nil
		}
		if waitErr != nil {
			exit := fmt.Errorf("%w: child exit: %w", ErrRebuildWorker, waitErr)
			if last := diagnostic.lastLine(); last != "" {
				exit = fmt.Errorf("%w; last stderr line: %q", exit, last)
			}
			err = errors.Join(err, exit)
		}
	}()
	if err := childOut.Close(); err != nil {
		return err
	}
	if err := w3selfeqprobe.RSS("build", "start", cmd); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = out.Close() })
	defer stop()
	err = receiveRebuildStages(ctx, lease, req, out, acks, func(ctx context.Context, tables store_pebble.StageTables) error {
		if tables.Witness.Stage == store_pebble.StageManifest {
			if err := retainRebuildInputSidecar(ctx, headDir, lease, rebuildDigest(tables.Witness.FrozenInputs)); err != nil {
				return fmt.Errorf("%w: retain the manifest's frozen inputs: %w", ErrRebuildWorker, err)
			}
		}
		return publish(ctx, tables)
	})
	completed = err == nil
	return err
}

// Keep only the start of the latest nonblank diagnostic, not a worker log.
// os/exec writes on one goroutine; the owner reads it only after Wait.
const rebuildDiagnosticBytes = 4 << 10

type rebuildWorkerDiagnostic struct {
	line, previous []byte
}

func (d *rebuildWorkerDiagnostic) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		line, rest, ended := bytes.Cut(p, []byte{'\n'})
		take := min(len(line), rebuildDiagnosticBytes-len(d.line))
		d.line = append(d.line, line[:take]...)
		if ended {
			if len(bytes.TrimSpace(d.line)) != 0 {
				d.line, d.previous = d.previous, d.line
			}
			d.line = d.line[:0]
		}
		p = rest
	}
	return n, nil
}

func (d *rebuildWorkerDiagnostic) lastLine() string {
	if line := bytes.TrimSpace(d.line); len(line) != 0 {
		return string(line)
	}
	return string(bytes.TrimSpace(d.previous))
}

func receiveRebuildStages(
	ctx context.Context, lease string, req rebuildBuildRequest, in io.Reader, acks io.Writer,
	publish func(context.Context, store_pebble.StageTables) error,
) error {
	order := store_pebble.CoreStages()
	relations := slices.Index(order[:], store_pebble.StageRelations)
	contracts := slices.Index(order[:], store_pebble.StageContracts)
	next := 0
	for {
		r, err := readRebuildBuildReply(in)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == io.EOF {
			if next < len(order) {
				return fmt.Errorf("%w: %w: missing %s", ErrRebuildWorker, errRebuildBuildIncomplete, order[next])
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("%w: read stage: %w", ErrRebuildWorker, err)
		}
		if r.Refusal != 0 {
			if int(r.Refusal) > len(rebuildFailureKinds) || r.Witness.Stage != 0 || len(r.Files) != 0 {
				return fmt.Errorf("%w: malformed refusal", errRebuildBuildWire)
			}
			cause := rebuildFailureKinds[r.Refusal-1]
			if cause == nil {
				return fmt.Errorf("%w: retired refusal code %d", errRebuildBuildWire, r.Refusal)
			}
			if (cause == store_pebble.ErrRebuildAttributionChain) != (r.AttributionChains > 0) {
				return fmt.Errorf("%w: invalid attribution chain count", errRebuildBuildWire)
			}
			if (cause == store_pebble.ErrRebuildUnknownProvenance) != (r.UnknownProvenance > 0) {
				return fmt.Errorf("%w: invalid unknown provenance count", errRebuildBuildWire)
			}
			if r.AttributionChains != 0 {
				return fmt.Errorf("%w: %w: attribution_chains=%d: %s", ErrRebuildWorker, cause, r.AttributionChains, r.Detail)
			}
			if r.UnknownProvenance != 0 {
				return fmt.Errorf("%w: %w: unknown_provenance=%d: %s", ErrRebuildWorker, cause, r.UnknownProvenance, r.Detail)
			}
			return fmt.Errorf("%w: %w: %s", ErrRebuildWorker, cause, r.Detail)
		}
		if r.AttributionChains != 0 {
			return fmt.Errorf("%w: attribution chain count on a stage offer", errRebuildBuildWire)
		}
		if r.UnknownProvenance != 0 {
			return fmt.Errorf("%w: unknown provenance count on a stage offer", errRebuildBuildWire)
		}
		if next == len(order) {
			return fmt.Errorf("%w: extra %s after search", store_pebble.ErrStageOrder, r.Witness.Stage)
		}
		want := order[next]
		if r.Witness.Stage != want {
			return fmt.Errorf("%w: expected %s, got %s", store_pebble.ErrStageOrder, want, r.Witness.Stage)
		}
		if r.Witness.Version() != req.Witness.Version() || r.Witness.Profile != req.Witness.Profile ||
			r.Witness.FrozenInputs != req.Witness.FrozenInputs {
			return fmt.Errorf("%w: stage %s does not belong to the leased version", store_pebble.ErrStaleBase, want)
		}
		if (next >= relations) != (r.Witness.Relations != nil) {
			return fmt.Errorf("%w: unexpected relation coverage at %s", errRebuildBuildWire, want)
		}
		if (next >= contracts) != (r.Witness.Contracts != nil) {
			return fmt.Errorf("%w: unexpected contract coverage at %s", errRebuildBuildWire, want)
		}
		// Do not trust any directory or incarnation received from the child.
		dir := filepath.Join(lease, want.String())
		st, err := os.Lstat(dir)
		if err != nil {
			return fmt.Errorf("%w: stage directory: %w", errRebuildBuildWire, err)
		}
		if !st.IsDir() {
			return fmt.Errorf("%w: invalid stage directory", errRebuildBuildWire)
		}
		tables := store_pebble.StageTables{Dir: dir, Files: r.Files, Base: r.Base, Witness: r.Witness, Incarnation: req.Incarnation}
		if err := publish(ctx, tables); err != nil {
			return err
		}
		if _, err := acks.Write([]byte{rebuildStageAck}); err != nil {
			return fmt.Errorf("%w: acknowledge %s: %w", ErrRebuildWorker, want, err)
		}
		next++
	}
}

// RunRebuildBuildWorker is the hidden command's process entry point. Only
// the owner pipe can acknowledge an ingest. Its EOF cancels work even if the
// worker is between stages. The lease belongs to the owner, never to a child
// asked to clean arbitrary paths after a failure. Refuses on Windows (D124).
func RunRebuildBuildWorker(ctx context.Context, lease string, in *os.File, output io.Writer, logger *zap.Logger, link store_pebble.RebuildLinkOptions) error {
	if runtime.GOOS == "windows" {
		return errRebuildBuildUnsupported
	}
	return runRebuildBuildWorker(ctx, lease, in, output, logger, link)
}

func runRebuildBuildWorker(ctx context.Context, lease string, in *os.File, output io.Writer, logger *zap.Logger, link store_pebble.RebuildLinkOptions) error {
	if !filepath.IsAbs(lease) {
		return fmt.Errorf("%w: build worker needs an absolute lease directory", errRebuildBuildWire)
	}
	ctx, cancel := context.WithCancelCause(ctx)
	acks := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var packet [1]byte
		// After the last ACK, the owner waits for stdout EOF with stdin still
		// open. Do not start another blocking read on inherited stdin.
		for _, stage := range store_pebble.CoreStages() {
			if _, err := io.ReadFull(in, packet[:]); err != nil {
				cancel(fmt.Errorf("%w: owner pipe before %s acknowledgment: %w", errRebuildBuildWire, stage, err))
				return
			}
			if packet[0] != rebuildStageAck {
				cancel(fmt.Errorf("%w: invalid %s stage acknowledgment", errRebuildBuildWire, stage))
				return
			}
			select {
			case acks <- struct{}{}:
			case <-ctx.Done():
				return
			}
		}
	}()
	defer func() {
		cancel(nil)
		_ = in.Close()
		<-done
	}()
	send := func(tables store_pebble.StageTables) error {
		if err := context.Cause(ctx); err != nil {
			return err
		}
		r := rebuildBuildReply{Files: tables.Files, Base: tables.Base, Witness: tables.Witness}
		if err := writeRebuildBuildReply(output, r); err != nil {
			return err
		}
		select {
		case <-acks:
			return context.Cause(ctx)
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	if err := buildRebuildStages(ctx, lease, logger, store_pebble.OpenWorkerBuild, link, send); err != nil {
		return errors.Join(err, writeRebuildBuildReply(output, buildRefusal(err)))
	}
	rebuildfallbackaudit.Finish()
	return nil
}

// The worker and its native comparison must not install either provider
// path. Check the dependencies after construction, not provider availability.
func (idx *Indexer) checkRebuildProvidersOff() error {
	if idx.SemanticManager() != nil {
		return fmt.Errorf("%w: semantic manager installed for rebuild", errRebuildBuildWire)
	}
	if idx.resolver == nil || idx.resolver.LSPHelper() != nil {
		return fmt.Errorf("%w: rebuild requires a resolver with no LSP helper", errRebuildBuildWire)
	}
	return nil
}

func buildRebuildStages(
	ctx context.Context, lease string, logger *zap.Logger,
	openBuild func(string, store_pebble.Profile) (*store_pebble.BuildStore, error),
	link store_pebble.RebuildLinkOptions, send func(store_pebble.StageTables) error,
) (err error) {
	if err := w3FR47Identity("314aedde762171e97ad3344e632d524d939c8008", "407e1ac8626ee4848208581229e17287c104e774f982dc04897203bcc2075943", link.SpillBytes); err != nil {
		return err
	}
	req, inputs, err := readRebuildBuildRequest(ctx, lease)
	if err != nil {
		return err
	}
	var classifications map[string]rebuildClassificationFact
	var gitPolicy rebuildGitPolicyProof
	var exactCheckout, rootDepFact bool
	var rootFact rebuildGoManifest
	if digest := rebuildDigest(req.Witness.FrozenInputs); digest != (rebuildDigest{}) {
		if err := visitRebuildInputSidecar(ctx, lease, digest, func(row rebuildSidecarRow) error {
			if err := gitPolicy.add(row); err != nil {
				return err
			}
			if row.Kind == rebuildNamespaceCloseExactFact && string(row.Path) == "." {
				exactCheckout = true
			}
			if row.Kind == rebuildGoManifestFact && string(row.Path) == "go.mod" {
				if rootDepFact {
					return fmt.Errorf("%w: duplicate root Go manifest", errRebuildGoEvidence)
				}
				rootDepFact = true
				rootFact = rebuildGoManifestFromSidecar(row)
			}
			if row.Classification == nil {
				return nil
			}
			key := string(row.Path)
			if _, duplicate := classifications[key]; duplicate {
				return fmt.Errorf("%w: repeated classification for %q", errRebuildInputSidecar, key)
			}
			if classifications == nil {
				classifications = make(map[string]rebuildClassificationFact)
			}
			classifications[key] = *row.Classification
			return nil
		}); err != nil {
			return err
		}
	}
	if err := gitPolicy.check(req.Witness.UsesGitIgnorePolicy); err != nil {
		return err
	}
	var cfg config.IndexConfig
	if err := json.Unmarshal(req.Config, &cfg); err != nil {
		return fmt.Errorf("read frozen index config: %w", err)
	}
	src, err := source.NewFilesystemSource(req.Root)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, src.Close()) }()
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	languages.RegisterCustomGrammars(reg, cfg.Grammars, logger)
	languages.RegisterExtractorPlugins(reg, cfg.ExtractorPlugins, logger)
	languages.RegisterFallbackChunkers(reg, cfg.FallbackChunkers, logger)
	private, err := openBuild(filepath.Join(lease, "working"), req.Witness.Profile)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, private.Close()) }()
	idx := New(private, reg, cfg, logger)
	defer idx.Close()
	if err := idx.checkRebuildProvidersOff(); err != nil {
		return err
	}
	idx.installRebuildParsePolicy(req.Policy)
	idx.SetRootPath(req.Root)
	idx.SetContentSource(src)
	req.Bounds.Dir = lease
	job := rebuildFileStages{
		workDir: lease, incarnation: req.Incarnation, inputs: inputs, recipes: req.Recipes, bounds: req.Bounds,
		witness: req.Witness, classifications: classifications, retainFileGraph: exactCheckout,
	}
	store := rebuildParseStore{dir: req.ParseDir, limit: req.ParseLimit}
	w3DoneBuildRebuildFileStages := w3ProductStage("buildRebuildFileStages")
	counts, err := idx.buildRebuildFileStages(ctx, src, store, private, job, send)
	err = w3DoneBuildRebuildFileStages(err)
	if c := counts.claims; err == nil || c != (store_pebble.RebuildSharedClaimStats{}) {
		logger.Info("rebuild file graph receipt claims",
			zap.Uint64("shadowed_id", c.Shadowed),
			zap.Uint64("shadowed_edge", c.ShadowedEdges),
			zap.Uint64("unexplained_id", c.UnexplainedNodes),
			zap.Uint64("accepted_string", c.AcceptedStrings),
			zap.Uint64("accepted_annotation", c.AcceptedAnnotations),
			zap.Uint64("accepted_column", c.AcceptedColumns),
			zap.Uint64("claim_scratch_bytes", c.ScratchBytes),
			zap.Uint64("claim_observed_pending_flush_bytes", c.SpillBytes),
			zap.Uint64("claim_peak_row_bytes", c.PeakRowBytes))
	}
	if err != nil {
		return err
	}
	if err := w3ProductResult("relationClosureDiagnostics", map[string]any{"logged":counts.closure.ProjectionTime != 0, "projection_elapsed_ns":counts.closure.ProjectionTime.Nanoseconds(), "name_hits":counts.closure.Name, "name_elapsed_ns":counts.closure.NameTime.Nanoseconds(), "path_hits":counts.closure.Path, "path_elapsed_ns":counts.closure.PathTime.Nanoseconds(), "pass_hits":counts.closure.Pass, "pass_elapsed_ns":counts.closure.PassTime.Nanoseconds(), "guard_reexport_hits":counts.closure.GuardReexport, "guard_reexport_elapsed_ns":counts.closure.GuardReexportTime.Nanoseconds(), "held_imports_exempted":counts.closure.GuardHeldImportsExempted, "held_imports_seeded":counts.closure.GuardHeldImportsSeeded}); err != nil {
		return err
	}
	if counts.closure.ProjectionTime != 0 {
		logger.Info("rebuild relation closure projection", zap.Duration("elapsed", counts.closure.ProjectionTime))
		logger.Info("rebuild relation name closure", zap.Uint64("hits", counts.closure.Name), zap.Duration("elapsed", counts.closure.NameTime))
		logger.Info("rebuild relation path closure", zap.Uint64("hits", counts.closure.Path), zap.Duration("elapsed", counts.closure.PathTime))
		logger.Info("rebuild relation pass closure", zap.Uint64("hits", counts.closure.Pass), zap.Duration("elapsed", counts.closure.PassTime))
		logger.Info("rebuild relation guard re-export closure", zap.Uint64("hits", counts.closure.GuardReexport), zap.Duration("elapsed", counts.closure.GuardReexportTime),
			zap.Uint64("held_imports_exempted", counts.closure.GuardHeldImportsExempted), zap.Uint64("held_imports_seeded", counts.closure.GuardHeldImportsSeeded))
	}
	if exactCheckout && !rootDepFact {
		return fmt.Errorf("%w: manifest row %q not covered", errRebuildGoEvidence, "go.mod")
	}
	markIsolationAffected := func(file string, kind contracts.ContractType, language string) error {
		return private.MarkRebuildContractIsolationAffected(ctx, idx.repoPrefix, file, kind, language)
	}
	var earlyIDs rebuildEarlyContractIDs
	runMain := func() error {
		var earlyFacts *rebuildEarlyContractFacts
		var err error
		if exactCheckout {
			w3DoneReadRebuildEarlyContractFacts := w3ProductStage("readRebuildEarlyContractFacts")
			earlyFacts, err = idx.readRebuildEarlyContractFacts(ctx, private.RebuildView(), job, store, counts.census, rootFact.DirectDeps, markIsolationAffected)
			err = w3DoneReadRebuildEarlyContractFacts(err)
			if err != nil {
				return err
			}
		}

		if err := w3ProductRun("runRebuildFrozenMain", func() error {
			return runRebuildFrozenMain(ctx, lease, rebuildDigest(req.Witness.FrozenInputs), private, counts.census, classifications, link, req.SkipPlaceholderSources)
		}); err != nil {
			return err
		}
		if err := private.W3ProductPrivate(ctx, "after-main", true); err != nil {
			return err
		}
		for _, tier := range [...]rebuildfallbackaudit.Tier{
			rebuildfallbackaudit.V1, rebuildfallbackaudit.V2, rebuildfallbackaudit.V3, rebuildfallbackaudit.V4,
			rebuildfallbackaudit.V5, rebuildfallbackaudit.V6, rebuildfallbackaudit.V10,
		} {
			rebuildfallbackaudit.Complete(tier)
		}
		// Rebuild leaves deferred-language file imports off. Native cold
		// materialization runs that turn before frameworks.
		// As in native cold materialization, dataflow runs even if main had
		// no pending frontier.
		receipts := counts.census.receipts
		if err := w3ProductRun("runRebuildArgOf", func() error {
			return runRebuildArgOf(ctx, private, receipts)
		}); err != nil {
			return err
		}
		if err := w3ProductRun("runRebuildReturnsTo", func() error {
			return runRebuildReturnsTo(ctx, private, receipts)
		}); err != nil {
			return err
		}
		if err := w3ProductRun("RunRebuildImplements", func() error {
			return resolver.RunRebuildImplements(ctx, private, receipts)
		}); err != nil {
			return err
		}
		if err := w3ProductRun("RunRebuildOverrides", func() error {
			return resolver.RunRebuildOverrides(ctx, private, receipts)
		}); err != nil {
			return err
		}
		// Legacy test/standalone captures without a checkout namespace were never
		// qualified to continue through the full native cold tail.
		if exactCheckout && cfg.Coverage.IsEnabled("modules") {
			digest := rebuildDigest(req.Witness.FrozenInputs)
			if err := w3ProductRun("runRebuildModules", func() error {
				return runRebuildModules(ctx, lease, digest, private, inputs)
			}); err != nil {
				return err
			}
			if err := w3ProductRun("runRebuildPackageWorkspace", func() error {
				return runRebuildPackageWorkspace(ctx, lease, digest, private)
			}); err != nil {
				return err
			}
		}
		if exactCheckout {
			w3DoneFinish := w3ProductStage("finish")
			ids, err := earlyFacts.finish(ctx, private.RebuildView(), idx.repoPrefix, idx.workspaceID, idx.projectID)
			err = w3DoneFinish(err)
			if err != nil {
				return err
			}
			earlyIDs = ids
			if err := w3ProductEarlyIDs("before-clones", ids); err != nil {
				return err
			}
			if paths := earlyFacts.routerOverlapFiles; len(paths) != 0 {
				logger.Info("rebuild router native map-order differences", zap.Int("files", len(paths)))
				for _, path := range paths {
					logger.Debug("rebuild router native map-order difference", zap.String("path", path))
				}
			}
			earlyFacts = nil
		}
		return nil
	}
	runTail := func() error {
		if exactCheckout {
			if err := w3ProductRun("BeginRebuildContractOverlay", func() error {
				return private.BeginRebuildContractOverlay(ctx, earlyIDs)
			}); err != nil {
				return err
			}
		}
		if err := w3ProductRun("runRebuildPrivateTail", func() error {
			return idx.runRebuildPrivateTail(ctx, lease, private, req, cfg, &counts, classifications, exactCheckout, earlyIDs, logger)
		}); err != nil {
			return err
		}
		if exactCheckout {
			if err := w3HoldoutCheckConsumerIDs(earlyIDs); err != nil {
				return err
			}
			return private.EndRebuildContractOverlay(ctx)
		}
		return nil
	}
	// Legacy captures keep their private turn witnesses, but do not offer
	// Relations without an exact checkout and its isolated input cut.
	if !counts.publishRelations {
		if err := runMain(); err != nil {
			return err
		}
		if err := runTail(); err != nil {
			return err
		}
		return errRebuildBuildIncomplete
	}
	var isolationAffected uint64
	reader := rebuildContractReceiptReader{idx: idx, job: job, store: store, census: counts.census, linkView: private.RebuildView(),
		markIsolationAffected: markIsolationAffected,
		visitIsolationAffected: func(yield func(store_pebble.RebuildContractBatch) error) error {
			count, err := private.VisitRebuildContractIsolationAffected(ctx, yield)
			isolationAffected = count
			return err
		},
	}
	deferred, err := reader.deferredContractLanguages()
	if err != nil {
		return err
	}
	var contractTables store_pebble.StageTables
	stats, err := reader.withRebuildContractSources(ctx, private, lease, rootFact, link.SpillBytes, func(read func(func(contracts.Contract) error) error) error {
		if err := runMain(); err != nil {
			return err
		}
		return reader.withRebuildContractProducer(ctx, private, read, earlyIDs, func(_ iter.Seq2[store_pebble.RebuildContractBatch, error], seal func(string, store_pebble.RelationsBase) (store_pebble.StageTables, error)) error {
			if err := runTail(); err != nil {
				return err
			}
			if err := private.FinishRebuildRelationClosures(ctx); err != nil {
				return err
			}
			if err := private.W3ProductHeld(ctx, "before-restore"); err != nil {
				return err
			}
			if err := w3ProductRun("RestoreRebuildDeclarations", func() error {
				return private.RestoreRebuildDeclarations(ctx)
			}); err != nil {
				return err
			}
			if err := private.W3ProductPrivate(ctx, "post-restore", true); err != nil {
				return err
			}
			if err := private.CheckRebuildIsolationCoverage(deferred); err != nil {
				return err
			}
			relationsDir := filepath.Join(lease, store_pebble.StageRelations.String())
			if err := os.Mkdir(relationsDir, 0o700); err != nil {
				return err
			}
			w3DonePrepareRelations := w3ProductStage("PrepareRelations")
			relations, err := private.PrepareRelations(ctx, relationsDir, counts.fileGraphBase, reader.extractorOf)
			err = w3DonePrepareRelations(err)
			if err != nil {
				return err
			}
			w3DoneRetainRelations := w3ProductStage("RetainRelations")
			base, err := private.RetainRelations(ctx, counts.fileGraphBase, relations)
			err = w3DoneRetainRelations(err)
			if err != nil {
				return err
			}
			if err := send(relations); err != nil {
				return err
			}
			contractsDir := filepath.Join(lease, store_pebble.StageContracts.String())
			if err := os.Mkdir(contractsDir, 0o700); err != nil {
				return err
			}
			w3DoneSealContracts := w3ProductStage("sealContracts")
			contractTables, err = seal(contractsDir, base)
			err = w3DoneSealContracts(err)
			return err
		})
	})
	if err != nil {
		return err
	}
	if err := w3ProductResult("contractSourceCapture", stats); err != nil {
		return err
	}
	if err := w3ProductResult("isolationAffectedOmissions", isolationAffected); err != nil {
		return err
	}
	logger.Info("rebuild contract source capture",
		zap.Int("records", stats.Records), zap.Int("peak_batch_bytes", stats.PeakBatchBytes),
		zap.Int("spill_runs", stats.SpillRuns), zap.Int64("spill_bytes", stats.SpillBytes),
		zap.Uint64("isolation_affected_omissions", isolationAffected))
	if err := send(contractTables); err != nil {
		return err
	}
	derivedDir := filepath.Join(lease, store_pebble.StageDerived.String())
	if err := os.Mkdir(derivedDir, 0o700); err != nil {
		return err
	}
	w3DonePrepareDeferredDerived := w3ProductStage("PrepareDeferredDerived")
	derived, err := store_pebble.PrepareDeferredDerived(derivedDir, contractTables)
	err = w3DonePrepareDeferredDerived(err)
	if err != nil {
		return err
	}
	if err := send(derived); err != nil {
		return err
	}
	searchDir := filepath.Join(lease, store_pebble.StageSearch.String())
	if err := os.Mkdir(searchDir, 0o700); err != nil {
		return err
	}
	w3DonePrepareRebuildSearch := w3ProductStage("prepareRebuildSearch")
	search, err := idx.prepareRebuildSearch(ctx, private, searchDir, derived.Witness, req.Incarnation, req.ProjectName)
	err = w3DonePrepareRebuildSearch(err)
	if err != nil {
		return err
	}
	if err := send(search); err != nil {
		return err
	}
	return w3OptionAWrite(link.SpillBytes)
}

// runRebuildPrivateTail preserves the native post-contract-ID turn order.
func (idx *Indexer) runRebuildPrivateTail(ctx context.Context, lease string, private *store_pebble.BuildStore,
	req rebuildBuildRequest, cfg config.IndexConfig, counts *rebuildParsedCounts, classifications map[string]rebuildClassificationFact,
	exactCheckout bool, earlyIDs rebuildEarlyContractIDs, logger *zap.Logger,
) error {
	receipts := counts.census.receipts
	skips := selectRebuildCheckedSkips(classifications, exactCheckout)
	if err := w3ProductRun("runRebuildTestFiles", func() error {
		return runRebuildTestFiles(ctx, private, receipts, skips)
	}); err != nil {
		return err
	}
	if err := w3ProductRun("runRebuildTestSymbols", func() error {
		return runRebuildTestSymbols(ctx, private, receipts)
	}); err != nil {
		return err
	}
	// The hierarchy entry-point predecessor stamps only C# type metadata;
	// neither capability election reads it.
	w3DoneRebuildCapabilities := w3ProductStage("RebuildCapabilities")
	receiverRules := rebuildReceiverRules()
	receiverRules.W3MeasureSort = store_pebble.W3OptionAActive()
	capability, err := private.RebuildCapabilities(ctx, receipts, processExecMechanism, rebuildProcessImport,
		receiverRules, 1<<20)
	err = w3DoneRebuildCapabilities(err)
	if err != nil {
		return err
	}
	if store_pebble.W3OptionAActive() {
		w3OptionAReceiverProof = w3OptionAReceiver{
			ThresholdBytes: 1 << 20, ChargedBytes: capability.MaxSpilledSortInputBytes,
			MaxChargedBytes: capability.MaxChargedSortBytes, SpillBytes: capability.MaxSpilledSortPhysicalBytes,
		}
	}
	if err := w3ProductResult("RebuildCapabilities", map[string]uint64{
		"Facts": capability.Facts, "Rounds": capability.Rounds, "RoundBound": capability.RoundBound,
		"Emitted": capability.Emitted, "SpillBytes": capability.SpillBytes, "Matches": capability.Matches,
		"MaxChargedSortBytes": capability.MaxChargedSortBytes, "MaxSpilledSortInputBytes": capability.MaxSpilledSortInputBytes,
		"MaxSpilledSortPhysicalBytes": capability.MaxSpilledSortPhysicalBytes,
	}); err != nil {
		return err
	}
	logger.Info("rebuild capabilities applied to private build",
		zap.Uint64("receiver_facts", capability.Facts),
		zap.Uint64("receiver_rounds", capability.Rounds),
		zap.Uint64("receiver_round_bound", capability.RoundBound),
		zap.Uint64("receiver_matches", capability.Matches),
		zap.Uint64("receiver_claims", capability.Emitted),
		zap.Uint64("receiver_spill_bytes", capability.SpillBytes))
	if exactCheckout {
		namespace, err := openRebuildResolverNamespace(ctx, lease, rebuildDigest(req.Witness.FrozenInputs))
		if err != nil {
			return err
		}
		predecessors := rebuildClonePredecessors{
			namespace: namespace, fileClaims: &counts.claims, contracts: earlyIDs, heldCloneByLanguage: counts.census.heldCloneByLanguage,
		}
		// Native cold detection still banks pre-signed callables when raw
		// clone extraction is disabled.
		w3DoneApplyRebuildCloneRelations := w3ProductStage("applyRebuildCloneRelations")
		stats, err := applyRebuildCloneRelations(ctx, private, receipts, predecessors, cfg.Coverage.ClonesThreshold())
		err = w3DoneApplyRebuildCloneRelations(err)
		if err == nil { err = w3ProductResult("applyRebuildCloneRelations", stats) }
		if err != nil {
			return err
		}
		logger.Info("rebuild clone relations applied to private build",
			zap.Int("raw_bodies", stats.Signatures.Corpus),
			zap.Int("kept_signatures", stats.Signatures.Kept),
			zap.Int("signed_only", stats.Signatures.Signed),
			zap.Uint64("clone_pairs", stats.Direct.Pairs),
			zap.Int("diffused_pairs", stats.Diffused),
			zap.Bool("diffusion_capped", stats.DiffusionCapped),
			zap.Uint64("claim_scratch_bytes", stats.Signatures.Claims.ScratchBytes),
			zap.Uint64("claim_observed_pending_flush_bytes", stats.Signatures.Claims.SpillBytes),
			zap.Uint64("claim_peak_row_bytes", stats.Signatures.Claims.PeakRowBytes))
		// Positions 1–12 preserve node Language, Kind and Name used by the live
		// KMP and RN/Expo gates. Temporal can stamp node metadata.
		requestedSelection := idx.frameworkSynthesizerSelection().WithRebuildEarlyContractIDs(earlyIDs)
		w3DoneFreezeRebuildFrameworkFamilyGate := w3ProductStage("FreezeRebuildFrameworkFamilyGate")
		familyGate, err := resolver.FreezeRebuildFrameworkFamilyGate(ctx, private.RebuildView(), requestedSelection)
		err = w3DoneFreezeRebuildFrameworkFamilyGate(err)
		if err != nil {
			return err
		}
		w3DoneFreezeRebuildGDScriptReceiverGate := w3ProductStage("FreezeRebuildGDScriptReceiverGate")
		gdReceiverGate, err := resolver.FreezeRebuildGDScriptReceiverGate(ctx, private.RebuildView(), requestedSelection)
		err = w3DoneFreezeRebuildGDScriptReceiverGate(err)
		if err != nil {
			return err
		}
		w3DoneFreezeRebuildFrameworkSelection := w3ProductStage("FreezeRebuildFrameworkSelection")
		selection, err := resolver.FreezeRebuildFrameworkSelection(ctx, private.RebuildView(), requestedSelection)
		err = w3DoneFreezeRebuildFrameworkSelection(err)
		if err != nil {
			return err
		}
		language := func(file string) string {
			raw := counts.census.originByGraphPath[file]
			if id := counts.census.byPath[raw]; id != "" {
				return id
			}
			fact := classifications[raw]
			if fact.sizeSkipped() || fact.ContentSkipReason != "" {
				return fact.Language
			}
			return ""
		}
		if err := w3ProductRun("FreezeRebuildFnPointerInputs", func() error {
			return resolver.FreezeRebuildFnPointerInputs(ctx, private, selection)
		}); err != nil {
			return err
		}
		if err := w3ProductRun("FreezeRebuildMacroExpansionInputs", func() error {
			return resolver.FreezeRebuildMacroExpansionInputs(ctx, private, receipts, selection)
		}); err != nil {
			return err
		}
		if err := w3ProductRun("FreezeRebuildReactResolveInputs", func() error {
			return resolver.FreezeRebuildReactResolveInputs(ctx, private, selection)
		}); err != nil {
			return err
		}
		if err := w3ProductRun("FreezeRebuildFastAPIInputs", func() error {
			return resolver.FreezeRebuildFastAPIInputs(ctx, private, selection)
		}); err != nil {
			return err
		}
		if err := w3ProductRun("FreezeRebuildRailsInputs", func() error {
			return resolver.FreezeRebuildRailsInputs(ctx, private, selection)
		}); err != nil {
			return err
		}
		if err := w3ProductRun("FreezeRebuildUIKitInputs", func() error {
			return resolver.FreezeRebuildUIKitInputs(ctx, private, selection)
		}); err != nil {
			return err
		}
		if err := w3ProductRun("FreezeRebuildFactoryChainInputs", func() error {
			return resolver.FreezeRebuildFactoryChainInputs(ctx, private, selection)
		}); err != nil {
			return err
		}
		if err := w3ProductEarlyIDs("pre-framework-1", earlyIDs); err != nil {
			return err
		}
		if err := private.W3ProductPrivate(ctx, "pre-framework-1", true); err != nil {
			return err
		}
		w3DoneRunRebuildGRPC := w3ProductStage("RunRebuildGRPC")
		grpc, err := resolver.RunRebuildGRPC(ctx, private, receipts, selection)
		err = w3DoneRunRebuildGRPC(err)
		if err == nil { err = w3ProductResult("RunRebuildGRPC", grpc) }
		if err != nil {
			return err
		}
		if grpc.Stubs != 0 {
			logger.Info("rebuild gRPC applied to private build",
				zap.Uint64("stubs", grpc.Stubs),
				zap.Uint64("registrations", grpc.Registrations),
				zap.Uint64("resolved", grpc.Resolved),
				zap.Uint64("moves", grpc.Moves))
		}
		w3DoneRunRebuildTemporal := w3ProductStage("RunRebuildTemporal")
		temporal, err := resolver.RunRebuildTemporal(ctx, private, receipts, selection, w3ProductSpill())
		err = w3DoneRunRebuildTemporal(err)
		if err == nil { err = w3ProductResult("RunRebuildTemporal", temporal) }
		if err != nil {
			return err
		}
		if temporal.WrapperRounds != 0 {
			logger.Info("rebuild Temporal applied to private build",
				zap.Int("wrapper_rounds", temporal.WrapperRounds),
				zap.Bool("wrapper_capped", temporal.WrapperCapped),
				zap.Uint64("wrapper_stubs", temporal.Wrappers),
				zap.Uint64("resolved", temporal.Resolved),
				zap.Uint64("moves", temporal.Moves),
				zap.Uint64("spill_bytes", temporal.SpillBytes))
		}
		if err := resolver.MarkRebuildFrameworkIsolation(ctx, private, requestedSelection, selection, resolver.SynthEventChannel, language, receipts); err != nil {
			return err
		}
		w3DoneRunRebuildEventChannel := w3FR47PendingStage("RunRebuildEventChannel", private)
		eventChannel, err := resolver.RunRebuildEventChannel(ctx, private, receipts, selection)
		err = w3DoneRunRebuildEventChannel(err)
		if err == nil { err = w3ProductResult("RunRebuildEventChannel", eventChannel) }
		if err != nil {
			return err
		}
		if eventChannel.Pairs != 0 {
			logger.Info("rebuild event channel applied to private build",
				zap.Uint64("pairs", eventChannel.Pairs))
		}
		w3DoneRunRebuildSwiftObjC := w3ProductStage("RunRebuildSwiftObjC")
		swiftObjC, err := resolver.RunRebuildSwiftObjC(ctx, private, receipts, selection)
		err = w3DoneRunRebuildSwiftObjC(err)
		if err == nil { err = w3ProductResult("RunRebuildSwiftObjC", swiftObjC) }
		if err != nil {
			return err
		}
		if swiftObjC.Edges != 0 {
			logger.Info("rebuild Swift/ObjC applied to private build",
				zap.Uint64("edges", swiftObjC.Edges))
		}
		if err := resolver.MarkRebuildFrameworkIsolation(ctx, private, requestedSelection, selection, resolver.SynthReactNative, language, receipts); err != nil {
			return err
		}
		if err := private.W3ProductPrivate(ctx, "pre-05", false); err != nil {
			return err
		}
		w3DoneRunRebuildReactNativeBridge := w3FR47PendingStage("RunRebuildReactNativeBridge", private)
		reactNative, err := resolver.RunRebuildReactNativeBridge(ctx, private, receipts, selection)
		err = w3DoneRunRebuildReactNativeBridge(err)
		if err == nil { err = w3ProductResult("RunRebuildReactNativeBridge", reactNative) }
		if err != nil {
			return err
		}
		if reactNative.Edges != 0 {
			logger.Info("rebuild React Native bridge applied to private build",
				zap.Uint64("edges", reactNative.Edges))
		}
		if err := private.W3ProductPrivate(ctx, "post-05", false); err != nil {
			return err
		}
		w3DoneRunRebuildReactNativeNativePairing := w3ProductStage("RunRebuildReactNativeNativePairing")
		nativePairing, err := resolver.RunRebuildReactNativeNativePairing(ctx, private, receipts, selection)
		err = w3DoneRunRebuildReactNativeNativePairing(err)
		if err == nil { err = w3ProductResult("RunRebuildReactNativeNativePairing", nativePairing) }
		if err != nil {
			return err
		}
		if nativePairing.Edges != 0 {
			logger.Info("rebuild React Native native pairing applied to private build",
				zap.Uint64("edges", nativePairing.Edges))
		}
		w3DoneRunRebuildObserver := w3FR47PendingStage("RunRebuildObserver", private)
		observer, err := resolver.RunRebuildObserver(ctx, private, receipts, selection)
		err = w3DoneRunRebuildObserver(err)
		if err == nil { err = w3ProductResult("RunRebuildObserver", observer) }
		if err != nil {
			return err
		}
		if observer.Edges != 0 {
			logger.Info("rebuild Observer applied to private build",
				zap.Uint64("edges", observer.Edges))
		}
		w3DoneRunRebuildClosureCollection := w3ProductStage("RunRebuildClosureCollection")
		closureCollection, err := resolver.RunRebuildClosureCollection(ctx, private, receipts, selection)
		err = w3DoneRunRebuildClosureCollection(err)
		if err == nil { err = w3ProductResult("RunRebuildClosureCollection", closureCollection) }
		if err != nil {
			return err
		}
		if closureCollection.Edges != 0 {
			logger.Info("rebuild closure collection applied to private build",
				zap.Uint64("edges", closureCollection.Edges))
		}
		w3DoneRunRebuildReactSetState := w3FR47PendingStage("RunRebuildReactSetState", private)
		reactSetState, err := resolver.RunRebuildReactSetState(ctx, private, receipts, selection)
		err = w3DoneRunRebuildReactSetState(err)
		if err == nil { err = w3ProductResult("RunRebuildReactSetState", reactSetState) }
		if err != nil {
			return err
		}
		if reactSetState.Edges != 0 {
			logger.Info("rebuild React setState applied to private build",
				zap.Uint64("edges", reactSetState.Edges))
		}
		w3DoneRunRebuildFlutterSetState := w3FR47PendingStage("RunRebuildFlutterSetState", private)
		flutterSetState, err := resolver.RunRebuildFlutterSetState(ctx, private, receipts, selection)
		err = w3DoneRunRebuildFlutterSetState(err)
		if err == nil { err = w3ProductResult("RunRebuildFlutterSetState", flutterSetState) }
		if err != nil {
			return err
		}
		if flutterSetState.Edges != 0 {
			logger.Info("rebuild Flutter setState applied to private build",
				zap.Uint64("edges", flutterSetState.Edges))
		}
		w3DoneRunRebuildKMPExpectActual := w3ProductStage("RunRebuildKMPExpectActual")
		kmp, err := resolver.RunRebuildKMPExpectActual(ctx, private, receipts, selection)
		err = w3DoneRunRebuildKMPExpectActual(err)
		if err == nil { err = w3ProductResult("RunRebuildKMPExpectActual", kmp) }
		if err != nil {
			return err
		}
		if kmp.Edges != 0 {
			logger.Info("rebuild KMP expect/actual applied to private build",
				zap.Uint64("edges", kmp.Edges))
		}
		if err := resolver.MarkRebuildFrameworkIsolation(ctx, private, requestedSelection, selection, resolver.SynthExpoModules, language, receipts); err != nil {
			return err
		}
		if err := private.W3ProductPrivate(ctx, "pre-12", false); err != nil {
			return err
		}
		w3DoneRunRebuildExpoModuleBridge := w3ProductStage("RunRebuildExpoModuleBridge")
		expoModules, err := resolver.RunRebuildExpoModuleBridge(ctx, private, receipts, selection)
		err = w3DoneRunRebuildExpoModuleBridge(err)
		if err == nil { err = w3ProductResult("RunRebuildExpoModuleBridge", expoModules) }
		if err != nil {
			return err
		}
		if expoModules.Edges != 0 {
			logger.Info("rebuild Expo module bridge applied to private build",
				zap.Uint64("edges", expoModules.Edges))
		}
		if err := resolver.MarkRebuildFrameworkIsolation(ctx, private, requestedSelection, selection, resolver.SynthFabric, language, receipts); err != nil {
			return err
		}
		if err := private.W3ProductPrivate(ctx, "post-12-pre-13", false); err != nil {
			return err
		}
		w3DoneRunRebuildFabric := w3ProductStage("RunRebuildFabric")
		fabric, err := resolver.RunRebuildFabric(ctx, private, receipts, selection)
		err = w3DoneRunRebuildFabric(err)
		if err == nil { err = w3ProductResult("RunRebuildFabric", fabric) }
		if err != nil {
			return err
		}
		if fabric.Edges != 0 {
			logger.Info("rebuild Fabric applied to private build",
				zap.Uint64("edges", fabric.Edges))
		}
		if err := private.W3ProductPrivate(ctx, "post-13-pre-14", false); err != nil {
			return err
		}
		w3DoneRunRebuildMyBatis := w3ProductStage("RunRebuildMyBatis")
		mybatis, err := resolver.RunRebuildMyBatis(ctx, private, receipts, selection)
		err = w3DoneRunRebuildMyBatis(err)
		if err == nil { err = w3ProductResult("RunRebuildMyBatis", mybatis) }
		if err != nil {
			return err
		}
		if mybatis.Stubs != 0 {
			logger.Info("rebuild MyBatis applied to private build",
				zap.Uint64("stubs", mybatis.Stubs), zap.Uint64("resolved", mybatis.Resolved),
				zap.Uint64("moves", mybatis.Moves))
		}
		if err := resolver.MarkRebuildFrameworkIsolation(ctx, private, requestedSelection, selection, resolver.SynthSQLCallsite, language, receipts); err != nil {
			return err
		}
		if err := private.W3ProductPrivate(ctx, "post-14-pre-15", false); err != nil {
			return err
		}
		w3DoneRunRebuildSQLCallsites := w3ProductStage("RunRebuildSQLCallsites")
		sqlCallsite, err := resolver.RunRebuildSQLCallsites(ctx, private, receipts, selection)
		err = w3DoneRunRebuildSQLCallsites(err)
		if err == nil { err = w3ProductResult("RunRebuildSQLCallsites", sqlCallsite) }
		if err != nil {
			return err
		}
		if sqlCallsite.Stubs != 0 {
			logger.Info("rebuild SQL callsite applied to private build",
				zap.Uint64("stubs", sqlCallsite.Stubs), zap.Uint64("resolved", sqlCallsite.Resolved),
				zap.Uint64("moves", sqlCallsite.Moves))
		}
		if err := private.W3ProductPrivate(ctx, "post-15", false); err != nil {
			return err
		}
		w3DoneRunRebuildStoreFactory := w3FR47PendingStage("RunRebuildStoreFactory", private)
		storeFactory, err := resolver.RunRebuildStoreFactory(ctx, private, receipts, selection)
		err = w3DoneRunRebuildStoreFactory(err)
		if err == nil { err = w3ProductResult("RunRebuildStoreFactory", storeFactory) }
		if err != nil {
			return err
		}
		if storeFactory.Stubs != 0 {
			logger.Info("rebuild Store Factory applied to private build",
				zap.Uint64("stubs", storeFactory.Stubs), zap.Uint64("resolved", storeFactory.Resolved),
				zap.Uint64("moves", storeFactory.Moves))
		}
		w3DoneRunRebuildReduxThunk := w3FR47PendingStage("RunRebuildReduxThunk", private)
		reduxThunk, err := resolver.RunRebuildReduxThunk(ctx, private, receipts, selection)
		err = w3DoneRunRebuildReduxThunk(err)
		if err == nil { err = w3ProductResult("RunRebuildReduxThunk", reduxThunk) }
		if err != nil {
			return err
		}
		if reduxThunk.Stubs != 0 {
			logger.Info("rebuild Redux Thunk applied to private build",
				zap.Uint64("stubs", reduxThunk.Stubs), zap.Uint64("resolved", reduxThunk.Resolved),
				zap.Uint64("moves", reduxThunk.Moves))
		}
		w3DoneRunRebuildNgRxEffect := w3FR47PendingStage("RunRebuildNgRxEffect", private)
		ngrxEffect, err := resolver.RunRebuildNgRxEffect(ctx, private, receipts, selection)
		err = w3DoneRunRebuildNgRxEffect(err)
		if err == nil { err = w3ProductResult("RunRebuildNgRxEffect", ngrxEffect) }
		if err != nil {
			return err
		}
		if ngrxEffect.Stubs != 0 {
			logger.Info("rebuild NgRx Effect applied to private build",
				zap.Uint64("stubs", ngrxEffect.Stubs), zap.Uint64("resolved", ngrxEffect.Resolved),
				zap.Uint64("moves", ngrxEffect.Moves))
		}
		w3DoneRunRebuildObjectRegistry := w3FR47PendingStage("RunRebuildObjectRegistry", private)
		objectRegistry, err := resolver.RunRebuildObjectRegistry(ctx, private, receipts, selection)
		err = w3DoneRunRebuildObjectRegistry(err)
		if err == nil { err = w3ProductResult("RunRebuildObjectRegistry", objectRegistry) }
		if err != nil {
			return err
		}
		if objectRegistry.Stubs != 0 {
			logger.Info("rebuild Object Registry applied to private build",
				zap.Uint64("stubs", objectRegistry.Stubs), zap.Uint64("resolved", objectRegistry.Resolved),
				zap.Uint64("moves", objectRegistry.Moves))
		}
		w3DoneRunRebuildRTKQuery := w3FR47PendingStage("RunRebuildRTKQuery", private)
		rtkQuery, err := resolver.RunRebuildRTKQuery(ctx, private, receipts, selection)
		err = w3DoneRunRebuildRTKQuery(err)
		if err == nil { err = w3ProductResult("RunRebuildRTKQuery", rtkQuery) }
		if err != nil {
			return err
		}
		if rtkQuery.Moves != 0 {
			logger.Info("rebuild RTK Query applied to private build",
				zap.Uint64("resolved", rtkQuery.Resolved), zap.Uint64("moves", rtkQuery.Moves))
		}
		if err := resolver.MarkRebuildFrameworkIsolation(ctx, private, requestedSelection, selection, resolver.SynthVuexDispatch, language, receipts); err != nil {
			return err
		}
		w3DoneRunRebuildVuexDispatch := w3FR47PendingStage("RunRebuildVuexDispatch", private)
		vuexDispatch, err := resolver.RunRebuildVuexDispatch(ctx, private, receipts, selection)
		err = w3DoneRunRebuildVuexDispatch(err)
		if err == nil { err = w3ProductResult("RunRebuildVuexDispatch", vuexDispatch) }
		if err != nil {
			return err
		}
		if vuexDispatch.Stubs != 0 {
			logger.Info("rebuild Vuex Dispatch applied to private build",
				zap.Uint64("stubs", vuexDispatch.Stubs), zap.Uint64("resolved", vuexDispatch.Resolved),
				zap.Uint64("moves", vuexDispatch.Moves))
		}
		w3DoneRunRebuildCelery := w3ProductStage("RunRebuildCelery")
		celery, err := resolver.RunRebuildCelery(ctx, private, receipts, selection)
		err = w3DoneRunRebuildCelery(err)
		if err == nil { err = w3ProductResult("RunRebuildCelery", celery) }
		if err != nil {
			return err
		}
		if celery.Stubs != 0 {
			logger.Info("rebuild Celery applied to private build",
				zap.Uint64("stubs", celery.Stubs), zap.Uint64("resolved", celery.Resolved),
				zap.Uint64("moves", celery.Moves))
		}
		w3DoneRunRebuildSpringEvents := w3ProductStage("RunRebuildSpringEvents")
		spring, err := resolver.RunRebuildSpringEvents(ctx, private, receipts, selection)
		err = w3DoneRunRebuildSpringEvents(err)
		if err == nil { err = w3ProductResult("RunRebuildSpringEvents", spring) }
		if err != nil {
			return err
		}
		if spring.Stubs != 0 {
			logger.Info("rebuild Spring events applied to private build",
				zap.Uint64("stubs", spring.Stubs), zap.Uint64("resolved", spring.Resolved),
				zap.Uint64("moves", spring.Moves), zap.Uint64("adds", spring.Adds))
		}
		w3DoneRunRebuildMediatR := w3ProductStage("RunRebuildMediatR")
		mediatr, err := resolver.RunRebuildMediatR(ctx, private, receipts, selection)
		err = w3DoneRunRebuildMediatR(err)
		if err == nil { err = w3ProductResult("RunRebuildMediatR", mediatr) }
		if err != nil {
			return err
		}
		if mediatr.Stubs != 0 {
			logger.Info("rebuild MediatR applied to private build",
				zap.Uint64("stubs", mediatr.Stubs), zap.Uint64("resolved", mediatr.Resolved),
				zap.Uint64("moves", mediatr.Moves), zap.Uint64("adds", mediatr.Adds))
		}
		w3DoneRunRebuildCSharpDIIfaces := w3ProductStage("RunRebuildCSharpDIIfaces")
		csharpDI, err := resolver.RunRebuildCSharpDIIfaces(ctx, private, receipts, selection)
		err = w3DoneRunRebuildCSharpDIIfaces(err)
		if err == nil { err = w3ProductResult("RunRebuildCSharpDIIfaces", csharpDI) }
		if err != nil {
			return err
		}
		if csharpDI != 0 {
			logger.Info("rebuild C# DI interfaces applied to private build", zap.Uint64("edges", csharpDI))
		}
		w3DoneRunRebuildCSharpIfaceDispatch := w3ProductStage("RunRebuildCSharpIfaceDispatch")
		csharpIface, err := resolver.RunRebuildCSharpIfaceDispatch(ctx, private, receipts, selection)
		err = w3DoneRunRebuildCSharpIfaceDispatch(err)
		if err == nil { err = w3ProductResult("RunRebuildCSharpIfaceDispatch", csharpIface) }
		if err != nil {
			return err
		}
		if csharpIface != 0 {
			logger.Info("rebuild C# interface dispatch applied to private build", zap.Uint64("edges", csharpIface))
		}
		w3DoneRunRebuildEFCoreModels := w3ProductStage("RunRebuildEFCoreModels")
		efModels, err := resolver.RunRebuildEFCoreModels(ctx, private, receipts, selection)
		err = w3DoneRunRebuildEFCoreModels(err)
		if err == nil { err = w3ProductResult("RunRebuildEFCoreModels", efModels) }
		if err != nil {
			return err
		}
		if efModels != 0 {
			logger.Info("rebuild EF Core models applied to private build", zap.Uint64("models", efModels))
		}
		w3DoneRunRebuildSidekiq := w3ProductStage("RunRebuildSidekiq")
		sidekiq, err := resolver.RunRebuildSidekiq(ctx, private, receipts, selection)
		err = w3DoneRunRebuildSidekiq(err)
		if err == nil { err = w3ProductResult("RunRebuildSidekiq", sidekiq) }
		if err != nil {
			return err
		}
		if sidekiq.Stubs != 0 {
			logger.Info("rebuild Sidekiq applied to private build",
				zap.Uint64("stubs", sidekiq.Stubs), zap.Uint64("resolved", sidekiq.Resolved),
				zap.Uint64("moves", sidekiq.Moves))
		}
		w3DoneRunRebuildLaravelEvent := w3ProductStage("RunRebuildLaravelEvent")
		laravel, err := resolver.RunRebuildLaravelEvent(ctx, private, receipts, selection)
		err = w3DoneRunRebuildLaravelEvent(err)
		if err == nil { err = w3ProductResult("RunRebuildLaravelEvent", laravel) }
		if err != nil {
			return err
		}
		if laravel.Stubs != 0 {
			logger.Info("rebuild Laravel event applied to private build",
				zap.Uint64("stubs", laravel.Stubs), zap.Uint64("resolved", laravel.Resolved),
				zap.Uint64("moves", laravel.Moves), zap.Uint64("adds", laravel.Adds))
		}
		w3DoneRunRebuildFnPointerStage := w3ProductStage("RunRebuildFnPointerStage")
		fnPointer, err := resolver.RunRebuildFnPointerStage(ctx, private, receipts, selection)
		err = w3DoneRunRebuildFnPointerStage(err)
		if err == nil { err = w3ProductResult("RunRebuildFnPointerStage", fnPointer) }
		if err != nil {
			return err
		}
		if fnPointer.Sweeps != 0 {
			logger.Info("rebuild function pointer applied to private build",
				zap.Uint64("resolved", fnPointer.Resolved), zap.Uint64("ref_moves", fnPointer.RefMoves),
				zap.Uint64("moves", fnPointer.CallMoves), zap.Uint64("adds", fnPointer.Adds),
				zap.Int("sweeps", fnPointer.Sweeps))
		}
		w3DoneRunRebuildMacroExpansion := w3ProductStage("RunRebuildMacroExpansion")
		macroExpansion, err := resolver.RunRebuildMacroExpansion(ctx, private, receipts, selection)
		err = w3DoneRunRebuildMacroExpansion(err)
		if err == nil { err = w3ProductResult("RunRebuildMacroExpansion", macroExpansion) }
		if err != nil {
			return err
		}
		if macroExpansion.Sites != 0 {
			logger.Info("rebuild macro expansion applied to private build",
				zap.Uint64("sites", macroExpansion.Sites), zap.Uint64("owned", macroExpansion.Owned),
				zap.Uint64("adds", macroExpansion.Adds))
		}
		w3DoneRunRebuildGinMiddleware := w3FR47PendingStage("RunRebuildGinMiddleware", private)
		ginOffers, err := resolver.RunRebuildGinMiddleware(ctx, private, receipts, selection)
		err = w3DoneRunRebuildGinMiddleware(err)
		if err == nil { err = w3ProductResult("RunRebuildGinMiddleware", map[string]uint64{"Offers": ginOffers}) }
		if err != nil {
			return err
		}
		if ginOffers != 0 {
			logger.Info("rebuild Gin middleware applied to private build", zap.Uint64("offers", ginOffers))
		}
		w3DoneRunRebuildExpress := w3FR47PendingStage("RunRebuildExpress", private)
		express, err := resolver.RunRebuildExpress(ctx, private, receipts, selection)
		err = w3DoneRunRebuildExpress(err)
		if err == nil { err = w3ProductResult("RunRebuildExpress", express) }
		if err != nil {
			return err
		}
		if express.Stubs != 0 {
			logger.Info("rebuild Express applied to private build",
				zap.Uint64("stubs", express.Stubs), zap.Uint64("moves", express.Moves))
		}
		w3DoneRunRebuildReactResolve := w3FR47PendingStage("RunRebuildReactResolve", private)
		reactResolveMoves, err := resolver.RunRebuildReactResolve(ctx, private, receipts, selection)
		err = w3DoneRunRebuildReactResolve(err)
		if err == nil { err = w3ProductResult("RunRebuildReactResolve", map[string]uint64{"Moves": reactResolveMoves}) }
		if err != nil {
			return err
		}
		if reactResolveMoves != 0 {
			logger.Info("rebuild React hooks and context applied to private build", zap.Uint64("moves", reactResolveMoves))
		}
		w3DoneRunRebuildFastAPI := w3ProductStage("RunRebuildFastAPI")
		fastapiMoves, err := resolver.RunRebuildFastAPI(ctx, private, receipts, selection)
		err = w3DoneRunRebuildFastAPI(err)
		if err == nil { err = w3ProductResult("RunRebuildFastAPI", fastapiMoves) }
		if err != nil {
			return err
		}
		if fastapiMoves != 0 {
			logger.Info("rebuild FastAPI applied to private build", zap.Uint64("moves", fastapiMoves))
		}
		w3DoneRunRebuildRails := w3ProductStage("RunRebuildRails")
		rails, err := resolver.RunRebuildRails(ctx, private, receipts, selection)
		err = w3DoneRunRebuildRails(err)
		if err == nil { err = w3ProductResult("RunRebuildRails", rails) }
		if err != nil {
			return err
		}
		if rails.Stubs != 0 {
			logger.Info("rebuild Rails applied to private build",
				zap.Uint64("stubs", rails.Stubs), zap.Uint64("moves", rails.Moves))
		}
		w3DoneRunRebuildGodotAutoload := w3ProductStage("RunRebuildGodotAutoload")
		godotAutoloadMoves, err := resolver.RunRebuildGodotAutoload(ctx, private, receipts, selection)
		err = w3DoneRunRebuildGodotAutoload(err)
		if err == nil { err = w3ProductResult("RunRebuildGodotAutoload", godotAutoloadMoves) }
		if err != nil {
			return err
		}
		if godotAutoloadMoves != 0 {
			logger.Info("rebuild Godot autoload applied to private build", zap.Uint64("moves", godotAutoloadMoves))
		}
		w3DoneRunRebuildGodotPreloadAlias := w3ProductStage("RunRebuildGodotPreloadAlias")
		godotPreloadMoves, err := resolver.RunRebuildGodotPreloadAlias(ctx, private, receipts, selection)
		err = w3DoneRunRebuildGodotPreloadAlias(err)
		if err == nil { err = w3ProductResult("RunRebuildGodotPreloadAlias", godotPreloadMoves) }
		if err != nil {
			return err
		}
		if godotPreloadMoves != 0 {
			logger.Info("rebuild Godot preload alias applied to private build", zap.Uint64("moves", godotPreloadMoves))
		}
		w3DoneRunRebuildSwiftUI := w3ProductStage("RunRebuildSwiftUI")
		swiftuiMoves, err := resolver.RunRebuildSwiftUI(ctx, private, receipts, selection)
		err = w3DoneRunRebuildSwiftUI(err)
		if err == nil { err = w3ProductResult("RunRebuildSwiftUI", swiftuiMoves) }
		if err != nil {
			return err
		}
		if swiftuiMoves != 0 {
			logger.Info("rebuild SwiftUI applied to private build", zap.Uint64("moves", swiftuiMoves))
		}
		w3DoneRunRebuildUIKit := w3ProductStage("RunRebuildUIKit")
		uikitMoves, err := resolver.RunRebuildUIKit(ctx, private, receipts, selection)
		err = w3DoneRunRebuildUIKit(err)
		if err == nil { err = w3ProductResult("RunRebuildUIKit", uikitMoves) }
		if err != nil {
			return err
		}
		if uikitMoves != 0 {
			logger.Info("rebuild UIKit applied to private build", zap.Uint64("moves", uikitMoves))
		}
		w3DoneRunRebuildVapor := w3ProductStage("RunRebuildVapor")
		vaporMoves, err := resolver.RunRebuildVapor(ctx, private, receipts, selection)
		err = w3DoneRunRebuildVapor(err)
		if err == nil { err = w3ProductResult("RunRebuildVapor", vaporMoves) }
		if err != nil {
			return err
		}
		if vaporMoves != 0 {
			logger.Info("rebuild Vapor applied to private build", zap.Uint64("moves", vaporMoves))
		}
		w3DoneRunRebuildGoFrame := w3FR47PendingStage("RunRebuildGoFrame", private)
		goFrameMoves, err := resolver.RunRebuildGoFrame(ctx, private, receipts, selection)
		err = w3DoneRunRebuildGoFrame(err)
		if err == nil { err = w3ProductResult("RunRebuildGoFrame", map[string]uint64{"Moves": goFrameMoves}) }
		if err != nil {
			return err
		}
		if goFrameMoves != 0 {
			logger.Info("rebuild GoFrame applied to private build", zap.Uint64("moves", goFrameMoves))
		}
		if err := resolver.MarkRebuildFrameworkIsolation(ctx, private, requestedSelection, selection, resolver.SynthSvelteKitLoad, language, receipts); err != nil {
			return err
		}
		w3DoneRunRebuildSvelteKitLoad := w3FR47PendingStage("RunRebuildSvelteKitLoad", private)
		svelteKitAdds, err := resolver.RunRebuildSvelteKitLoad(ctx, private, receipts, selection, rebuildCheckedSkips(skips))
		err = w3DoneRunRebuildSvelteKitLoad(err)
		if err == nil { err = w3ProductResult("RunRebuildSvelteKitLoad", map[string]uint64{"Adds": svelteKitAdds}) }
		if err != nil {
			return err
		}
		if svelteKitAdds != 0 {
			logger.Info("rebuild SvelteKit load applied to private build", zap.Uint64("adds", svelteKitAdds))
		}
		w3DoneRunRebuildFactoryChain := w3FR47PendingStage("RunRebuildFactoryChain", private)
		factoryMoves, err := resolver.RunRebuildFactoryChain(ctx, private, receipts, selection)
		err = w3DoneRunRebuildFactoryChain(err)
		if err == nil { err = w3ProductResult("RunRebuildFactoryChain", map[string]uint64{"Moves": factoryMoves}) }
		if err != nil {
			return err
		}
		if factoryMoves != 0 {
			logger.Info("rebuild factory chain applied to private build", zap.Uint64("moves", factoryMoves))
		}
		w3DoneRunRebuildFnValueCallbacks := w3FR47PendingStage("RunRebuildFnValueCallbacks", private)
		fnValueAdds, err := resolver.RunRebuildFnValueCallbacks(ctx, private, receipts, selection)
		err = w3DoneRunRebuildFnValueCallbacks(err)
		if err == nil { err = w3ProductResult("RunRebuildFnValueCallbacks", map[string]uint64{"Adds": fnValueAdds}) }
		if err != nil {
			return err
		}
		if fnValueAdds != 0 {
			logger.Info("rebuild function-value callbacks applied to private build", zap.Uint64("adds", fnValueAdds))
		}
		w3DoneRunRebuildValueRefs := w3FR47PendingStage("RunRebuildValueRefs", private)
		valueRefMoves, err := resolver.RunRebuildValueRefs(ctx, private, receipts, selection)
		err = w3DoneRunRebuildValueRefs(err)
		if err == nil { err = w3ProductResult("RunRebuildValueRefs", map[string]uint64{"Moves": valueRefMoves}) }
		if err != nil {
			return err
		}
		if valueRefMoves != 0 {
			logger.Info("rebuild value refs applied to private build", zap.Uint64("moves", valueRefMoves))
		}
		w3DoneRunRebuildFrameworkFamilyGate := w3FR47PendingStage("RunRebuildFrameworkFamilyGate", private)
		familyDrops, err := resolver.RunRebuildFrameworkFamilyGate(ctx, private, familyGate)
		err = w3DoneRunRebuildFrameworkFamilyGate(err)
		if err == nil { err = w3ProductResult("RunRebuildFrameworkFamilyGate", map[string]uint64{"Drops": familyDrops}) }
		if err != nil {
			return err
		}
		if familyDrops != 0 {
			logger.Info("rebuild framework family gate applied to private build", zap.Uint64("drops", familyDrops))
		}
		w3DoneRunRebuildDjangoDescriptor := w3FR47PendingStage("RunRebuildDjangoDescriptor", private)
		djangoClaims, err := resolver.RunRebuildDjangoDescriptor(ctx, private, receipts, requestedSelection)
		err = w3DoneRunRebuildDjangoDescriptor(err)
		if err == nil { err = w3ProductResult("RunRebuildDjangoDescriptor", map[string]uint64{"Claims": djangoClaims}) }
		if err != nil {
			return err
		}
		// Both gRPC and Django chooser turns have now returned successfully.
		rebuildfallbackaudit.Complete(rebuildfallbackaudit.V8)
		if djangoClaims != 0 {
			logger.Info("rebuild Django descriptor applied to private build", zap.Uint64("claims", djangoClaims))
		}
		w3DoneRunRebuildGDScriptReceiverGate := w3ProductStage("RunRebuildGDScriptReceiverGate")
		gdDemotions, err := resolver.RunRebuildGDScriptReceiverGate(ctx, private, gdReceiverGate)
		err = w3DoneRunRebuildGDScriptReceiverGate(err)
		if err == nil { err = w3ProductResult("RunRebuildGDScriptReceiverGate", gdDemotions) }
		if err != nil {
			return err
		}
		if gdDemotions != 0 {
			logger.Info("rebuild GDScript receiver gate applied to private build", zap.Uint64("demotions", gdDemotions))
		}
		rewriteNpm := rebuildExternalNpmRewrite(ctx, lease, rebuildDigest(req.Witness.FrozenInputs), counts.census, classifications, private)
		if err := private.W3ProductPrivate(ctx, "post-frameworks", true); err != nil {
			return err
		}
		w3DoneRunRebuildExternalCallSynthesis := w3FR47PendingStage("RunRebuildExternalCallSynthesis", private)
		externalCalls, err := resolver.RunRebuildExternalCallSynthesis(ctx, private, receipts, req.ExternalCallsEnabled, requestedSelection, selection, rewriteNpm)
		err = w3DoneRunRebuildExternalCallSynthesis(err)
		if err == nil { err = w3ProductResult("RunRebuildExternalCallSynthesis", map[string]uint64{"Calls": externalCalls}) }
		if err != nil {
			return err
		}
		if err := private.W3ProductPrivate(ctx, "post-external-calls", true); err != nil {
			return err
		}
		if externalCalls != 0 {
			logger.Info("rebuild external-call synthesis applied to private build", zap.Uint64("external_calls", externalCalls))
		}
	}
	if err := private.SettleRebuildPlatformCalls(ctx, func(p string) string {
		return counts.census.byPath[counts.census.originByGraphPath[p]]
	}); err != nil {
		return fmt.Errorf("settle platform calls: %w", err)
	}
	return nil
}

// selectRebuildCheckedSkips keeps deferred skip evidence out of every
// link-facing reader, including native filename-shaped framework roles.
func selectRebuildCheckedSkips(classifications map[string]rebuildClassificationFact, exactCheckout bool) map[string]rebuildClassificationFact {
	var skips map[string]rebuildClassificationFact
	for path, fact := range classifications {
		if exactCheckout && rebuildHoldsOutCheckedSkip(fact) {
			if skips == nil {
				skips = maps.Clone(classifications)
			}
			delete(skips, path)
		}
	}
	if skips == nil {
		return classifications
	}
	return skips
}
