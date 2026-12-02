// W3 disposable AC-64/81 observer. Never copy to the product branch.
package indexer

import (
	"maps"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"slices"

	"github.com/zzet/gortex/internal/graph/store_pebble"
)

// The exact product child runs one build. The frozen map is installed once
// before any link reads and is not modified by an observer or producer.
var w3HoldoutReceiptKeys map[rebuildDigest]string

func (idx *Indexer) w3HoldoutFreezeReceipts(job rebuildFileStages, census *rebuildExtractorCensus) error {
	if os.Getenv("W3_PRODUCT_CHILD") != "1" {
		return nil
	}
	if w3HoldoutReceiptKeys != nil {
		return fmt.Errorf("holdout receipt observer already started")
	}
	keys := make(map[rebuildDigest]string)
	err := store_pebble.W3ProductRows("holdout-checked-receipts.ndjson", false, func(enc *json.Encoder) error {
		for _, input := range job.inputs {
			held, err := census.holdsOutLinkInput(input.Path)
			if err != nil { return err }
			if !held { continue }
			recipe := idx.rebuildExtractorRecipe(job.recipes[input.Language], input)
			key := input.parseKey(recipe)
			if other, ok := keys[key]; ok {
				return fmt.Errorf("ambiguous held receipt key %x for %q and %q", key, other, input.Path)
			}
			keys[key] = input.Path
			if err := enc.Encode([]any{"held-receipt", input.Path, map[string]any{
				"key": fmt.Sprintf("%x", key), "input": input, "extractor": census.byPath[input.Path],
			}}); err != nil { return err }
		}
		return nil
	})
	if err == nil { w3HoldoutReceiptKeys = keys }
	return err
}

// This closed inventory is bound to the D26 supported manifest checked by the driver.
// It declares checked parse-receipt holds, not link-free formats or link omissions.
func w3CheckD26SupportedHoldout(classifications map[string]rebuildClassificationFact, census *rebuildExtractorCensus) error {
	if census == nil || uint64(len(census.byPath)) != census.admitted {
		return fmt.Errorf("D26 supported held inventory: incomplete effective language census")
	}
	want := map[string]string{
		".gitignore": "gitignore",
		".gortex.yaml": "yaml",
		"bench/fixtures/di/angular/package.json": "json",
		"bench/fixtures/di/angular/tsconfig.json": "json",
		"bench/fixtures/di/nestjs/package.json": "json",
		"bench/fixtures/di/nestjs/tsconfig.json": "json",
	}
	for path, expected := range want {
		if language := census.byPath[path]; language != expected {
			return fmt.Errorf("D26 supported held inventory: %q effective language %q, want %q", path, language, expected)
		}
	}
	for _, path := range []string{
		"go.mod",
		"go.sum",
		"internal/thirdparty/go-pointer/go.mod",
		"internal/thirdparty/renameio/go.mod",
	} {
		if _, parsed := census.byPath[path]; parsed {
			return fmt.Errorf("D26 supported held inventory: nonparse support %q has parse receipt", path)
		}
	}
	for path, language := range census.byPath {
		if language == "" || (!rebuildLinkedExtractor(language) && want[path] != language) {
			return fmt.Errorf("D26 supported held inventory: unexpected held receipt %q (%q)", path, language)
		}
	}
	for path, fact := range classifications {
		if rebuildHoldsOutCheckedSkip(fact) {
			return fmt.Errorf("D26 supported held inventory: unexpected held checked skip %q (%q)", path, fact.Language)
		}
	}
	return nil
}

