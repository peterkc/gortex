// Disposable offline C3 companion. Not part of the Product or guest.
package store_pebble

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/zeebo/blake3"

	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/modules"
	"github.com/zzet/gortex/internal/pathkey"
)

// This guard sees the actual unfiltered writer stream. C5 still proves the
// ordinary population independently; no acceptance here implies C5 equality.
func w3K3SpringBatch(input w3K3EdgeInput) ([3]int, error) {
	var counts [3]int // N, E, split T
	seen := make(map[string]struct{})
	var charged int64
	err := w3K3EdgeRead(input, false, func(line []byte) error {
		parts, err := w3K3EdgeArray(line, 3)
		if err != nil {
			return err
		}
		family, err := w3K3EdgeString(parts[0])
		if err != nil {
			return err
		}
		index, key, err := w3K3SpringBatchRow(family, parts[1], parts[2])
		if err != nil {
			return err
		}
		if _, dup := seen[key]; dup {
			return fmt.Errorf("duplicate prewrite identity")
		}
		charged += 80 + int64(len(key))
		if charged > w3K3EdgeMaxProjection || index == 1 && counts[index] >= w3K3EdgeMaxEdges || index != 1 && counts[index] >= w3K3EdgeMaxNodes {
			return fmt.Errorf("over-limit prewrite identity set")
		}
		seen[key] = struct{}{}
		counts[index]++
		return nil
	})
	if err != nil {
		return [3]int{}, err
	}
	if len(seen) == 0 {
		return [3]int{}, fmt.Errorf("missing ordinary prewrite witness")
	}
	return counts, nil
}

func w3K3SpringBatchRow(family string, key, body json.RawMessage) (int, string, error) {
	switch family {
	case "shape":
		id, err := w3K3EdgeString(key)
		if err != nil || id == "" {
			return 0, "", fmt.Errorf("invalid split shape identity")
		}
		shape, err := w3K3ProjectionLeaf[*contracts.Shape](body)
		if err != nil || shape == nil || shape.Notes != nil {
			return 0, "", fmt.Errorf("invalid or unqualified split shape")
		}
		if _, err := encodeContractShape(shape); err != nil {
			return 0, "", err
		}
		return 2, string(contractShapeKey(id)), nil
	case "N", "E":
	default:
		return 0, "", fmt.Errorf("forbidden prewrite family %q", family)
	}

	fields, err := w3K3ProjectionLeaf[map[string]json.RawMessage](body)
	name := "node"
	if family == "E" {
		name = "edge"
	}
	entity := fields[name]
	if err != nil || len(fields) != 2 || entity == nil || fields["meta_types"] == nil {
		return 0, "", fmt.Errorf("missing exact typed prewrite payload")
	}
	typed, err := w3K3ProjectionMeta(fields["meta_types"], 0)
	if err != nil {
		return 0, "", err
	}
	meta, ok := typed.(map[string]any)
	if !ok {
		return 0, "", fmt.Errorf("prewrite metadata is not a map")
	}
	if family == "N" {
		id, err := w3K3EdgeString(key)
		var n graph.Node
		if err != nil || id == "" || json.Unmarshal(entity, &n) != nil || id != n.ID ||
			graph.IsProxyNode(&n) || graph.IsProxyID(id) || graph.IsBuiltinStub(id) || graph.IsUnresolvedTarget(id) ||
			strings.HasPrefix(id, rebuildExternalImportPrefix) || !n.FetchedAt.IsZero() {
			return 0, "", fmt.Errorf("invalid prewrite N identity or scope")
		}
		n.Meta = meta
		encoded, err := json.Marshal(&n)
		if err != nil || !bytes.Equal(entity, encoded) || bytes.Contains(encoded, []byte("\uFFFD")) {
			return 0, "", fmt.Errorf("typed prewrite N disagrees with logical body")
		}
		if n.Kind != graph.KindContract || n.Language != "contract" {
			return 0, "", fmt.Errorf("forbidden prewrite N role %q", n.Kind)
		}
		if _, exists := n.Meta["shape"]; exists {
			return 0, "", fmt.Errorf("prewrite N contains inline shape")
		}
		if _, err := encodeNodeRecord(&n, appendContractRowMetadata); err != nil {
			return 0, "", err
		}
		return 0, string(pendingNodeKey(id)), nil
	}

	var e w3K3EdgeLogical
	if err := json.Unmarshal(entity, &e); err != nil {
		return 0, "", err
	}
	e.Confidence, e.Meta = math.Float64frombits(e.ConfidenceBits), meta
	want, err := json.Marshal(w3K3EdgeLogicalKey(&e.Edge))
	if err != nil || !bytes.Equal(want, key) || e.From == "" || e.To == "" || graph.StructuralEdgeTargetInvalid(e.Kind, e.To) {
		return 0, "", fmt.Errorf("invalid prewrite E identity")
	}
	encoded, err := w3K3ProjectionEdgeBody(&e.Edge)
	if err != nil || !bytes.Equal(entity, encoded) || bytes.Contains(encoded, []byte("\uFFFD")) {
		return 0, "", fmt.Errorf("typed prewrite E disagrees with logical body")
	}
	switch e.Kind {
	case graph.EdgeProvides, graph.EdgeConsumes, graph.EdgeHandlesRoute:
	case graph.EdgeCalls:
		if via, _ := e.Meta["via"].(string); via == "spring.Bean" {
			return 0, "", fmt.Errorf("forbidden prewrite E role spring.Bean")
		}
		return 0, "", fmt.Errorf("invalid prewrite Call role")
	default:
		return 0, "", fmt.Errorf("forbidden prewrite E role %q", e.Kind)
	}
	if _, err := encodeEdgeRecord(&e.Edge, appendContractRowMetadata); err != nil {
		return 0, "", err
	}
	return 1, string(pendingEdgeKey(&e.Edge)), nil
}

