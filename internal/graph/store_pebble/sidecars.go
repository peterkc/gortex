package store_pebble

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/storage"
)

// Sidecars live in the same physical generation as graph rows. These names
// are the seal inventory: adding a writer requires adding its decoder here.
const sidecarPrefix byte = 0x80
const (
	fileMetaNS byte = iota + 1
	fileMtimeNS
	fileFailureNS
	refFactNS
	refFileNS
	refTargetNS
	constantNS
	constantFileNS
	cloneNS
	cloneInitializedNS
	producerNS
	repoStateNS
	manifestMetaNS
	manifestEntryNS
	derivationNS
	enrichmentStateNS
	churnNS
	churnRepoNS
	coverageNS
	coverageRepoNS
	releaseNS
	releaseRepoNS
	blameNS
	blameRepoNS
	cloneOwnerNS
	contractInputNS
	contractWorkNS
	contractWorkScopeNS
	contractStateNS
	contractReceiptNS
	contractReceiptKeyNS
	contractReceiptOwnerNS
	contractBaselineNS
	contractReceiptStampNS
	bindingNS
	bindingFileNS
)

var sidecarNames = map[byte]string{
	fileMetaNS: "file_metadata", fileMtimeNS: "file_receipts", fileFailureNS: "file_failures",
	refFactNS: "ref_facts", refFileNS: "ref_by_file", refTargetNS: "ref_by_target",
	constantNS: "constants", constantFileNS: "constants_by_file", cloneNS: "clone_corpus",
	cloneOwnerNS: "clone_by_node", cloneInitializedNS: "clone_initialized", producerNS: "producer_completeness",
	repoStateNS: "repository_index_state", manifestMetaNS: "input_manifest_meta",
	manifestEntryNS: "input_manifest_entries", derivationNS: "derivation_stamps",
	enrichmentStateNS: "enrichment_state", churnNS: "churn", churnRepoNS: "churn_by_repo",
	coverageNS: "coverage", coverageRepoNS: "coverage_by_repo", releaseNS: "releases",
	releaseRepoNS: "releases_by_repo", blameNS: "blame", blameRepoNS: "blame_by_repo",
	bindingNS: "semantic_bindings", bindingFileNS: "semantic_bindings_by_file",
	contractInputNS: "contract_inputs", contractWorkNS: "contract_work", contractWorkScopeNS: "contract_work_by_scope",
	contractStateNS: "contract_state", contractReceiptNS: "contract_receipts", contractReceiptKeyNS: "contract_receipts_by_key",
	contractReceiptOwnerNS: "contract_keys_by_owner", contractBaselineNS: "contract_receipt_baselines", contractReceiptStampNS: "contract_receipt_stamps",
}

type namespaceInventory struct {
	Name string `json:"name"`
	Rows uint64 `json:"rows"`
}

func sidecarKey(namespace byte, parts ...string) []byte {
	key := []byte{sidecarPrefix, namespace}
	for _, part := range parts {
		key = hex.AppendEncode(key, []byte(part))
		key = append(key, '/')
	}
	return key
}
func sidecarParts(key []byte) ([]string, error) {
	if len(key) < 2 || key[0] != sidecarPrefix || sidecarNames[key[1]] == "" || len(key) > 2 && key[len(key)-1] != '/' {
		return nil, invalid("invalid sidecar key")
	}
	parts := []string{}
	if len(key) == 2 {
		return parts, nil
	}
	for _, encoded := range strings.Split(string(key[2:len(key)-1]), "/") {
		decoded, err := hex.DecodeString(encoded)
		if err != nil {
			return nil, invalid("invalid sidecar key component")
		}
		parts = append(parts, string(decoded))
	}
	return parts, nil
}
func putSidecar(w *baseWrite, key []byte, value any) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return w.b.Set(key, raw, nil)
}
func sidecarValue[T any](r baseRows, key []byte) (out T, found bool, err error) {
	raw, err := r.get(key)
	if err != nil || raw == nil {
		return out, false, err
	}
	err = json.Unmarshal(raw, &out)
	return out, err == nil, err
}
func scanSidecars[T any](r baseRows, prefix []byte, visit func([]string, T) (bool, error)) error {
	return scanSidecarsRange(r, prefix, prefixEnd(prefix), visit)
}
func scanSidecarsRange[T any](r baseRows, lower, upper []byte, visit func([]string, T) (bool, error)) error {
	return r.scanRange(lower, upper, func(key, raw []byte) (bool, error) {
		parts, err := sidecarParts(key)
		if err != nil {
			return false, err
		}
		var value T
		if err = json.Unmarshal(raw, &value); err != nil {
			return false, err
		}
		return visit(parts, value)
	})
}
func (s *store) readContext(ctx context.Context, visit func(baseRows) error) (err error) {
	if err = contextError(ctx, "read payload", versionRef{}); err != nil {
		return err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return fail(staleOwner, "read payload", versionRef{}, errors.New("generation is closed"))
	}
	snapshot := s.db.NewSnapshot()
	s.readers.Add(1)
	s.mu.Unlock()
	defer s.readers.Done()
	defer func() { err = errors.Join(err, snapshot.Close()) }()
	if err = visit(baseRows{snapshot}); err != nil {
		return err
	}
	return ctx.Err()
}
func deleteSidecarPrefix(w *baseWrite, prefix []byte) error {
	return w.b.DeleteRange(prefix, prefixEnd(prefix), nil)
}
func sealedSidecarInventory(ctx context.Context, r baseRows) ([]namespaceInventory, error) {
	counts := map[byte]uint64{}
	err := r.scan([]byte{sidecarPrefix}, func(key, raw []byte) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if _, err := sidecarParts(key); err != nil {
			return false, err
		}
		if err := validateSidecarValue(key[1], raw); err != nil {
			return false, err
		}
		if err := validateBindingSidecar(r, key, raw); err != nil {
			return false, err
		}
		if err := validateContractSidecar(r, key); err != nil {
			return false, err
		}
		counts[key[1]]++
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]namespaceInventory, 0, len(counts))
	for namespace, count := range counts {
		out = append(out, namespaceInventory{Name: sidecarNames[namespace], Rows: count})
	}
	slices.SortFunc(out, func(a, b namespaceInventory) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}
