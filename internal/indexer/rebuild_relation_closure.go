package indexer

import (
	"context"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph/store_pebble"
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

// This observer uses independent checked config caches. Its inability to
// prove a native alias or workspace result widens coverage, never changes
// the namespace callback or the selected link result.
func rebuildRelationImportObserver(ctx context.Context, job rebuildFileStages, census *rebuildExtractorCensus,
	deferred []string, repoPrefix string,
) func(string, string) ([]string, []string, bool, error) {
	var loaded bool
	var ns *rebuildResolverNamespace
	var aliases rebuildTSAliasConfigs
	var nativeNpm, selectedNpm *rebuildNpmLookup
	return func(file, spec string) (variants, languages []string, proved bool, err error) {
		caller := census.originByGraphPath[file]
		id := census.byPath[caller]
		heldCaller := !rebuildLinkedExtractor(id)
		unknown := deferred
		if heldCaller && id != "" {
			unknown = []string{id}
		}
		if caller == "" || job.witness.FrozenInputs == (store_pebble.HeadDigest{}) {
			return nil, unknown, false, ctx.Err()
		}
		if !loaded {
			loaded = true
			digest := rebuildDigest(job.witness.FrozenInputs)
			_, aliases, err = openRebuildResolverConfigFacts(ctx, job.workDir, digest)
			if err != nil {
				return nil, unknown, false, ctx.Err()
			}
			var manifests map[string]rebuildNpmManifestFact
			var followed rebuildDigest
			ns, manifests, followed, err = openRebuildNpmManifestFacts(ctx, job.workDir, digest)
			if err != nil {
				ns = nil
				return nil, unknown, false, ctx.Err()
			}
			glob, err := newRebuildWorkspaceGlob(ctx, ns)
			if err != nil {
				ns = nil
				return nil, unknown, false, ctx.Err()
			}
			nativeNpm = newRebuildNpmLookupFromNamespace(ctx, ns, manifests, followed, glob, ns.probeFile)
			selectedNpm = newRebuildNpmLookupFromNamespace(ctx, ns, manifests, followed, glob, ns.probeFile)
		}
		if ns == nil {
			return nil, unknown, false, ctx.Err()
		}
		add := func(raw string) {
			if raw == "" {
				return
			}
			variants = append(variants, raw)
			if repoPrefix != "" {
				variants = append(variants, path.Join(repoPrefix, raw))
			}
		}
		note := func(id string) {
			if !slices.Contains(languages, id) {
				languages = append(languages, id)
			}
		}
		probe := rebuildObservedCandidateProbe(ns, census, job.classifications, note)
		alias := func(module string) bool {
			native, known, err := resolveRebuildHeldHostAlias(ns, aliases, caller, module)
			if err != nil || !known {
				return false
			}
			add(native)
			if heldCaller || native == "" {
				return true // held callers only need native paths
			}
			selected, err := aliases.resolve(probe, caller, module)
			if err != nil {
				// A held-only directory may have a checked borrowed config.
				// Keep the conservative path cohort when the selected probe
				// lacks its literal config rows.
				return false
			}
			add(string(selected))
			return true
		}
		module, _, _ := strings.Cut(spec, "::")
		if !alias(module) {
			return variants, unknown, false, ctx.Err()
		}
		if resolver.IsNpmAliasImporter(file) {
			native, err := nativeNpm.rewrite(caller, spec)
			if err != nil {
				return variants, unknown, false, ctx.Err()
			}
			var selected string
			if !heldCaller {
				selected, err = selectedNpm.affectedRewrite(caller, spec)(probe)
				if err != nil {
					return variants, unknown, false, ctx.Err()
				}
			}
			for _, rewrite := range []string{native, selected} {
				if rewrite == "" || rewrite == spec {
					continue
				}
				add(rewrite)
				module, _, _ := strings.Cut(rewrite, "::")
				if !alias(module) {
					return variants, unknown, false, ctx.Err()
				}
			}
		}
		return variants, languages, true, ctx.Err()
	}
}