const (
	w3K3SpringProduct = "e6a607f03997da331d2ef1cbd6ddff51e6a4c7a3"
	w3K3SpringTree = "432635adf2e055a672c802d482f8321b7bd074d1"
	w3K3SpringSource = "bac1db5d89d0b8fa2fa4a73628cefa98293e1e69"
	w3K3SpringManifest = "68a6a518de43eb6c315fd06dccbc5ca5e0be2d5bf22f3cd4737ac7140f565022"
)

var w3K3SpringSupport = map[string]string{
	".gitignore": "gitignore",
	".gortex.yaml": "yaml",
	"bench/fixtures/di/angular/package.json": "json",
	"bench/fixtures/di/angular/tsconfig.json": "json",
	"bench/fixtures/di/nestjs/package.json": "json",
	"bench/fixtures/di/nestjs/tsconfig.json": "json",
}

type w3K3SpringEpoch struct {
	Arm string `json:"arm"`
	Spill int `json:"spill_threshold"`
	Product string `json:"product"`
	Tree string `json:"tree"`
	Manifest string `json:"manifest_sha256"`
	Seal string `json:"guest_sha256"`
}

type w3K3SpringCut struct {
	Logical w3K3EdgeInput `json:"logical"`
	Physical w3K3EdgeInput `json:"physical"`
	Witness *w3K3EdgeInput `json:"witness,omitempty"`
}

type w3K3SpringSpec struct {
	GeneratedDir string `json:"generated_dir,omitempty"`
	w3K3SpringEpoch
	AfterMain w3K3SpringCut `json:"after_main"`
	PreFramework w3K3SpringCut `json:"pre_framework_1"`
	Relations w3K3SpringCut `json:"published_relations"`
	Contracts w3K3SpringCut `json:"published_contracts"`
	Publication w3K3SpringCut `json:"publication"`
	ProductInput w3K3EdgeInput `json:"product_input"`
	StageResults w3K3EdgeInput `json:"stage_results"`
	Complete w3K3EdgeInput `json:"product_complete"`
	Batch w3K3EdgeInput `json:"contract_batches"`
	EarlyIDs w3K3EdgeInput `json:"early_contract_ids"`
	Census w3K3EdgeInput `json:"census"`
	Frozen w3K3EdgeInput `json:"frozen_inputs"`
	Qualified w3K3EdgeInput `json:"qualified_cohort"`
}

// Produced by the trusted offline join, only after owner/D72/skip and frozen
// sidecar checks. Not an assertion from the worker or a terminal projection.
// These facts are negative-space premises; the actual census, node cuts and
// artifact primaries still have to close against them.
type w3K3SpringQualified struct {
	w3K3SpringEpoch
	Sources map[string]string `json:"checked_sources"`
	Scope w3K3SpringScope `json:"scope"`
	Input HeadDigest `json:"input"`
	Recipe HeadDigest `json:"recipe"`
	Frozen HeadDigest `json:"frozen"`
	Origins map[string]w3K3SpringOrigin `json:"origins"` // keyed by literal path
}

type w3K3SpringScope struct {
	Repo string `json:"repo_prefix"`
	Workspace string `json:"workspace_id"`
}

type w3K3SpringFile struct {
	ID string `json:"id"`
	FilePath string `json:"file_path"`
	Language string `json:"language"`
	w3K3SpringScope
}

type w3K3SpringOrigin struct {
	Status string `json:"status"` // parsed-live, parsed-held, skip-live, skip-held, nonparse
	Extractor string `json:"extractor"`
	File *w3K3SpringFile `json:"file"` // actual File identity; nil for nonparse/qualified non-File receipt
}

type w3K3SpringResult struct {
	Status string `json:"status"`
	FixtureOnly bool `json:"fixture_only"`
	ServingCredit bool `json:"serving_credit"`
	CheckedNodes [2]int `json:"private_nodes"`
	CheckedEdges [2]int `json:"private_edges"`
	CheckedUndo int `json:"old_node_journal_rows"`
	Origins int `json:"origins"`
	Artifacts int `json:"manifest_artifacts"`
	Projected int `json:"projected_files"`
	Ordinary [3]int `json:"ordinary_prewrite_n_e_t"`
	Calls int `json:"unchanged_ordinary_calls"`
	Roles map[string]int `json:"spring_roles"`
}

