package indexer

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"

	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/codeowners"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/pathkey"
)

// rebuildParsePolicy travels with the build request. The child compiles the
// same policy once; it never reloads these mutable files after the manifest.
// It is not persisted in the head or in an entry.
type rebuildParsePolicy struct {
	Codeowners           []byte
	TemporalEnvHelpers   []string
	OwnershipUnavailable bool
}

func freezeRebuildParsePolicy(root string, cfg config.IndexConfig) rebuildParsePolicy {
	policy := rebuildParsePolicy{
		TemporalEnvHelpers: parser.NewExtractionOptions(config.LoadLocalTemporalEnvHelpers(root)).TemporalEnvHelpers(),
	}
	if cfg.Coverage.IsEnabled("ownership") {
		_, _, _ = codeowners.LoadFromRepoWith(root, func(path string) ([]byte, error) {
			raw, err := os.ReadFile(path)
			if err == nil {
				policy.Codeowners = raw
			} else if !errors.Is(err, os.ErrNotExist) {
				policy.OwnershipUnavailable = true
			}
			return raw, err
		})
	}
	return policy
}

// installRebuildParsePolicy runs on a fresh file worker before SetRootPath,
// which would otherwise load extraction options from that checkout itself.
func (idx *Indexer) installRebuildParsePolicy(policy rebuildParsePolicy) {
	var installedOwners, installedOptions bool
	idx.codeownersOnce.Do(func() {
		idx.codeownersRules = codeowners.Parse(policy.Codeowners)
		installedOwners = true
	})
	idx.extractionOptionsOnce.Do(func() {
		opts := parser.NewExtractionOptions(policy.TemporalEnvHelpers)
		idx.extractionOptions.Store(&opts)
		idx.frozenRebuildContractPolicy.Store(idx.rebuildContractPolicy())
		installedOptions = true
	})
	if installedOwners && installedOptions && !policy.OwnershipUnavailable {
		policy.Codeowners = bytes.Clone(policy.Codeowners)
		idx.frozenRebuildParsePolicy.Store(&policy)
	}
}

// Bump this for a change to detached fact capture that does not change the
// binary layout or the shared native contract extraction policy.
// 2: capture empty local AST type lookups for checked handler replay.
// 3: keep Go contract shapes within their declaration.
// 4: capture checked canonical fixture-file anchors.
const rebuildContractCaptureVersion = 4

// 1: replay the native cold streaming extractor before byte-only processing.
const rebuildStreamingCaptureVersion = 1

// 3: Go package-scope builtin declarations on the file receipt.
// 4: JS/TS lexical-scope bindings, unproved user receivers and global-alias writes (host delegates included).
// 5: JS/TS lexical/function scopes, scoped types and writes, and additional mutation forms (host delegates included).
// 6: JS/TS var and early-declared alias writes, global-object alias writes, and Annex B block-function bindings.
// 7: JS/TS writes through redeclared or scoped aliases, nested global aliases, and Annex B outer bindings.
// 8: JS/TS writes through aliases of computed builtin constructor properties.
// 9: JS/TS writes through chains of declaration aliases.
const rebuildBuiltinReceiverCaptureVersion = 9

// ES module capture is independent of builtin receivers and held script hosts.
// 2: Export rows carry the local declaration line used to prove binding.
// 3: Capture super dot calls and scoped local member owner evidence.
// 4: Prove non-static method definitions and veto unproved owner spellings.
// 5: Do not attest getters or setters as direct call targets.
const rebuildJSTSModuleCaptureVersion = 5

func capturesRebuildJSTSModuleFacts(lang string) bool {
	return lang == "javascript" || lang == "typescript"
}

// The same language selection controls parser opt-in and receipt invalidation.
func capturesRebuildBuiltinReceiverFacts(lang string) bool {
	switch lang {
	case "go", "javascript", "typescript", "vue", "svelte", "astro", "html":
		return true
	}
	return false
}

// The rebuild worker binds the effective event-bus override once. Both the
// file-node stamp and capture use the same snapshot as every key lookup.
type rebuildContractPolicy struct {
	eventBus []contracts.EventBusBoundary
	suffix   []byte
}

func (idx *Indexer) rebuildContractPolicy() *rebuildContractPolicy {
	boundaries := idx.eventBusBoundaries()
	// A rebuild job's config comes from the frozen JSON request. Bind all
	// settings in the file-node stamp, not just the capture detectors' knobs.
	settings, _ := json.Marshal(struct {
		Settings config.IndexConfig
		EventBus []contracts.EventBusBoundary
	}{contractExtractionSettings(idx.config), boundaries})
	return &rebuildContractPolicy{eventBus: boundaries, suffix: rebuildContractRecipeSuffix(settings)}
}

