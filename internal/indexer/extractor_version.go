package indexer

import (
	"cmp"
	"encoding/json"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/semantic"
)

const (
	// postExtractionPolicySnapshotKey is a reserved RepoIndexState extractor-
	// version key. It versions admission rules that run after every language
	// extractor, so it must never be returned as a language to re-stage.
	postExtractionPolicySnapshotKey = "_post_extraction_policy"
	postExtractionPolicyVersion     = 2

	// providerOutputKeyPrefix starts a reserved extractor-version key,
	// "_provider:<name>", that versions a semantic provider's output. A
	// raise restages the files of the provider's languages, which drops the
	// provider's old output before its next pass. Like every reserved key it
	// is never itself a language to re-stage.
	providerOutputKeyPrefix = "_provider:"
)

// isReservedVersionKey reports a snapshot key that names a policy or a
// provider, not a language.
func isReservedVersionKey(key string) bool {
	return strings.HasPrefix(key, "_")
}

// providerOutputVersions holds this process's versioned providers, sorted by
// name. The daemon sets it once at startup; while it is empty the snapshot
// carries no provider key and nothing changes.
var providerOutputVersions atomic.Pointer[[]semantic.ProviderOutputVersion]

// SetProviderOutputVersions records the semantic providers whose output
// carries a version (semantic.Manager.ProviderOutputVersions). Call it once,
// before indexing starts: the extractor-version snapshot, the Merkle salts and
// the checkout layer identities read it.
func SetProviderOutputVersions(versions []semantic.ProviderOutputVersion) {
	out := make([]semantic.ProviderOutputVersion, 0, len(versions))
	for _, v := range versions {
		v.Languages = slices.Clone(v.Languages)
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b semantic.ProviderOutputVersion) int { return cmp.Compare(a.Provider, b.Provider) })
	providerOutputVersions.Store(&out)
}

// ProviderOutputVersions returns the versioned providers SetProviderOutputVersions
// recorded, sorted by name; nil before any call.
func ProviderOutputVersions() []semantic.ProviderOutputVersion {
	if versions := providerOutputVersions.Load(); versions != nil {
		return *versions
	}
	return nil
}

// providerOutputKey is a provider's reserved snapshot key.
func providerOutputKey(provider string) string {
	return providerOutputKeyPrefix + provider
}

// extractorVersions records the logic version of each language's
// extractor. Bump a language's entry when its extraction logic changes
// in a way that should re-extract already-indexed files whose content
// did not change (a new edge kind, a corrected node shape, a fixed
// parser bug). The version is mixed into the Merkle leaf salt (see
// merkleSaltFor), so a bump re-flags exactly that language's files as
// stale on the next reconcile — without re-reading unchanged content
// and without disturbing other languages.
//
// A language absent here, or pinned at 1, carries no salt and therefore
// behaves exactly as before: the registry is dormant until a version is
// deliberately raised. This is the surgical alternative to the
// binary-wide snapshot invalidation (which restages the whole repo on
// any binary change): a Go-extractor fix re-extracts only `.go` files.
var extractorVersions = map[string]int{
	// Languages default to version 1 (no salt). Raise an entry here in
	// the same change that alters a language's extraction logic, e.g.
	//   "go": 2,
	"ruby":       2,                                      // Rails callback edges emit actions in stable order
	"c":          generatedParserProjectionPolicyVersion, // generated parser projection covers all strictly detected table sizes
	"php":        2,                                      // class/interface inheritance now emits typed structural edges
	"csharp":     24,                                     // receiverless calls bound by a local function / delegate parameter / local carry local_shadow (was: partial / conditionally-compiled properties carry their recorded ownership span)
	"scala":      2,                                      // explicitly instantiated generic calls emit call edges
	"go":         9,                                      // Go files do not enter TypeScript gRPC consumer detection, and grouped package-level vars and named results are nodes (merge of go@6 and go@8)
	"python":     2,                                      // Python files do not enter TypeScript gRPC consumer detection
	"cpp":        2,                                      // templated and namespace-qualified calls emit call edges
	"swift":      2,                                      // generic calls and ordinary member calls emit call edges
	"sql":        2,                                      // dollar-quoted bodies are blanked before parsing so a plpgsql body the grammar cannot read no longer drops its CREATE FUNCTION; CREATE PROCEDURE is indexed
	"julia":      3,                                      // callee and macro decoding from CST children (chained/parametric callees, Base.@time, Base.:(==)), macro/operator exports, member_of for module consts and nested modules, @doc and public metadata (was: bespoke tree-sitter extractor replaced the regex extractor)
	"javascript": 2,                                      // renamed per-binding imports persist import_alias Meta; older rows keyed a renamed import by its original name
	"typescript": 4,                                      // gRPC import detection uses the TSX grammar for case-insensitive .tsx suffixes
	"thrift":     2,                                      // fallback namespace selection orders scopes instead of depending on map iteration
}