func (s w3K3SpringSpec) paths() error {
	dir := filepath.Dir(s.AfterMain.Logical.Path)
	if filepath.Base(dir) != s.Arm || !((s.Arm == "PRODUCT" && s.Spill == 1<<20) || (s.Arm == "PRODUCT-1" && s.Spill == 1)) ||
		s.Product != w3K3SpringProduct || s.Tree != w3K3SpringTree || s.Manifest != w3K3SpringManifest || !w3K3EdgeDigest(s.Seal) {
		return fmt.Errorf("foreign Spring arm, spill or pin")
	}
	generated, err := w3K3GeneratedArmDir(dir, s.Arm, s.GeneratedDir)
	if err != nil { return err }
	if s.Qualified.Path != filepath.Join(generated, "qualified-spring-cohort.ndjson") {
		return fmt.Errorf("foreign same-arm path for qualified-spring-cohort.ndjson")
	}
	for name, input := range map[string]w3K3EdgeInput{
		"product-input.ndjson": s.ProductInput, "stage-results.ndjson": s.StageResults, "product-complete.ndjson": s.Complete,
		"contract-batches.ndjson": s.Batch, "early-contract-ids.ndjson": s.EarlyIDs,
		"census.ndjson": s.Census, "frozen-inputs.ndjson.gz": s.Frozen,
	} {
		if input.Path != filepath.Join(dir, name) {
			return fmt.Errorf("foreign same-arm path for %s", name)
		}
	}
	for i, cut := range []w3K3SpringCut{s.AfterMain, s.PreFramework, s.Relations, s.Contracts, s.Publication} {
		name := [...]string{"after-main", "pre-framework-1", "published-relations", "published-contracts", "publication"}[i]
		if cut.Logical.Path != filepath.Join(dir, name+".ndjson") || cut.Physical.Path != filepath.Join(dir, name+"-physical.ndjson.gz") ||
			i < 2 && cut.Witness != nil || i >= 2 && (cut.Witness == nil || cut.Witness.Path != filepath.Join(dir, name+"-witness.ndjson")) {
			return fmt.Errorf("foreign same-arm cut descriptor for %s", name)
		}
	}
	return nil
}

func w3K3SpringOne(input w3K3EdgeInput, value any) error {
	seen := false
	err := w3K3EdgeRead(input, false, func(line []byte) error {
		if seen {
			return fmt.Errorf("duplicate single-row input")
		}
		seen = true
		if err := json.Unmarshal(line, value); err != nil {
			return err
		}
		body, err := json.Marshal(value)
		if err != nil || !bytes.Equal(line, body) {
			return fmt.Errorf("noncanonical single-row input")
		}
		return nil
	})
	if err == nil && !seen {
		return fmt.Errorf("missing single-row input")
	}
	return err
}

func w3K3SpringQualification(s w3K3SpringSpec) (w3K3SpringQualified, map[string]w3K3SpringFile, error) {
	var q w3K3SpringQualified
	if err := w3K3SpringOne(s.Qualified, &q); err != nil {
		return q, nil, err
	}
	if q.w3K3SpringEpoch != s.w3K3SpringEpoch || q.Scope != (w3K3SpringScope{}) || q.Origins == nil ||
		q.Input == (HeadDigest{}) || q.Recipe == (HeadDigest{}) || q.Frozen == (HeadDigest{}) ||
		q.Sources["census.ndjson"] != s.Census.SHA || q.Sources["frozen-inputs.ndjson.gz"] != s.Frozen.SHA ||
		q.Sources["product-input.ndjson"] != s.ProductInput.SHA || q.Sources["stage-results.ndjson"] != s.StageResults.SHA ||
		q.Sources["product-complete.ndjson"] != s.Complete.SHA {
		return q, nil, fmt.Errorf("missing, unbuilt or foreign producer cohort")
	}
	for _, name := range []string{"owner-inputs.ndjson", "parse-receipts.ndjson", "raw-admission-physical.ndjson.gz", "post-isolation-physical.ndjson.gz",
		"before-restore-held.ndjson.gz", "before-restore-holdout-scopes.ndjson", "post-restore-physical.ndjson.gz", "holdout-restored.ndjson.gz"} {
		if !w3K3EdgeDigest(q.Sources[name]) {
			return q, nil, fmt.Errorf("unqualified producer evidence %s", name)
		}
	}
	for name, extractor := range w3K3SpringSupport {
		fact, ok := q.Origins[name]
		if !ok || fact.Status != "parsed-held" || fact.Extractor != extractor {
			return q, nil, fmt.Errorf("missing or foreign named support input %q", name)
		}
	}

	admitted, err := w3K3SpringRequest(s, q)
	if err != nil {
		return q, nil, err
	}
	var census struct {
		Admitted int `json:"admitted"`
		ByID map[string]int `json:"by_id"`
		ByPath map[string]string `json:"by_path"`
		Origins map[string]string `json:"origins"`
	}
	if err := w3K3SpringOne(s.Census, &census); err != nil {
		return q, nil, err
	}
	files := make(map[string]w3K3SpringFile)
	origins := make(map[string]string)
	paths := make(map[string]string)
	counts := make(map[string]int)
	ids := make(map[string]bool)
	for raw, fact := range q.Origins {
		if raw == "" {
			return q, nil, fmt.Errorf("empty qualified literal path")
		}
		parsed := fact.Status == "parsed-live" || fact.Status == "parsed-held"
		live := fact.Status == "parsed-live" || fact.Status == "skip-live"
		graphPath := pathkey.Normalize(raw)
		switch fact.Status {
		case "parsed-live", "parsed-held", "skip-live", "skip-held":
			if _, dup := origins[graphPath]; dup {
				return q, nil, fmt.Errorf("duplicate qualified graph origin %q", graphPath)
			}
			origins[graphPath] = raw
		case "nonparse":
			if fact.File != nil || fact.Extractor != "" {
				return q, nil, fmt.Errorf("nonparse input has file or extractor %q", raw)
			}
			continue
		default:
			return q, nil, fmt.Errorf("unqualified origin classification %q", raw)
		}
		if parsed {
			if fact.Extractor == "" || RebuildLinkedExtractor(fact.Extractor) != live {
				return q, nil, fmt.Errorf("receipt extractor disagrees with producer custody for %q", raw)
			}
			paths[raw] = fact.Extractor
			counts[fact.Extractor]++
		} else if fact.Extractor != "" || fact.File == nil {
			return q, nil, fmt.Errorf("unqualified checked skip %q", raw)
		}
		if fact.File != nil {
			file := *fact.File
			if file.ID == "" || ids[file.ID] || w3K3SpringFilePath(file.ID, file.FilePath) != graphPath {
				return q, nil, fmt.Errorf("duplicate or unbound qualified File %q", raw)
			}
			ids[file.ID] = true
			if live {
				files[file.ID] = file
			}
		}
	}
	if census.ByPath == nil || census.ByID == nil || census.Origins == nil || census.Admitted != admitted || census.Admitted != len(paths) ||
		!maps.Equal(paths, census.ByPath) || !maps.Equal(counts, census.ByID) || !maps.Equal(origins, census.Origins) {
		return q, nil, fmt.Errorf("producer cohort does not close admitted census/origins")
	}
	return q, files, nil
}

