package indexer

import (
	"context"
	"fmt"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/pathkey"
	"github.com/zzet/gortex/internal/resolver"
)

// The first suppressed positive is native's first answer on the ordered
// candidate path. The rewrite itself may stay unchanged even though its
// held graph point is absent. Mark that caller and a selected live target.
func resolveRebuildAffectedCandidate(ctx context.Context, build *store_pebble.BuildStore,
	ns *rebuildResolverNamespace, census *rebuildExtractorCensus, classifications map[string]rebuildClassificationFact,
	caller, spec, cause string, resolve func(func(string) (bool, error)) (string, error),
) (string, error) {
	selected, deferred, err := resolveRebuildObservedCandidate(ns, census, classifications, resolve)
	if err != nil || deferred == "" || build == nil {
		return selected, err
	}
	if err := markRebuildImportIsolation(ctx, build, census, classifications, caller, spec, "", deferred, cause); err != nil {
		return "", err
	}
	if selected != "" {
		file, err := resolver.RebuildJSTSSelectedFile(pathkey.Normalize(caller), selected, cause, func(id string) (*graph.Node, error) {
			return build.RebuildView().Node(ctx, id)
		})
		if err != nil {
			return "", err
		}
		if file != "" {
			if err := markRebuildImportIsolation(ctx, build, census, classifications, caller, spec, file, deferred, cause); err != nil {
				return "", err
			}
		}
	}
	return selected, nil
}

// resolveRebuildObservedCandidate returns the first suppressed namespace
// positive without changing the selected answer or binding a target.
func resolveRebuildObservedCandidate(ns *rebuildResolverNamespace, census *rebuildExtractorCensus,
	classifications map[string]rebuildClassificationFact, resolve func(func(string) (bool, error)) (string, error),
) (string, string, error) {
	var deferred string
	probe := rebuildObservedCandidateProbe(ns, census, classifications, func(language string) {
		if deferred == "" {
			deferred = language
		}
	})
	selected, err := resolve(probe)
	return selected, deferred, err
}

func markRebuildImportIsolation(ctx context.Context, build *store_pebble.BuildStore, census *rebuildExtractorCensus,
	classifications map[string]rebuildClassificationFact,
	caller, spec, targetFile, deferred, cause string,
) error {
	file := pathkey.Normalize(caller)
	language := census.byPath[caller]
	if language == "" {
		language = census.byPath[census.originByGraphPath[file]]
	}
	if !rebuildLinkedExtractor(language) {
		return fmt.Errorf("%w: isolation affected query has no supported receipt for %q", errRebuildCallerAttribution, caller)
	}
	if err := build.MarkRebuildIsolationAffected(ctx, store_pebble.RebuildIsolationAffectedScope{
		FilePath: file, SupportedLanguage: language, DeferredLanguage: deferred, Cause: cause,
	}, spec); err != nil {
		return err
	}
	if targetFile != "" && targetFile != file {
		targetLanguage := rebuildImportFileLanguage(census, classifications, targetFile)
		if rebuildLinkedExtractor(targetLanguage) {
			return build.MarkRebuildIsolationAffected(ctx, store_pebble.RebuildIsolationAffectedScope{
				FilePath: targetFile, SupportedLanguage: targetLanguage, DeferredLanguage: deferred, Cause: cause,
			}, spec)
		}
	}
	return nil
}

// Use checked skip attribution when the live file has no receipt.
func rebuildImportFileLanguage(census *rebuildExtractorCensus, classifications map[string]rebuildClassificationFact, file string) string {
	if language := census.byPath[file]; language != "" {
		return language
	}
	raw := census.originByGraphPath[file]
	if language := census.byPath[raw]; language != "" {
		return language
	}
	fact, ok := classifications[raw]
	if !ok {
		fact = classifications[file]
	}
	if fact.sizeSkipped() || fact.ContentSkipReason != "" {
		return fact.Language
	}
	return ""
}

func rebuildHasHeldInput(census *rebuildExtractorCensus, classifications map[string]rebuildClassificationFact) bool {
	for id := range census.byID {
		if !rebuildLinkedExtractor(id) {
			return true
		}
	}
	for _, fact := range classifications {
		if rebuildHoldsOutCheckedSkip(fact) {
			return true
		}
	}
	return false
}