// extractorSaltExtLang maps a lower-case file extension to the language
// key used in extractorVersions. It need not be exhaustive: an unmapped
// extension simply carries no extractor-version salt (content-only
// staleness, the pre-existing behaviour). Extensions are grouped to the
// extractor that owns them.
var extractorSaltExtLang = map[string]string{
	".go":   "go",
	".py":   "python",
	".pyi":  "python",
	".js":   "javascript",
	".jsx":  "javascript",
	".mjs":  "javascript",
	".cjs":  "javascript",
	".ts":   "typescript",
	".tsx":  "typescript",
	".mts":  "typescript",
	".cts":  "typescript",
	".java": "java",
	".rb":   "ruby",
	".rs":   "rust",
	".c":    "c",
	".h":    "c",
	".cc":   "cpp",
	".cpp":  "cpp",
	".cxx":  "cpp",
	".hpp":  "cpp",
	".hh":   "cpp",
	".hxx":  "cpp",
	".cs":   "csharp",
	// Razor templates are extracted by the C# extractor over their
	// embedded code blocks, so a C# extraction fix has to re-flag them
	// too — otherwise the same stale extraction survives on exactly the
	// files whose C# is hardest to re-trigger by hand.
	".razor":  "csharp",
	".cshtml": "csharp",
	".php":    "php",
	".swift":  "swift",
	".kt":     "kotlin",
	".kts":    "kotlin",
	".scala":  "scala",
	".m":      "objc",
	".mm":     "objcpp",
	".lua":    "lua",
	".dart":   "dart",
	".ex":     "elixir",
	".exs":    "elixir",
	".sh":     "bash",
	".bash":   "bash",
	".jl":     "julia",
	".sql":    "sql",
	".thrift": "thrift",
}

// ExtractorLangForFile returns the extractor-staleness language key for a
// repo-relative path (by file extension), or "" when the extension carries no
// extractor-version tracking. Used to tell whether a touched file belongs to a
// language whose extractor is stale.
func ExtractorLangForFile(rel string) string {
	return extractorSaltExtLang[strings.ToLower(filepath.Ext(rel))]
}

// extractorVersionForLang returns the registered extractor version for a
// language, defaulting to 1.
func extractorVersionForLang(lang string) int {
	if v, ok := extractorVersions[lang]; ok && v > 0 {
		return v
	}
	return 1
}

// merkleSaltFor returns the Merkle leaf salt for a repo-relative path. Every
// mapped source language carries the global post-extraction policy epoch; a
// bumped language additionally carries its extractor version, and the output
// version of each provider above version 1 that covers it. An unmapped
// extension remains content-only and therefore has no salt.
func merkleSaltFor(rel string) string {
	lang := extractorSaltExtLang[strings.ToLower(filepath.Ext(rel))]
	if lang == "" {
		return ""
	}
	salt := postExtractionPolicySnapshotKey + "@" + strconv.Itoa(postExtractionPolicyVersion)
	if v := extractorVersionForLang(lang); v > 1 {
		salt += "|" + lang + "@" + strconv.Itoa(v)
	}
	for _, provider := range ProviderOutputVersions() {
		if provider.Version > 1 && slices.Contains(provider.Languages, lang) {
			salt += "|" + providerOutputKey(provider.Provider) + "@" + strconv.Itoa(provider.Version)
		}
	}
	return salt
}