// The Product input's nested request has extra evidence fields owned by the
// publication join. Read the exact observer object and bind the deciding
// epoch fields here; do not try to reconstruct the request from terminal W.
func w3K3SpringRequest(s w3K3SpringSpec, q w3K3SpringQualified) (int, error) {
	var input map[string]json.RawMessage
	if err := w3K3SpringOne(s.ProductInput, &input); err != nil {
		return 0, err
	}
	var request struct {
		Witness Witness
		ProvidersOff bool
		SkipPlaceholderSources bool
	}
	admitted, err := w3K3ProjectionLeaf[int](input["admitted"])
	if err != nil || admitted < 0 || string(input["corpus"]) != `"gortex"` || string(input["scope"]) != `"supported"` ||
		string(input["commit"]) != `"`+w3K3SpringSource+`"` || string(input["manifest_sha256"]) != `"`+s.Manifest+`"` ||
		json.Unmarshal(input["request"], &request) != nil || !request.ProvidersOff || request.SkipPlaceholderSources ||
		request.Witness.Stage != StageManifest || request.Witness.Profile != FullProfile ||
		request.Witness.Input != q.Input || request.Witness.Recipe != q.Recipe || request.Witness.FrozenInputs != q.Frozen {
		return 0, fmt.Errorf("foreign supported producer request")
	}
	var complete struct {
		Complete bool `json:"complete"`
		Elapsed int64 `json:"owner_elapsed_ns"`
		Stages []Stage `json:"stages"`
	}
	if err := w3K3SpringOne(s.Complete, &complete); err != nil {
		return 0, err
	}
	want := CoreStages()
	if !complete.Complete || !slices.Equal(complete.Stages, want[:]) {
		return 0, fmt.Errorf("incomplete producer stage sequence")
	}
	count := 0
	err = w3K3EdgeRead(s.StageResults, false, func(line []byte) error {
		fields, err := w3K3ProjectionLeaf[map[string]json.RawMessage](line)
		if err != nil {
			return err
		}
		spill, err := w3K3ProjectionLeaf[int](fields["spill_threshold"])
		if err != nil || spill != s.Spill {
			return fmt.Errorf("foreign observed producer spill")
		}
		count++
		return nil
	})
	if err == nil && count == 0 {
		err = fmt.Errorf("missing observed producer spill")
	}
	return admitted, err
}

// The checked D26 selection has exactly one root manifest writer input:
// go.mod. Match its present frozen module fact and reuse the pinned node
// constructor. Workspace/npm additions from a different selection are STOP.
const w3K3SpringRootSHA256 = "dc2a226444c5d39d2ec48bfb7b3fa5c8bd5fc24449166d5bac7908f2200fdf3d"

// Exact corpus bac1db5d89d0b8fa2fa4a73628cefa98293e1e69:go.mod bytes.
//go:embed testdata/w3_k3_supported_go_mod.txt
var w3K3SpringRootContent string

func w3K3SpringRootDigest(data []byte) ([32]byte, error) {
	if fmt.Sprintf("%x", sha256.Sum256(data)) != w3K3SpringRootSHA256 {
		return [32]byte{}, fmt.Errorf("unbound D26 go.mod SHA-256")
	}
	return blake3.Sum256(data), nil
}

