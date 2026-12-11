package indexer

import (
	"context"
	"errors"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser/tsalias"
	"github.com/zzet/gortex/internal/resolver"
)

func rebuildRelationDeferred(census *rebuildExtractorCensus, classifications map[string]rebuildClassificationFact) []string {
	ids := make(map[string]struct{})
	for id := range census.byID {
		if !rebuildLinkedExtractor(id) {
			ids[id] = struct{}{}
		}
	}
	for _, fact := range classifications {
		if rebuildHoldsOutCheckedSkip(fact) {
			ids[fact.Language] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(ids))
}

// This observer uses independent checked config caches. Missing caller or
// frozen input evidence, uncovered alias config rows or ancestry, namespace
// lookups with no checked answer, and incomplete workspace listings widen
// coverage. Other errors abort instead of supplying fallback coverage.
func rebuildRelationImportObserver(ctx context.Context, job rebuildFileStages, census *rebuildExtractorCensus,
	deferred []string, repoPrefix string,
) func(string, string) (resolver.RebuildRelationImportVariants, []string, bool, error) {
	var newNpm func() *rebuildNpmLookup
	var ns *rebuildResolverNamespace
	var aliases rebuildTSAliasConfigs
	var nativeNpm, selectedNpm *rebuildNpmLookup
	return func(file, spec string) (variants resolver.RebuildRelationImportVariants, languages []string, proved bool, err error) {
		caller := census.originByGraphPath[file]
		id := census.byPath[caller]
		heldCaller := !rebuildLinkedExtractor(id)
		unknown := deferred
		if heldCaller && id != "" {
			unknown = []string{id}
		}
		if caller == "" || job.witness.FrozenInputs == (store_pebble.HeadDigest{}) {
			return variants, unknown, false, ctx.Err()
		}
		if ns == nil {
			digest := rebuildDigest(job.witness.FrozenInputs)
			_, aliases, err = openRebuildResolverConfigFacts(ctx, job.workDir, digest)
			if err != nil {
				return resolver.RebuildRelationImportVariants{}, nil, false, err
			}
			checked, manifests, followed, err := openRebuildNpmManifestFacts(ctx, job.workDir, digest)
			if err != nil {
				return resolver.RebuildRelationImportVariants{}, nil, false, err
			}
			glob, err := newRebuildWorkspaceGlob(ctx, checked)
			if err != nil {
				return resolver.RebuildRelationImportVariants{}, nil, false, err
			}
			ns = checked
			newNpm = func() *rebuildNpmLookup {
				return newRebuildNpmLookupFromNamespace(ctx, ns, manifests, followed, glob, ns.probeFile)
			}
			nativeNpm, selectedNpm = newNpm(), newNpm()
		}
		add := func(raw string) {
			if raw == "" {
				return
			}
			variants.Paths = append(variants.Paths, raw)
			if repoPrefix != "" {
				variants.Paths = append(variants.Paths, path.Join(repoPrefix, raw))
			}
		}
		note := func(id string) {
			if !slices.Contains(languages, id) {
				languages = append(languages, id)
			}
		}
		probe := rebuildObservedCandidateProbe(ns, census, job.classifications, note)
		alias := func(module string) (bool, error) {
			if !validRebuildNamespaceKey(caller) {
				return false, nil
			}
			native, err := tsalias.ResolveFrozenAlias(caller, module, func(rel string) (*tsalias.FrozenAliasConfig, error) {
				// As in resolveRebuildHeldHostAlias, borrow a config
				// ancestry only through checked lexical listings. Unlike
				// that observer, keep failed file probes as errors here.
				dir := path.Dir(rel)
				if _, captured := aliases[path.Join(dir, "jsconfig.json")]; captured {
					return aliases.config(rel)
				}
				if ns.entries[dir].close != rebuildNamespaceUnknown {
					switch ns.entries[rel].kind {
					case rebuildNamespaceUnknown, rebuildNamespaceDirectory:
						return nil, nil
					}
				}
				return nil, tsalias.ErrFrozenAliasUnproved
			}, ns.probeFile)
			if errors.Is(err, tsalias.ErrFrozenAliasUnproved) || errors.Is(err, rebuildNamespaceNoAnswer{}) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			add(string(native))
			if heldCaller || native == "" {
				return true, nil // held callers only need native paths
			}
			selected, err := aliases.resolve(probe, caller, module)
			if errors.Is(err, tsalias.ErrFrozenAliasUnproved) || errors.Is(err, rebuildNamespaceNoAnswer{}) {
				// A borrowed native config can be known without selected
				// literal rows or proof of the next candidate.
				return false, nil
			}
			if err != nil {
				return false, err
			}
			add(string(selected))
			return true, nil
		}
		module, _, _ := strings.Cut(spec, "::")
		if known, err := alias(module); err != nil || !known {
			return variants, unknown, false, errors.Join(err, ctx.Err())
		}
		if resolver.IsNpmAliasImporter(file) {
			native, err := nativeNpm.rewrite(caller, spec)
			if err != nil {
				if errors.Is(err, rebuildNamespaceNoAnswer{}) && ctx.Err() == nil {
					// An unproved query leaves this lookup's error sticky.
					nativeNpm = newNpm()
					return variants, unknown, false, nil
				}
				return resolver.RebuildRelationImportVariants{}, nil, false, err
			}
			var selected string
			if !heldCaller {
				selected, err = selectedNpm.affectedRewrite(caller, spec)(probe)
				if err != nil {
					if errors.Is(err, rebuildNamespaceNoAnswer{}) && ctx.Err() == nil {
						selectedNpm = newNpm()
						return variants, unknown, false, nil
					}
					return resolver.RebuildRelationImportVariants{}, nil, false, err
				}
			}
			for _, rewrite := range []string{native, selected} {
				if rewrite == "" || rewrite == spec {
					continue
				}
				variants.NpmRewrites = append(variants.NpmRewrites, rewrite)
				module, _, _ := strings.Cut(rewrite, "::")
				if strings.HasPrefix(module, "./") || strings.HasPrefix(module, "../") {
					if !variants.AddRelativeNpmPath(caller, repoPrefix, rewrite) {
						return variants, unknown, false, ctx.Err()
					}
					continue
				}
				add(rewrite)
				if known, err := alias(module); err != nil || !known {
					return variants, unknown, false, errors.Join(err, ctx.Err())
				}
			}
		}
		return variants, languages, true, ctx.Err()
	}
}
