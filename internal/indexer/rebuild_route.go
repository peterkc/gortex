package indexer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"

	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/excludes"
	"github.com/zzet/gortex/internal/gitcmd"
	"github.com/zzet/gortex/internal/gitstate"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/pathkey"
	"go.uber.org/zap"
)

// StartRebuildRoute captures current inputs for an already selected owner.
// The owner decides whether to use the checked head or launch the worker.
// root is the approved canonical checkout. leases is an existing private
// directory outside it.
func StartRebuildRoute(ctx context.Context, owner *store_pebble.LiveRoute, root string, cfg config.IndexConfig,
	logger *zap.Logger, exe string, args []string, leases string,
) error {
	return startRebuildRoute(ctx, owner, root, cfg, logger, exe, args, leases, nil, nil)
}

func startRebuildRoute(ctx context.Context, owner *store_pebble.LiveRoute, root string, cfg config.IndexConfig,
	logger *zap.Logger, exe string, args []string, leases string,
	seed func(store_pebble.HeadDigest) store_pebble.HeadDigest, process func(pid int, started bool),
) error {
	if runtime.GOOS == "windows" {
		return errRebuildBuildUnsupported
	}
	err := owner.Start(ctx, func(ctx context.Context) (store_pebble.RouteCheckoutIdentity, error) {
		return ObserveRebuildCheckout(ctx, root)
	}, func(ctx context.Context, consume func(store_pebble.Witness, store_pebble.RouteWorker) error) (err error) {
		src, err := source.NewFilesystemSource(pathkey.CanonicalExistingRoot(root))
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, src.Close()) }()
		reg := parser.NewRegistry()
		languages.RegisterAll(reg)
		languages.RegisterCustomGrammars(reg, cfg.Grammars, logger)
		languages.RegisterExtractorPlugins(reg, cfg.ExtractorPlugins, logger)
		languages.RegisterFallbackChunkers(reg, cfg.FallbackChunkers, logger)
		idx := &Indexer{registry: reg, config: cfg, logger: logger, transforms: newTransformPipeline(cfg.Transforms, reg, logger)}
		flat := excludes.NewWithIncludes(effectiveExcludePatterns(cfg.Exclude), cfg.Include)
		policy := freezeRebuildParsePolicy(src.FrozenRoot().Name(), cfg)
		base, err := idx.rebuildRouteRecipe(policy)
		if err != nil {
			return err
		}
		if seed != nil {
			base = seed(base)
		}
		req := rebuildBuildRequest{
			Root: src.FrozenRoot().Name(), Policy: policy,
			Witness: store_pebble.Witness{Recipe: base, Profile: store_pebble.FullProfile, Stage: store_pebble.StageManifest},
			// The checked worker has finite transform and receipt envelopes.
			Bounds:     rebuildTransformBounds{CaptureBytes: 64 << 10, FileBytes: 16 << 20},
			ParseLimit: 64 << 20,
		}
		return idx.captureRebuildCheckout(ctx, src, req, flat, true, leases, func(lease string, bound rebuildBuildRequest, inputs []rebuildInput) error {
			// The callback is synchronous: the lease remains live until the
			// owner skips or the real child exits and is reaped.
			return consume(bound.Witness, func(ctx context.Context, headDir, incarnation string, offer store_pebble.RouteOffer) error {
				bound.Incarnation = incarnation
				bound.ParseDir = filepath.Join(lease, "parse")
				bound.Recipes = rebuildRouteLanguageRecipes(bound.BaseRecipe, inputs)
				return runRebuildBuildOffers(ctx, exe, args, lease, headDir, bound, cfg, inputs, offer, process)
			})
		})
	})
	if err == nil {
		if fault := owner.WorkerError(); fault != nil {
			logger.Warn("rebuild worker fault after checked publication", zap.Error(fault))
		}
	}
	return err
}