func w3K3SpringManifestNodes(input w3K3EdgeInput) (map[string][32]byte, error) {
	const moduleFact = 18 // rebuild_cpp_capture.go:35–39 + rebuild_input_sidecar.go:23–40
	const root = "go.mod"
	content, err := w3K3SpringRootDigest([]byte(w3K3SpringRootContent))
	if err != nil {
		return nil, err
	}
	out := make(map[string][32]byte)
	seen := make(map[string]bool)
	err = w3K3EdgeRead(input, true, func(line []byte) error {
		var record struct {
			Kind int `json:"kind"`
			Path []byte `json:"path"`
			Present bool `json:"present"`
			Digest [32]byte `json:"digest"`
			Module *struct {
				Specs []modules.Spec `json:"specs"`
			} `json:"module"`
		}
		if err := json.Unmarshal(line, &record); err != nil {
			return err
		}
		if record.Kind != moduleFact {
			return nil // the caller verifies the full frozen sidecar against the request
		}
		name := string(record.Path)
		switch name {
		case root, "package.json", "package-lock.json", "yarn.lock", "pnpm-lock.yaml":
		default:
			return fmt.Errorf("unsupported module sidecar path %q", name)
		}
		if seen[name] || record.Present != (name == root) || record.Present != (record.Module != nil) {
			return fmt.Errorf("unsupported or duplicate module fact %q", name)
		}
		seen[name] = true
		if !record.Present {
			if record.Digest != ([32]byte{}) {
				return fmt.Errorf("unexpected digest on absent module fact")
			}
			return nil
		}
		if record.Digest != content {
			return fmt.Errorf("unbound frozen go.mod content")
		}
		for _, spec := range record.Module.Specs {
			if spec.Ecosystem != "go" || spec.Line <= 0 || spec.Alias != "" {
				return fmt.Errorf("unsupported Go module fact")
			}
		}
		nodes, _ := modules.BuildGraphArtifacts(root, record.Module.Specs)
		nodes = append(nodes, &graph.Node{ID: root, Name: root, FilePath: root, Kind: graph.KindFile, Language: "go"})
		for _, node := range nodes {
			raw, err := encodeNode(node)
			if err != nil {
				return err
			}
			out[node.ID] = sha256.Sum256(raw)
		}
		return nil
	})
	if err == nil && len(seen) != 5 {
		err = fmt.Errorf("incomplete pinned root module fact inventory")
	}
	return out, err
}

type w3K3SpringNode struct {
	file w3K3SpringFile
	kind graph.NodeKind
	project string
	keyValue any
	hasKey bool
	readerKeys int
	wire [32]byte
	presentHash [32]byte
}

func w3K3SpringNodeOf(n *graph.Node, raw []byte) w3K3SpringNode {
	h := sha256.New()
	h.Write([]byte{1})
	h.Write(raw)
	value, hasKey := n.Meta["spring_config_keys"]
	return w3K3SpringNode{
		file: w3K3SpringFile{n.ID, n.FilePath, n.Language, w3K3SpringScope{n.RepoPrefix, n.WorkspaceID}},
		kind: n.Kind, project: n.ProjectID, keyValue: value, hasKey: hasKey,
		readerKeys: len(contracts.SpringConfigKeysOf(n)), wire: sha256.Sum256(raw), presentHash: [32]byte(h.Sum(nil)),
	}
}

func (n w3K3SpringNode) relevant() bool {
	return n.kind == graph.KindFile || contracts.SpringReaderKind(n.kind)
}

func (n w3K3SpringNode) sameProjection(other w3K3SpringNode) bool {
	return n.kind == other.kind && n.file == other.file && n.project == other.project &&
		n.hasKey == other.hasKey && reflect.DeepEqual(n.keyValue, other.keyValue)
}

func w3K3SpringFilePath(id, file string) string {
	if file != "" {
		return file
	}
	return id
}

type w3K3SpringScan struct {
	nodes map[string]w3K3SpringNode
	undo map[string]w3K3SpringUndo
	calls map[string]w3K3ProjectionWire
	countN, countE int
}

type w3K3SpringUndo struct {
	live [32]byte
	old *w3K3SpringNode // nil is the native absent marker: no bytes after SHA-256
}