// ExtractorVersionStaleLangs reports which languages' extractors have been
// bumped SINCE the graph was last indexed — comparing the per-language
// versions persisted on RepoIndexState (a JSON object lang->version) against
// the running binary's current versions. A language is stale when its stored
// version is behind the current one: its already-indexed files would
// re-extract on the next reconcile. Returns the stale languages, sorted.
//
// This is the per-LANGUAGE precision that turns "your index is from an older
// binary" into "reindex only Go + Python" — a scoped reindex instead of a full
// cold rebuild. An empty/absent stored map (no baseline) reports nothing.
func ExtractorVersionStaleLangs(storedJSON string) []string {
	storedJSON = strings.TrimSpace(storedJSON)
	if storedJSON == "" {
		return nil
	}
	var stored map[string]int
	if err := json.Unmarshal([]byte(storedJSON), &stored); err != nil || len(stored) == 0 {
		return nil
	}
	return staleLangsBetween(stored, extractorVersionsSnapshot())
}

// staleLangsBetween returns the languages whose stored version is behind the
// current version. Iteration is over CURRENT, not stored: a language the
// stored snapshot never recorded is compared against the implicit baseline
// version 1 that every untracked language carries, and flagged only when the
// running binary has raised it above that baseline.
//
// The reserved post-extraction policy epoch is global: when current tracks it
// and stored is missing or behind, every real current language is stale. A
// reserved provider key (providerOutputKeyPrefix) that is missing or behind
// makes that provider's languages stale. A language present in stored but
// absent from current is dropped because its extension is no longer
// version-tracked.
func staleLangsBetween(stored, current map[string]int) []string {
	// No baseline at all is "we do not know what produced this graph",
	// not "everything is behind".
	if len(stored) == 0 {
		return nil
	}

	staleSet := make(map[string]struct{})
	if currentPolicy, tracked := current[postExtractionPolicySnapshotKey]; tracked {
		storedPolicy, found := stored[postExtractionPolicySnapshotKey]
		if !found || storedPolicy < currentPolicy {
			for lang := range current {
				if !isReservedVersionKey(lang) {
					staleSet[lang] = struct{}{}
				}
			}
		}
	}

	for _, lang := range providerOutputStaleLangsBetween(stored, current) {
		staleSet[lang] = struct{}{}
	}

	for lang, cur := range current {
		if isReservedVersionKey(lang) {
			continue
		}
		storedV, recorded := stored[lang]
		if !recorded {
			// Never recorded means the snapshot's binary tracked no
			// version for this language: the implicit baseline is 1.
			if cur > 1 {
				staleSet[lang] = struct{}{}
			}
			continue
		}
		if storedV < cur {
			staleSet[lang] = struct{}{}
		}
	}

	var stale []string
	for lang := range staleSet {
		stale = append(stale, lang)
	}
	sort.Strings(stale)
	return stale
}

// providerOutputStaleLangsBetween returns the languages of every versioned
// provider whose current key is ahead of stored; a missing stored key has the
// baseline version 1. Callers handle an empty stored map (no baseline).
func providerOutputStaleLangsBetween(stored, current map[string]int) []string {
	var stale []string
	for _, provider := range ProviderOutputVersions() {
		key := providerOutputKey(provider.Provider)
		storedV, recorded := stored[key]
		if !recorded {
			storedV = 1
		}
		if storedV >= current[key] {
			continue
		}
		for _, lang := range provider.Languages {
			if _, ok := current[lang]; ok && !slices.Contains(stale, lang) {
				stale = append(stale, lang)
			}
		}
	}
	sort.Strings(stale)
	return stale
}

// providerOutputStaleLangSet reads the repo's persisted versions and returns
// the languages a provider output version raise made stale. Their files are
// re-derived from source with their prior resolutions dropped
// (forcedReparse): the extraction alone has not changed, so the inert check
// would otherwise keep the provider's old output.
func (idx *Indexer) providerOutputStaleLangSet() map[string]struct{} {
	stored := idx.storedExtractorVersions()
	if len(stored) == 0 {
		return nil
	}
	langs := providerOutputStaleLangsBetween(stored, extractorVersionsSnapshot())
	if len(langs) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(langs))
	for _, lang := range langs {
		set[lang] = struct{}{}
	}
	return set
}