func rebuildContractRecipeSuffix(settings []byte) []byte {
	var b []byte
	for _, version := range []string{contractExtractionPolicyVersion, contractDependencyInputVersion, contracts.RecordFingerprintVersion} {
		b = binary.AppendUvarint(b, uint64(len(version)))
		b = append(b, version...)
	}
	digest := blake3.Sum256(settings)
	return append(b, digest[:]...)
}

// rebuildExtractorRecipe binds ordinary extraction and contract fact policy.
// Include admissible refinement versions before looking up a receipt, when
// the current bytes may no longer be available for a content probe.
func (idx *Indexer) rebuildExtractorRecipe(base rebuildDigest, input rebuildInput) rebuildDigest {
	ordinary := idx.rebuildBaseExtractorRecipe(base, input)
	domain := "gortex/rebuild/contract-parse\x00"
	captureReceiver := capturesRebuildBuiltinReceiverFacts(input.Language)
	if captureReceiver {
		domain = "gortex/rebuild/contract-parse-receiver\x00"
	}
	var streaming bool
	if idx.registry != nil {
		ext, _ := idx.registry.GetByLanguage(input.Language)
		streaming = idx.rebuildStreamingExtractor(ext) != nil
	}
	if streaming {
		domain = "gortex/rebuild/contract-parse-streaming\x00"
	}
	if capturesRebuildJSTSModuleFacts(input.Language) {
		domain = "gortex/rebuild/contract-parse-jsts-module\x00"
	}
	b := append([]byte(domain), ordinary[:]...)
	b = append(b, store_pebble.ContractParseFactsFormat)
	if streaming {
		b = binary.AppendUvarint(b, rebuildStreamingCaptureVersion)
	}
	if captureReceiver {
		b = binary.AppendUvarint(b, rebuildBuiltinReceiverCaptureVersion)
	}
	if capturesRebuildJSTSModuleFacts(input.Language) {
		b = binary.AppendUvarint(b, rebuildJSTSModuleCaptureVersion)
	}
	b = binary.AppendUvarint(b, rebuildContractCaptureVersion)
	// Only Elixir receipts change; reject a cached pre-canonicalization slice.
	if input.Language == "elixir" {
		b = binary.AppendUvarint(b, 1) // unordered Elixir extraction groups
	}
	b = binary.AppendUvarint(b, postExtractionPolicyVersion)
	b = binary.AppendUvarint(b, uint64(extractorVersionForLang(input.Language)))
	if parser.ExtensionNeedsContentProbe(input.Path) {
		for _, lang := range possibleRebuildLanguageRefinements(input.Path) {
			if lang != input.Language {
				b = binary.AppendUvarint(b, uint64(len(lang)))
				b = append(b, lang...)
				b = binary.AppendUvarint(b, uint64(extractorVersionForLang(lang)))
			}
		}
	}
	b = binary.AppendUvarint(b, 0) // end refinement versions
	policy := idx.frozenRebuildContractPolicy.Load()
	if policy == nil {
		policy = idx.rebuildContractPolicy()
	}
	return blake3.Sum256(append(b, policy.suffix...))
}

// The ordinary recipe is also the prefix of the contract recipe. Keep the
// last-match-wins CODEOWNERS order and the existing Go Temporal policy.
func (idx *Indexer) rebuildBaseExtractorRecipe(base rebuildDigest, input rebuildInput) rebuildDigest {
	graphPath := pathkey.Normalize(input.Path)
	version := byte(4) // v4 binds effective clone extraction to the receipt.
	if graphPath != input.Path {
		version = 5 // Keep the NFC graph-key variant distinct.
	}
	cloneMode := byte(0)
	if idx.config.Coverage.IsEnabled("clones") {
		cloneMode = 1
	}
	b := append([]byte{'r', version, cloneMode}, base[:]...)
	appendList := func(values []string) {
		b = binary.AppendUvarint(b, uint64(len(values)))
		for _, value := range values {
			b = binary.AppendUvarint(b, uint64(len(value)))
			b = append(b, value...)
		}
	}
	var owners []string
	if idx.config.Coverage.IsEnabled("ownership") {
		owners = codeowners.MatchFile(graphPath, idx.loadCodeownersRules())
	}
	appendList(owners)
	if input.Language == "go" {
		appendList(idx.extractionOptionsValue().TemporalEnvHelpers())
	}
	return blake3.Sum256(b)
}