func w3K3SpringReadCut(c w3K3SpringCut, stage Stage, q w3K3SpringQualified) (w3K3SpringScan, error) {
	scan := w3K3SpringScan{nodes: make(map[string]w3K3SpringNode), undo: make(map[string]w3K3SpringUndo), calls: make(map[string]w3K3ProjectionWire)}
	logical := make(map[string][32]byte) // pending N/E identity even at serving
	var charged int64
	charge := func(n int) error {
		charged += int64(n)
		if charged > w3K3EdgeMaxProjection {
			return fmt.Errorf("over-limit Spring cut projection")
		}
		return nil
	}
	var witness Witness
	var wRaw []byte
	if stage != 0 {
		if err := w3K3SpringOne(*c.Witness, &witness); err != nil {
			return scan, err
		}
		if witness.Stage != stage || witness.Profile != FullProfile || witness.Input != q.Input || witness.Recipe != q.Recipe || witness.FrozenInputs != q.Frozen ||
			!w3K3HeldCoverage(witness.Relations) ||
			stage == StageRelations && witness.Contracts != nil || stage != StageRelations && (witness.Contracts == nil || witness.Contracts.OmittedRecords != 0) {
			return scan, fmt.Errorf("foreign supported built witness")
		}
		var err error
		wRaw, err = encodeWitness(witness)
		if err != nil {
			return scan, err
		}
	}
	boundW := false
	hashes := goldWitness{digest: blake3.New()}
	err := w3K3ProjectionPhysical(c.Physical, func(key []byte) bool {
		return key[0] == familyNode || key[0] == familyEdge ||
			stage == 0 && w3K3SpringUndoN(key) || stage != 0 && (key[0] == familyWitness || key[0] == familyOmission)
	}, func(key, raw []byte) error {
		if stage != 0 && (key[0] == familyNode || key[0] == familyEdge) {
			hashes.add(row{key:key, value:raw})
		}
		switch {
		case key[0] == familyWitness:
			if !bytes.Equal(key, publicationWitnessKey) || !bytes.Equal(raw, wRaw) {
				return fmt.Errorf("foreign physical stage witness")
			}
			boundW = true
			return nil
		case key[0] == familyOmission:
			return fmt.Errorf("forbidden serving omission")
		case w3K3SpringUndoN(key):
			if len(raw) < sha256.Size || len(scan.undo) >= w3K3EdgeMaxNodes {
				return fmt.Errorf("invalid N overlay journal")
			}
			primary := key[len(rebuildContractUndoPrefix):]
			id, tail, err := readKeyString(primary[1:])
			if err != nil || id == "" || len(tail) != 0 || !bytes.Equal(primary, pendingNodeKey(id)) {
				return fmt.Errorf("invalid N overlay journal key")
			}
			undo := w3K3SpringUndo{live: [32]byte(raw[:sha256.Size])}
			if saved := raw[sha256.Size:]; len(saved) != 0 {
				if saved[0] != 1 {
					return fmt.Errorf("invalid old N presence byte")
				}
				old, err := decodeNode(saved[1:])
				if err != nil || old.ID != id {
					return fmt.Errorf("unbound old N value")
				}
				n := w3K3SpringNodeOf(old, saved[1:])
				undo.old = &n
			}
			scan.undo[id] = undo
			return charge(256 + len(id) + len(raw))
		case key[0] == familyNode:
			n, err := decodeNode(raw)
			if err != nil || n.ID == "" || !bytes.Equal(key, pendingNodeKey(n.ID)) || scan.countN >= w3K3EdgeMaxNodes {
				return fmt.Errorf("invalid or over-limit physical N identity")
			}
			if stage != 0 && n.Kind == graph.KindConfigKey {
				return fmt.Errorf("forbidden serving role config_key at %s", stage)
			}
			body, err := json.Marshal(n)
			if err != nil || bytes.Contains(body, []byte("\uFFFD")) {
				return fmt.Errorf("inexact physical N body")
			}
			logical[string(key)] = sha256.Sum256(body)
			if stage == 0 {
				scan.nodes[n.ID] = w3K3SpringNodeOf(n, raw)
			}
			scan.countN++
			return charge(256 + len(key) + len(raw))
		default:
			if len(key) < 2 || key[1] < edgeOut || key[1] > edgeKind || stage == 0 && key[1] > edgeIn {
				return fmt.Errorf("foreign physical E family")
			}
			if key[1] != edgeOut {
				return nil // W above binds all serving E rows; C3 compares E1
			}
			e, err := decodeEdge(raw)
			if err != nil || e.From == "" || e.To == "" || e.Kind == "" || scan.countE >= w3K3EdgeMaxEdges {
				return fmt.Errorf("invalid or over-limit physical E identity")
			}
			pending := pendingEdgeKey(e)
			want := pending
			if stage != 0 {
				want = outEdgeKey(e, edgeIdentity(e))
				via, _ := e.Meta["via"].(string)
				if e.Kind == graph.EdgeReadsConfig || e.Kind == graph.EdgeCalls && via == "spring.Bean" {
					return fmt.Errorf("forbidden serving role %s at %s", e.Kind, stage)
				}
			}
			k := string(pending)
			if _, duplicate := logical[k]; duplicate || !bytes.Equal(want, key) {
				return fmt.Errorf("duplicate or foreign physical E identity")
			}
			body, err := w3K3ProjectionEdgeBody(e)
			if err != nil || bytes.Contains(body, []byte("\uFFFD")) {
				return fmt.Errorf("inexact physical E body")
			}
			logical[k] = sha256.Sum256(body)
			if stage != 0 && e.Kind == graph.EdgeCalls {
				scan.calls[k] = w3K3ProjectionWireOf(raw, body)
			}
			scan.countE++
			return charge(160 + len(key) + len(pending))
		}
	})
	if err != nil {
		return scan, err
	}
	if stage != 0 {
		hashes.flush()
		want := slices.DeleteFunc(slices.Clone(witness.Families), func(f FamilyWitness) bool { return f.Family != familyNode && f.Family != familyEdge })
		if !boundW || !slices.Equal(want, hashes.families) {
			return scan, fmt.Errorf("named witness and complete N/E physical inventory differ")
		}
	}
	err = w3K3EdgeRead(c.Logical, false, func(line []byte) error {
		parts, err := w3K3EdgeArray(line, 3)
		if err != nil {
			return err
		}
		var key []byte
		switch string(parts[0]) {
		case `"N"`:
			id, err := w3K3ProjectionLeaf[string](parts[1])
			if err != nil || id == "" {
				return fmt.Errorf("invalid logical N key")
			}
			key = pendingNodeKey(id)
		case `"E"`:
			var e w3K3EdgeLogical
			if err := json.Unmarshal(parts[2], &e); err != nil {
				return err
			}
			encoded, err := json.Marshal(w3K3EdgeLogicalKey(&e.Edge))
			if err != nil || !bytes.Equal(encoded, parts[1]) {
				return fmt.Errorf("invalid logical E key")
			}
			key = pendingEdgeKey(&e.Edge)
		default:
			return fmt.Errorf("foreign logical row family")
		}
		val, found := logical[string(key)]
		if !found || val != sha256.Sum256(parts[2]) {
			return fmt.Errorf("missing, duplicate or different logical/physical primary")
		}
		delete(logical, string(key))
		return nil
	})
	if err == nil && len(logical) != 0 {
		err = fmt.Errorf("unmatched physical primaries in logical cut")
	}
	return scan, err
}