// The separate NestJS context fixture has exactly two held parse receipts.
// Check effective extractor IDs, not filename suffixes, before observing raw p.
func w3CheckNestContextHoldout(classifications map[string]rebuildClassificationFact, census *rebuildExtractorCensus) error {
	if census == nil || uint64(len(census.byPath)) != census.admitted {
		return fmt.Errorf("R53 NestJS held inventory: incomplete effective language census")
	}
	want := map[string]string{
		"bench/fixtures/di/nestjs/package.json":  "json",
		"bench/fixtures/di/nestjs/tsconfig.json": "json",
	}
	for path, expected := range want {
		if language := census.byPath[path]; language != expected {
			return fmt.Errorf("R53 NestJS held inventory: %q effective language %q, want %q", path, language, expected)
		}
	}
	for path, language := range census.byPath {
		if language == "" || (!rebuildLinkedExtractor(language) && want[path] != language) {
			return fmt.Errorf("R53 NestJS held inventory: unexpected held receipt %q (%q)", path, language)
		}
	}
	for path, fact := range classifications {
		if rebuildHoldsOutCheckedSkip(fact) {
			return fmt.Errorf("R53 NestJS held inventory: unexpected held checked skip %q (%q)", path, fact.Language)
		}
	}
	return nil
}

// Observe the open at the actual read seam, including an attempted forbidden
// read before its disk effect. The sole raw-only audit is named separately.
func w3HoldoutReadReceipt(key rebuildDigest, omission bool, payload []byte) error {
	path, held := w3HoldoutReceiptKeys[key]
	if !held { return nil }
	if !omission {
		failure := fmt.Errorf("held receipt %x %q reopened outside D83 raw omission audit", key, path)
		if err := w3ProductAppend("holdout-receipt-opens.ndjson", []any{"forbidden-open", path, map[string]any{
			"key": fmt.Sprintf("%x", key), "error": failure.Error(),
		}}); err != nil { return fmt.Errorf("%w; trace: %w", failure, err) }
		return failure
	}
	event := "D83-raw-omission-open"
	value := map[string]any{"key": fmt.Sprintf("%x", key)}
	if payload != nil {
		event = "D83-raw-omission-checked"
		value["payload_sha256"] = fmt.Sprintf("%x", sha256.Sum256(payload))
		value["payload_bytes"] = len(payload)
	}
	return w3ProductAppend("holdout-receipt-opens.ndjson", []any{event, path, value})
}

func w3HoldoutEarly(family string, key, value any) error {
	if os.Getenv("W3_PRODUCT_CHILD") != "1" {
		return nil
	}
	return w3ProductAppend("holdout-early-sources.ndjson", []any{family, key, value})
}

func w3HoldoutCloneIDs(predecessors rebuildClonePredecessors) error {
	if os.Getenv("W3_PRODUCT_CHILD") != "1" {
		return nil
	}
	return store_pebble.W3ProductRows("holdout-clone-ids.ndjson", false, func(enc *json.Encoder) error {
		return enc.Encode(predecessors.contracts)
	})
}

// Strictly compare what reaches both live readers with the exact early set.
// A JSON null map differs from a built-empty object; the latter must pass.
func w3HoldoutCheckConsumerIDs(ids rebuildEarlyContractIDs) error {
	if os.Getenv("W3_PRODUCT_CHILD") != "1" {
		return nil
	}
	dispatch, err := os.ReadFile(os.Getenv("W3_OUT") + "/holdout-position-1-dispatch.ndjson")
	if err != nil { return err }
	var call struct { IDs rebuildEarlyContractIDs `json:"ids"`; Selected bool `json:"selected"` }
	if err := json.Unmarshal(dispatch, &call); err != nil { return err }
	if ids == nil || call.IDs == nil || !maps.Equal(ids, call.IDs) {
		return fmt.Errorf("unbuilt or mismatched position 1 dispatch IDs")
	}
	names := []string{"holdout-clone-ids.ndjson"}
	if call.Selected { names = append(names, "holdout-position-1-ids.ndjson") }
	for _, name := range names {
		b, err := os.ReadFile(os.Getenv("W3_OUT") + "/" + name)
		if err != nil { return err }
		var seen rebuildEarlyContractIDs
		if err := json.Unmarshal(b, &seen); err != nil { return err }
		if ids == nil || seen == nil || len(ids) != len(seen) {
			return fmt.Errorf("%s: unbuilt or different-size early ID set", name)
		}
		ordered := make([]string, 0, len(ids))
		for id := range ids { ordered = append(ordered, id) }
		slices.Sort(ordered)
		for _, id := range ordered {
			if path, ok := seen[id]; !ok || path != ids[id] {
				return fmt.Errorf("%s: early ID %q differs from consumer map", name, id)
			}
		}
	}
	return nil
}
