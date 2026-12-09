package indexer

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser/tsalias"
	"github.com/zzet/gortex/internal/resolver"
)

// runRebuildFrozenMain mutates only private scratch. Callbacks authorize
// filesystem-shaped queries from the exact receipt origin and the sealed
// sidecar. Unproved input is an error, not an unresolved import result.
func runRebuildFrozenMain(ctx context.Context, lease string, digest rebuildDigest,
	build *store_pebble.BuildStore, census *rebuildExtractorCensus, classifications map[string]rebuildClassificationFact,
	opts store_pebble.RebuildLinkOptions, skipPlaceholderSources bool,
) error {
	var goFacts rebuildGoManifests
	var aliases rebuildTSAliasConfigs
	loadConfigs := func() error {
		if goFacts != nil {
			return nil
		}
		var err error
		goFacts, aliases, err = openRebuildResolverConfigFacts(ctx, lease, digest)
		return err
	}
	// A legacy sidecar without a root observation cannot certify a bridge
	// miss. New checked checkout captures always include this row.
	dependencyContractsReady := false
	if digest != (rebuildDigest{}) {
		if err := loadConfigs(); err != nil {
			return err
		}
		if root, ok := goFacts["go.mod"]; ok {
			if err := seedRebuildDependencyContracts(ctx, build, root); err != nil {
				return err
			}
			dependencyContractsReady = true
		}
	}
	var ns *rebuildResolverNamespace
	var manifests map[string]rebuildNpmManifestFact
	var followed rebuildDigest
	loadNamespace := func() error {
		if ns != nil {
			return nil
		}
		var err error
		ns, manifests, followed, err = openRebuildNpmManifestFacts(ctx, lease, digest)
		if err != nil {
			return err
		}
		return nil
	}
	rawPath := func(file string) (string, error) {
		raw := census.originByGraphPath[file]
		if census.byPath[raw] == "" {
			return "", fmt.Errorf("%w: no admitted receipt for %q", errRebuildCallerAttribution, file)
		}
		return raw, nil
	}
	var glob *rebuildWorkspaceGlob
	loadGlob := func() error {
		if glob != nil {
			return nil
		}
		if err := loadNamespace(); err != nil {
			return err
		}
		var err error
		glob, err = newRebuildWorkspaceGlob(ctx, ns)
		return err
	}
	var npm *rebuildNpmLookup
	loadNpm := func() error {
		if npm != nil {
			return nil
		}
		if err := loadGlob(); err != nil {
			return err
		}
		npm = newRebuildNpmLookupFromNamespace(ctx, ns, manifests, followed, glob, ns.probeFile)
		return nil
	}
	var workspaceMembers map[string]struct{} // nil until one checked lookup builds the membership index
	view := build.RebuildView()
	var heldImportPoint func(string, bool) (string, error)
	if rebuildHasHeldInput(census, classifications) {
		heldImportPoint = func(id string, file bool) (string, error) {
			return rebuildHeldImportPoint(ctx, view, id, file)
		}
	}
	opts.ScratchParent = lease
	// Held hosts were not themselves a source of config capture. Use a
	// covered config ancestry when present; never demand new input authority
	// from a caller whose answers are deliberately excluded from the cut.
	heldAlias := func(file, spec string) (string, bool, error) {
		caller := census.originByGraphPath[file]
		if caller == "" || digest == (rebuildDigest{}) {
			return "", false, nil
		}
		if err := loadNamespace(); err != nil {
			return "", false, err
		}
		return resolveRebuildHeldHostAlias(ns, aliases, caller, spec)
	}
	// The native npm callback excludes SFC and HTML hosts. A custom held
	// receipt with a literal JS/TS extension can still use checked facts.
	var heldNpm *rebuildNpmLookup
	var npmUnproved bool
	heldRewrite := func(file, spec string) (string, bool, error) {
		caller := census.originByGraphPath[file]
		if caller == "" || digest == (rebuildDigest{}) || npmUnproved {
			return "", false, nil
		}
		if err := loadGlob(); err != nil {
			return "", false, err
		}
		if heldNpm == nil {
			heldNpm = newRebuildNpmLookupFromNamespace(ctx, ns, manifests, followed, glob, ns.probeFile)
		}
		selected, err := heldNpm.rewrite(caller, spec)
		if errors.Is(err, errRebuildResolverNamespace) && ctx.Err() == nil {
			npmUnproved = true // the independent held observer has sticky error state
			return "", false, nil
		}
		return selected, err == nil, err
	}
	heldExternal := func(file, spec string) (bool, error) {
		if heldNpm == nil || npmUnproved {
			return false, nil // no proof to exclude a possible directory
		}
		external, err := heldNpm.declaresExternal(census.originByGraphPath[file], spec)
		if errors.Is(err, errRebuildResolverNamespace) && ctx.Err() == nil {
			npmUnproved = true
			return false, nil
		}
		return external, err
	}
	if err := resolver.ObserveRebuildHeldHostTargets(ctx, view, opts, heldAlias, heldRewrite, heldExternal, func(file, deferred, cause, event string) error {
		language := rebuildImportFileLanguage(census, classifications, file)
		if !rebuildLinkedExtractor(language) {
			return nil
		}
		return build.MarkRebuildIsolationAffected(ctx, store_pebble.RebuildIsolationAffectedScope{
			FilePath: file, SupportedLanguage: language, DeferredLanguage: deferred, Cause: cause,
		}, event)
	}); err != nil {
		return err
	}
	var aliasProbe func(string) (bool, error)
	probeCallAlias := func(key string) (bool, error) {
		if aliasProbe == nil {
			if err := loadNamespace(); err != nil {
				return false, err
			}
			aliasProbe = ns.callAliasProbe()
		}
		return aliasProbe(key)
	}
	return resolver.RunRebuildMain(ctx, build, opts, resolver.RebuildMainInputs{
		RequireRelativeCallEndpoint: true,

		SelectCallers:            census.selectPendingCallers,
		Receipts:                 census.receipts,
		DependencyContractsReady: dependencyContractsReady,
		SkipPlaceholderSources:   skipPlaceholderSources,
		HeldImportPoint:          heldImportPoint,
		MarkImportIsolation: func(caller, event, targetFile, deferred, cause string) error {
			return markRebuildImportIsolation(ctx, build, census, classifications, caller, event, targetFile, deferred, cause)
		},
		JSTSReceiverScopeClear: func(file string) (bool, error) {
			caller, err := rawPath(file)
			if err != nil {
				return false, err
			}
			return aliases.receiverScopeClear(caller), nil
		},
		JSTSCallAlias: func(file, spec string) (string, error) {
			caller, err := rawPath(file)
			if err != nil {
				return "", err
			}
			var point string
			if strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") {
				point = rebuildCallAliasRelativePoint(caller, spec)
			} else {
				point, err = aliases.callAliasSubstitution(caller, spec, probeCallAlias)
			}
			if point == "" || err != nil {
				return "", err
			}
			file, err = rebuildCallAliasFile(point, probeCallAlias)
			if err != nil || file == "" {
				return "", err
			}
			return rebuildCallAliasGraphPath(census, file), nil
		},
		PathAlias: func(file, spec string) (string, string, error) {
			caller, err := rawPath(file)
			if err != nil {
				return "", "", err
			}
			if err := loadConfigs(); err != nil {
				return "", "", err
			}
			if err := loadNamespace(); err != nil {
				return "", "", err
			}
			return resolveRebuildObservedCandidate(ns, census, classifications, func(probe func(string) (bool, error)) (string, error) {
				stem, err := aliases.resolve(probe, caller, spec)
				return string(stem), err
			})
		},
		RewriteNpm: func(file, spec string) (string, string, error) {
			caller, err := rawPath(file)
			if err != nil {
				return "", "", err
			}
			if err := loadNpm(); err != nil {
				return "", "", err
			}
			return resolveRebuildObservedCandidate(ns, census, classifications, npm.affectedRewrite(caller, spec))
		},
		ExternalNpmDependency: func(file, spec string) (bool, error) {
			caller, err := rawPath(file)
			if err != nil {
				return false, err
			}
			if err := loadNpm(); err != nil {
				return false, err
			}
			return npm.declaresExternal(caller, spec)
		},
		WorkspaceMembership: func(file string) (string, error) {
			if workspaceMembers == nil {
				if err := loadNamespace(); err != nil {
					return "", err
				}
				manifest, err := openRebuildWorkspaceManifest(ctx, lease, digest, ns, manifests["package.json"], followed)
				if err != nil {
					return "", err
				}
				if manifest != nil {
					if err := loadGlob(); err != nil {
						return "", err
					}
				}
				workspaceMembers, err = newRebuildWorkspaceMembers(ctx, glob, manifest)
				if err != nil {
					return "", err
				}
			}
			return rebuildWorkspaceMember(workspaceMembers, file), nil
		},
		CheckGoExtern: func(importPath string) error {
			if err := loadConfigs(); err != nil {
				return err
			}
			row, err := goFacts.lookup("go.mod")
			if err != nil {
				return err
			}
			// The worker has already rejected tracked repositories and dependency
			// exports. A versioned replacement has no local directory constraint.
			_, err = row.rootReplaceBlocked(importPath)
			return err
		},
		GoOwnership: func(candidate resolver.GoImportCandidate) (resolver.GoPackageOwnershipResult, error) {
			hasGoFile := func(file string) (bool, error) {
				n, err := view.Node(ctx, file)
				return err == nil && n != nil && n.ID == file && n.FilePath == file && n.RepoPrefix == "" &&
					n.Kind == graph.KindFile && n.Language == "go", err
			}
			manifest := func(key string) (rebuildGoManifest, error) {
				if err := loadConfigs(); err != nil {
					return rebuildGoManifest{}, err
				}
				return goFacts.lookup(key)
			}
			return rebuildGoOwnership(candidate, hasGoFile, rawPath, manifest)
		},
	})
}