func w3K3SpringUndoN(key []byte) bool {
	return bytes.HasPrefix(key, rebuildContractUndoPrefix) && len(key) > len(rebuildContractUndoPrefix) && key[len(rebuildContractUndoPrefix)] == familyNode
}

func w3K3SpringEarly(input w3K3EdgeInput) (map[string]string, error) {
	var first, pre map[string]string
	err := w3K3EdgeRead(input, false, func(line []byte) error {
		var record struct {
			Cut string `json:"cut"`
			IDs map[string]string `json:"ids"`
		}
		if _, err := w3K3ProjectionLeaf[map[string]json.RawMessage](line); err != nil {
			return err
		}
		if err := json.Unmarshal(line, &record); err != nil || record.IDs == nil {
			return fmt.Errorf("unbuilt early contract ID set")
		}
		switch record.Cut {
		case "before-clones":
			if first != nil || pre != nil {
				return fmt.Errorf("duplicate or unordered early contract ID cut")
			}
			first = record.IDs
		case "pre-framework-1":
			if first == nil || pre != nil || !maps.Equal(record.IDs, first) {
				return fmt.Errorf("pre-framework overlay IDs differ")
			}
			pre = record.IDs
		default:
			return fmt.Errorf("unexpected early contract ID cut %q", record.Cut)
		}
		return nil
	})
	if err == nil && pre == nil {
		err = fmt.Errorf("missing pre-framework overlay IDs")
	}
	return pre, err
}

func w3K3SpringProducer(s w3K3SpringSpec, q w3K3SpringQualified, files map[string]w3K3SpringFile, result *w3K3SpringResult) error {
	artifacts, err := w3K3SpringManifestNodes(s.Frozen)
	if err != nil {
		return err
	}
	result.Artifacts = len(artifacts)
	early, err := w3K3SpringEarly(s.EarlyIDs)
	if err != nil {
		return err
	}
	main, err := w3K3SpringReadCut(s.AfterMain, 0, q)
	if err != nil {
		return err
	}
	pre, err := w3K3SpringReadCut(s.PreFramework, 0, q)
	if err != nil {
		return err
	}
	if len(main.undo) != 0 || len(pre.undo) != len(early) {
		return fmt.Errorf("missing or unexpected N overlay journal inventory")
	}
	result.CheckedNodes = [2]int{main.countN, pre.countN}
	result.CheckedEdges = [2]int{main.countE, pre.countE}
	result.CheckedUndo = len(pre.undo)
	for id, path := range early {
		u, found := pre.undo[id]
		live, present := pre.nodes[id]
		if !found || !present || live.presentHash != u.live || id == "" || graph.IsProxyID(id) {
			return fmt.Errorf("unbound live N overlay journal %q", id)
		}
		want, err := encodeNode(&graph.Node{ID:id, Name:id, Kind:graph.KindContract, FilePath:path, Language:"contract"})
		if err != nil || sha256.Sum256(want) != live.wire {
			return fmt.Errorf("unproved temporary N overlay %q", id)
		}
		prior, existed := main.nodes[id]
		if _, artifact := artifacts[id]; !artifact && (existed != (u.old != nil) || existed && u.old.wire != prior.wire) {
			return fmt.Errorf("old N overlay value differs from checked producer history %q", id)
		}
		if u.old == nil {
			delete(pre.nodes, id)
		} else {
			pre.nodes[id] = *u.old
		}
	}

	for id, expected := range files {
		n, found := main.nodes[id]
		if !found || n.kind != graph.KindFile || n.file != expected {
			return fmt.Errorf("admitted or skipped File missing/different at after-main %q", id)
		}
	}
	for id, n := range main.nodes {
		if n.kind == graph.KindFile {
			if _, found := files[id]; !found {
				return fmt.Errorf("unqualified after-main File %q", id)
			}
		}
		after, found := pre.nodes[id]
		if _, artifact := artifacts[id]; artifact {
			if n.relevant() && n.kind != graph.KindFile {
				return fmt.Errorf("artifact hides producer node %q", id)
			}
			continue
		}
		if (n.relevant() || found && after.relevant()) && (!found || !n.sameProjection(after)) {
			return fmt.Errorf("unexplained producer node transition %q", id)
		}
	}
	for id, n := range pre.nodes {
		if fact, artifact := artifacts[id]; artifact {
			if (n.kind != graph.KindFile && n.kind != graph.KindModule) || n.wire != fact {
				return fmt.Errorf("unbound manifest artifact primary %q", id)
			}
		} else if _, existed := main.nodes[id]; !existed && n.relevant() {
			return fmt.Errorf("unsupported producer node addition %q", id)
		}
	}
	for id := range artifacts {
		if _, ok := pre.nodes[id]; !ok {
			return fmt.Errorf("missing manifest artifact primary %q", id)
		}
	}
	var before w3K3SpringResult
	if err := w3K3SpringPredicates(main.nodes, q.Scope, &before); err != nil {
		return err
	}
	return w3K3SpringPredicates(pre.nodes, q.Scope, result)
}