// providerForcedFiles returns the staged files whose prior provider output
// must be dropped (forcedReparse): those of a provider-stale language, and
// every failure-ledger retry in a versioned provider's language. A file that
// failed during a forced restage keeps its old rows and stored fingerprints,
// and the version is re-stamped once the failure is ledgered, so its retry
// would otherwise be inert and keep the provider's old output. The ledger
// already persists that retry, so forcing it needs no new state. Limit: a
// ledger row whose retry extracts without error stays in the ledger and is
// forced on every pass; today only a silent-zero row does that, and no Go
// file can produce one.
func (idx *Indexer) providerForcedFiles(staged []string, staleLangs map[string]struct{}, failureRetries []string) []string {
	var forced []string
	for _, path := range staged {
		if extractorLangStale(staleLangs, idx.relKey(path)) {
			forced = append(forced, path)
		}
	}
	if len(failureRetries) == 0 {
		return forced
	}
	versioned := make(map[string]struct{})
	for _, provider := range ProviderOutputVersions() {
		for _, lang := range provider.Languages {
			versioned[lang] = struct{}{}
		}
	}
	for _, path := range failureRetries {
		if extractorLangStale(versioned, idx.relKey(path)) {
			forced = append(forced, path)
		}
	}
	return forced
}

// storedExtractorVersions returns the repo's persisted extractor versions, or
// nil when the backend has no durable index state, no row was recorded, or the
// row cannot be decoded.
func (idx *Indexer) storedExtractorVersions() map[string]int {
	r, ok := graph.Store(idx.graph).(graph.RepoIndexStateReader)
	if !ok {
		return nil
	}
	st, found, err := r.GetRepoIndexState(idx.repoPrefix)
	if err != nil || !found || strings.TrimSpace(st.ExtractorVersions) == "" {
		return nil
	}
	var stored map[string]int
	if json.Unmarshal([]byte(st.ExtractorVersions), &stored) != nil {
		return nil
	}
	return stored
}

// extractorVersionStaleLangSet reads the repo's persisted extractor
// versions and returns the languages the running binary has bumped
// since. nil when the backend has no durable index state (the
// in-memory graph), no row was recorded, or nothing is stale — the
// non-Merkle upgrade path is then inert, exactly the pre-feature
// behaviour.
func (idx *Indexer) extractorVersionStaleLangSet() map[string]struct{} {
	r, ok := graph.Store(idx.graph).(graph.RepoIndexStateReader)
	if !ok {
		return nil
	}
	st, found, err := r.GetRepoIndexState(idx.repoPrefix)
	if err != nil {
		// Fail-safe (no restage this pass) but not silent: the ledger
		// would otherwise report the tree clean while stale extractions
		// persist until an unrelated edit.
		idx.logger.Warn("extractor version state read failed; skipping restage check", zap.Error(err))
		return nil
	}
	if !found {
		return nil
	}
	langs := ExtractorVersionStaleLangs(st.ExtractorVersions)
	if len(langs) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(langs))
	for _, lang := range langs {
		set[lang] = struct{}{}
	}
	return set
}

// extractorLangStale reports whether rel belongs to a language in set.
func extractorLangStale(set map[string]struct{}, rel string) bool {
	if len(set) == 0 {
		return false
	}
	_, ok := set[ExtractorLangForFile(rel)]
	return ok
}

// extractorVersionsSnapshot returns the current per-language extractor versions
// plus the reserved global post-extraction policy epoch and provider output
// versions for persistence in repo_index_state.
func extractorVersionsSnapshot() map[string]int {
	out := make(map[string]int, len(extractorSaltExtLang)+1)
	seen := map[string]bool{}
	for _, lang := range extractorSaltExtLang {
		if seen[lang] {
			continue
		}
		seen[lang] = true
		out[lang] = extractorVersionForLang(lang)
	}
	out[postExtractionPolicySnapshotKey] = postExtractionPolicyVersion
	for _, provider := range ProviderOutputVersions() {
		out[providerOutputKey(provider.Provider)] = provider.Version
	}
	return out
}