func rebuildHeldImportPoint(ctx context.Context, view store_pebble.RebuildView, id string, file bool) (string, error) {
	language, kind, err := view.RebuildHeldImportPoint(ctx, id)
	if file && kind != graph.KindFile {
		return "", err
	}
	return language, err
}

// resolveRebuildHeldHostAlias borrows a walked ancestor only after the
// checked lexical listing proves there is no intervening config scope.
func resolveRebuildHeldHostAlias(ns *rebuildResolverNamespace, aliases rebuildTSAliasConfigs, caller, spec string) (string, bool, error) {
	if !validRebuildNamespaceKey(caller) || ns == nil || !ns.frozen || ns.invalid != nil {
		return "", false, nil
	}
	// Native's config walk skips these subtrees altogether.
	start := path.Dir(caller)
	for dir := start; dir != "."; dir = path.Dir(dir) {
		if tsalias.SkipDirName(path.Base(dir)) {
			start = path.Dir(dir)
		}
	}
	for dir := start; ; dir = path.Dir(dir) {
		if _, ok := aliases[path.Join(dir, "jsconfig.json")]; ok {
			// ResolveFrozenAlias uses only the caller directory. The leaf
			// spelling is irrelevant after the intervening negative proof.
			stem, err := aliases.resolve(ns.probeFile, path.Join(dir, path.Base(caller)), spec)
			if errors.Is(err, tsalias.ErrFrozenAliasUnproved) || errors.Is(err, tsalias.ErrFrozenAliasPath) || errors.Is(err, errRebuildResolverNamespace) {
				return "", false, nil
			}
			return string(stem), err == nil, err
		}
		// Both closure kinds certify native WalkDir's exact listed names.
		if ns.entries[dir].close == rebuildNamespaceUnknown {
			return "", false, nil
		}
		for _, name := range [...]string{"jsconfig.json", "tsconfig.json"} {
			switch ns.entries[path.Join(dir, name)].kind {
			case rebuildNamespaceUnknown, rebuildNamespaceDirectory:
			default:
				return "", false, nil // an uncaptured config may define a scope
			}
		}
		if dir == "." {
			return "", true, nil // the full ancestry has checked negatives
		}
	}
}