func copySidecars(ctx context.Context, source baseRows, destination *store) error {
	// rebuildDense validates the source inventory before this only call.
	// Bound construction memory without syncing one transaction per row.
	type row struct{ key, value []byte }
	batch := make([]row, 0, 128)
	flush := func() error {
		err := destination.write(func(w *baseWrite) error {
			for _, entry := range batch {
				if err := w.b.Set(entry.key, entry.value, nil); err != nil {
					return err
				}
			}
			return nil
		})
		batch = batch[:0]
		return err
	}
	if err := source.scan([]byte{sidecarPrefix}, func(key, raw []byte) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		batch = append(batch, row{key: bytes.Clone(key), value: bytes.Clone(raw)})
		if len(batch) < cap(batch) {
			return true, nil
		}
		err := flush()
		return err == nil, err
	}); err != nil {
		return err
	}
	if len(batch) == 0 {
		return nil
	}
	return flush()
}
func validateRequiredProducers(r baseRows, required []string) error {
	for _, name := range required {
		row, found, err := sidecarValue[storage.ProducerCompleteness](r, sidecarKey(producerNS, name))
		if err != nil {
			return err
		}
		if !found || row.Producer != name || row.State != storage.ProducerStateComplete {
			return fmt.Errorf("%w: required producer %q is not complete", storage.ErrPayloadGenerationIncomplete, name)
		}
	}
	return nil
}

func decodeSidecarSchema[T any](raw []byte) error {
	var value T
	if string(raw) == "null" {
		return invalid("null sidecar value")
	}
	return json.Unmarshal(raw, &value)
}
func validateSidecarValue(namespace byte, raw []byte) error {
	switch namespace {
	case bindingFileNS:
		return decodeSidecarSchema[graph.SemanticBindingSite](raw)
	case bindingNS:
		return decodeSidecarSchema[graph.SemanticBindingType](raw)
	case fileMetaNS:
		return decodeSidecarSchema[graph.FileMetaRow](raw)
	case fileMtimeNS:
		return decodeSidecarSchema[int64](raw)
	case fileFailureNS:
		return decodeSidecarSchema[graph.FileIndexFailure](raw)
	case refFactNS:
		return decodeSidecarSchema[graph.RefFact](raw)
	case refFileNS, refTargetNS:
		return decodeSidecarSchema[[]byte](raw)
	case constantNS:
		return decodeSidecarSchema[graph.ScopedConstantValueRow](raw)
	case constantFileNS, churnRepoNS, coverageRepoNS, releaseRepoNS, blameRepoNS, cloneOwnerNS:
		return decodeSidecarSchema[string](raw)
	case cloneNS:
		return decodeSidecarSchema[graph.CloneCorpusRow](raw)
	case cloneInitializedNS:
		return decodeSidecarSchema[bool](raw)
	case producerNS:
		return decodeSidecarSchema[storage.ProducerCompleteness](raw)
	case repoStateNS:
		return decodeSidecarSchema[graph.RepoIndexState](raw)
	case manifestMetaNS:
		return decodeSidecarSchema[storage.InputManifestMeta](raw)
	case manifestEntryNS:
		return decodeSidecarSchema[storage.InputManifestEntry](raw)
	case derivationNS:
		return decodeSidecarSchema[int](raw)
	case enrichmentStateNS:
		return decodeSidecarSchema[graph.EnrichmentState](raw)
	case churnNS:
		return decodeSidecarSchema[graph.ChurnEnrichment](raw)
	case coverageNS:
		return decodeSidecarSchema[graph.CoverageEnrichment](raw)
	case releaseNS:
		return decodeSidecarSchema[graph.ReleaseEnrichment](raw)
	case blameNS:
		return decodeSidecarSchema[graph.BlameEnrichment](raw)
	case contractInputNS:
		return decodeSidecarSchema[graph.ContractInputState](raw)
	case contractWorkNS:
		return decodeSidecarSchema[graph.ContractWork](raw)
	case contractWorkScopeNS:
		return decodeSidecarSchema[string](raw)
	case contractStateNS:
		return decodeSidecarSchema[graph.ContractState](raw)
	case contractReceiptNS:
		return decodeSidecarSchema[graph.ContractBoundaryReceipt](raw)
	case contractReceiptKeyNS, contractReceiptOwnerNS:
		return decodeSidecarSchema[bool](raw)
	case contractBaselineNS:
		return decodeSidecarSchema[graph.ContractBoundaryReceiptBaseline](raw)
	case contractReceiptStampNS:
		return decodeSidecarSchema[storage.ContractBoundaryReceiptStamp](raw)
	default:
		return invalid("unknown sidecar namespace")
	}
}
