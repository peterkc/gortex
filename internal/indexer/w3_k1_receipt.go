// W3 CI-only receipt instrumentation; apply only to a disposable Product export.
package indexer

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"unicode/utf8"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph/store_pebble"
)

func w3ProductAppend(name string, value any) (err error) {
	f, err := os.OpenFile(filepath.Join(os.Getenv("W3_OUT"), name), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	return json.NewEncoder(f).Encode(value)
}

func w3ProductReceipt(input rebuildInput, extractorRecipe, key rebuildDigest, raw []byte, base store_pebble.ParseFacts, facts *contracts.FileFacts, reused bool) error {
	if os.Getenv("W3_PRODUCT_CHILD") != "1" {
		return nil
	}
	if os.Getenv("W3_OUT") == "" {
		return errors.New("missing W3_OUT for parse receipt")
	}
	if !utf8.ValidString(input.Path) {
		return fmt.Errorf("parse receipt owner %q is not valid UTF-8", input.Path)
	}
	hints, err := w3K1Project(base.Edges)
	if err != nil {
		return fmt.Errorf("parse receipt %q: %w", input.Path, err)
	}
	// Preserve every producer in actual admission order, including duplicate
	// node IDs and edge keys; a receipt is not a final winner graph.
	record := map[string]any{
		"input": input, "key": fmt.Sprintf("%x", key), "sha256": fmt.Sprintf("%x", sha256.Sum256(raw)),
		"payload_bytes": len(raw), "base": base, "contract_facts": facts, "reused": reused,
		"extractor_recipe": fmt.Sprintf("%x", extractorRecipe), "receiver_hints_v1": hints,
	}
	if err := w3ProductAppend("parse-receipts.ndjson", record); err != nil {
		return err
	}
	if os.Getenv("W3_SCOPE") == "supported" && !rebuildLinkedExtractor(base.EffectiveLanguage) {
		return fmt.Errorf("supported W3 input %q admitted deferred language %q", input.Path, base.EffectiveLanguage)
	}
	return nil
}