func w3K3SpringPredicates(nodes map[string]w3K3SpringNode, scope w3K3SpringScope, result *w3K3SpringResult) error {
	languages, extensions := contracts.SpringConfigFileProjection()
	matches := func(n w3K3SpringNode) bool {
		return n.file.Repo == scope.Repo && (scope.Workspace == "" || n.file.Workspace == scope.Workspace)
	}
	for id, n := range nodes {
		if n.file.Repo == scope.Repo && n.kind == graph.KindMethod && n.file.Language == "java" {
			return fmt.Errorf("scoped Java Method %q", id)
		}
		if n.kind != graph.KindFile || !matches(n) {
			continue
		}
		path := w3K3SpringFilePath(id, n.file.FilePath)
		if !graph.ProjectionMatches(path, n.file.Language, languages, extensions) {
			continue
		}
		result.Projected++
		if _, profile := contracts.SpringConfigProfile(path); profile {
			return fmt.Errorf("qualifying Spring application profile %q", id)
		}
	}
	if result.Projected != 0 {
		for id, n := range nodes {
			if matches(n) && contracts.SpringReaderKind(n.kind) && n.readerKeys != 0 {
				return fmt.Errorf("scoped Spring config reader %q", id)
			}
		}
	}
	return nil
}

func w3K3SpringCheck(s w3K3SpringSpec) (w3K3SpringResult, error) {
	var result w3K3SpringResult
	if err := s.paths(); err != nil {
		return result, err
	}
	q, files, err := w3K3SpringQualification(s)
	if err != nil {
		return result, err
	}
	result.Origins = len(q.Origins)
	if err := w3K3SpringProducer(s, q, files, &result); err != nil {
		return w3K3SpringResult{}, fmt.Errorf("producer: %w", err)
	}
	result.Ordinary, err = w3K3SpringBatch(s.Batch)
	if err != nil {
		return w3K3SpringResult{}, err
	}
	var base map[string]w3K3ProjectionWire
	for i, cut := range []w3K3SpringCut{s.Relations, s.Contracts, s.Publication} {
		stage := [...]Stage{StageRelations, StageContracts, StageSearch}[i]
		seen, err := w3K3SpringReadCut(cut, stage, q)
		if err != nil {
			return w3K3SpringResult{}, fmt.Errorf("%s: %w", stage, err)
		}
		if i == 0 {
			base = seen.calls
		} else if !maps.Equal(base, seen.calls) {
			return w3K3SpringResult{}, fmt.Errorf("ordinary Call typed stage delta at %s", stage)
		}
	}
	result.Calls = len(base)
	result.Roles = map[string]int{"config_key": 0, "reads_config": 0, "spring.Bean": 0}
	result.Status, result.FixtureOnly = "spring-absence-codec-only", true
	return result, nil
}

var w3K3SpringSpecPath = flag.String("w3-k3-spring-spec", "", "absolute JSON descriptor for an independently qualified same-arm C3 cohort")

func TestW3K3SpringCodecReceipt(t *testing.T) {
	if *w3K3SpringSpecPath == "" {
		t.Skip("offline C3 descriptor not supplied")
	}
	if !filepath.IsAbs(*w3K3SpringSpecPath) {
		t.Fatal("Spring descriptor must be absolute")
	}
	raw, err := os.ReadFile(*w3K3SpringSpecPath)
	if err != nil || len(raw) > 64<<10 {
		t.Fatalf("missing or over-limit Spring descriptor: %v", err)
	}
	var spec w3K3SpringSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	if err := w3K3GeneratedDescriptor(*w3K3SpringSpecPath, spec.GeneratedDir, "spring-spec.json"); err != nil { t.Fatal(err) }
	result, err := w3K3SpringCheck(spec)
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(struct {
		Input w3K3SpringSpec `json:"input"`
		Result w3K3SpringResult `json:"result"`
	}{spec, result})
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("W3_K3_SPRING_ABSENCE %s\n", out)
}