// rebuildRouteRecipe uses the effective extractor versions, frozen parse
// policy and output settings as the base for sealRebuildBuildInputs. It never
// consults an earlier publication. The child still derives per-file receipts
// through rebuildExtractorRecipe.
func (idx *Indexer) rebuildRouteRecipe(policy rebuildParsePolicy) (store_pebble.HeadDigest, error) {
	versions := make(map[string]int, len(extractorVersions))
	for lang := range extractorVersions {
		versions[lang] = extractorVersionForLang(lang)
	}
	// The existing contract recipe binds effective EventBus and index
	// settings, including coverage and registered extractors. It excludes
	// execution strategy (Workers and DirtyChain).
	contract := idx.rebuildContractPolicy()
	encoded, err := json.Marshal(struct {
		Policy          rebuildParsePolicy
		Contract        []byte
		DefaultVersion  int
		Versions        map[string]int
		CaptureVersions []int
	}{policy, contract.suffix, extractorVersionForLang(""), versions, []int{
		postExtractionPolicyVersion, rebuildContractCaptureVersion, rebuildStreamingCaptureVersion,
		rebuildBuiltinReceiverCaptureVersion, rebuildJSTSModuleCaptureVersion, int(store_pebble.ContractParseFactsFormat),
	}})
	if err != nil {
		return store_pebble.HeadDigest{}, err
	}
	return store_pebble.HeadDigest(blake3.Sum256(encoded)), nil
}

func rebuildRouteLanguageRecipes(base store_pebble.HeadDigest, inputs []rebuildInput) map[string]rebuildDigest {
	recipes := make(map[string]rebuildDigest)
	for _, input := range inputs {
		lang := input.Language
		if _, ok := recipes[lang]; !ok {
			label := lang + "\x00" + strconv.Itoa(extractorVersionForLang(lang))
			recipes[lang] = blake3.Sum256(append(base[:], label...))
		}
	}
	return recipes
}

// ObserveRebuildCheckout samples the canonical working tree and its attached
// full ref and commit. The caller compares the result with the selected route
// before pinning; a request never chooses the route's identity.
func ObserveRebuildCheckout(ctx context.Context, root string) (_ store_pebble.RouteCheckoutIdentity, err error) {
	var zero store_pebble.RouteCheckoutIdentity
	if err := checkRebuildGitEnvironment(); err != nil {
		return zero, err
	}
	dir, err := os.OpenRoot(pathkey.CanonicalExistingRoot(root))
	if errors.Is(err, os.ErrNotExist) {
		return zero, fmt.Errorf("%w: selected checkout: %w", store_pebble.ErrStaleBase, err)
	}
	if err != nil {
		return zero, err
	}
	defer func() { err = errors.Join(err, dir.Close()) }()
	if _, err := dir.Lstat(".git"); errors.Is(err, os.ErrNotExist) {
		return zero, fmt.Errorf("%w: missing selected checkout marker: %w", store_pebble.ErrStaleBase, err)
	} else if err != nil {
		return zero, err
	}
	ctx, cancel := context.WithTimeout(ctx, rebuildGitIgnoreBatchTimeout)
	defer cancel()
	location, stderr, err := gitcmd.RunNoLazyBoundedStdin(ctx, dir.Name(), nil,
		int64(max(len(dir.Name()), rebuildNamespaceKeyLimit)+len("\n\ntrue\n")),
		"rev-parse", "--show-toplevel", "--show-prefix", "--is-inside-work-tree")
	if err != nil {
		return zero, err
	}
	if stderr {
		return zero, fmt.Errorf("%w: Git wrote to stderr", errRebuildGitMembership)
	}
	if err := checkRebuildGitLocation(dir, location); err != nil {
		return zero, fmt.Errorf("%w: %w", store_pebble.ErrStaleBase, err)
	}
	head, err := gitstate.SampleHEAD(ctx, dir.Name())
	if err != nil {
		return zero, err
	}
	if err := checkRebuildGitWorktreeRoot(dir); err != nil {
		if errors.Is(err, ErrBuildInputChanged) {
			err = fmt.Errorf("%w: %w", store_pebble.ErrStaleBase, err)
		}
		return zero, err
	}
	return store_pebble.RouteCheckoutIdentity{Root: dir.Name(), Ref: head.Ref, Commit: head.CommitOID}, nil
}

// VerifyRebuildFrozenInputs checks the frozen bytes bound to the witness,
// without restoring or rewriting the retained input sidecar.
func VerifyRebuildFrozenInputs(ctx context.Context, headDir string, w store_pebble.Witness) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	digest := rebuildDigest(w.FrozenInputs)
	if digest == (rebuildDigest{}) {
		return nil
	}
	err := streamRebuildInputSidecar(retainedRebuildInputPath(headDir, digest), io.Discard, digest)
	return errors.Join(err, ctx.Err())
}
