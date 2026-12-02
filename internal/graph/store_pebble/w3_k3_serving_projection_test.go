// Disposable R51 diagnostic. Do not copy to the Product branch.
package store_pebble

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/fixtures"
	"github.com/zzet/gortex/internal/graph"
)

// Inputs are descriptors from the already qualified, immutable arm seal.
// BatchAbsent certifies absence in the complete producer seal, not a missing
// local copy. An assertion in this descriptor does not qualify a producer.
type w3K3ProjectionSpec struct {
	GeneratedDir string `json:"generated_dir,omitempty"`
	Arm string `json:"arm"`
	Cut string `json:"cut"`
	Spill int `json:"spill_threshold"`
	Logical w3K3EdgeInput `json:"logical"`
	Physical w3K3EdgeInput `json:"physical"`
	Private w3K3EdgeInput `json:"post_restore_physical"`
	Witness w3K3EdgeInput `json:"witness"`
	Owners *w3K3EdgeInput `json:"qualified_edge_owners"`
	Batch *w3K3EdgeInput `json:"contract_batches"`
	BatchAbsent bool `json:"qualified_absence_of_contract_batches"`
}

func (s w3K3ProjectionSpec) stage() (Stage, error) {
	var stage Stage
	switch s.Cut {
	case "published-relations":
		stage = StageRelations
	case "publication":
		stage = StageSearch
	}
	if stage == 0 || !((s.Arm == "PRODUCT" && s.Spill == 1<<20) || (s.Arm == "PRODUCT-1" && s.Spill == 1)) {
		return 0, fmt.Errorf("foreign arm, spill, or cut")
	}
	dir := filepath.Dir(s.Logical.Path)
	if filepath.Base(dir) != s.Arm {
		return 0, fmt.Errorf("foreign arm directory")
	}
	generated, err := w3K3GeneratedArmDir(dir, s.Arm, s.GeneratedDir)
	if err != nil { return 0, err }
	same := func(file w3K3EdgeInput, name string) bool { return file.Path == filepath.Join(dir, name) }
	if !same(s.Logical, s.Cut+".ndjson") || !same(s.Physical, s.Cut+"-physical.ndjson.gz") ||
		!same(s.Witness, s.Cut+"-witness.ndjson") || !same(s.Private, "post-restore-physical.ndjson.gz") ||
		(s.Owners != nil && s.Owners.Path != filepath.Join(generated, s.Cut+"-qualified-edge-owners.ndjson")) {
		return 0, fmt.Errorf("foreign input path for arm/cut")
	}
	if stage == StageSearch {
		if (s.Batch != nil) == s.BatchAbsent || (s.Batch != nil && !same(*s.Batch, "contract-batches.ndjson")) {
			return 0, fmt.Errorf("missing or foreign qualified terminal prewrite ledger")
		}
	} else if s.Batch != nil || s.BatchAbsent {
		return 0, fmt.Errorf("terminal prewrite ledger not valid at Relations")
	}
	return stage, nil
}

// Supported D26 restores declarations but keeps the exact independently
// selected nonlinked extractor census. No isolation dependencies are allowed.
func w3K3HeldCoverage(coverage *RelationCoverage) bool {
	return coverage != nil && coverage.IsolationChecked &&
		slices.Equal(coverage.DeferredLanguages, []string{"gitignore", "json", "yaml"}) &&
		len(coverage.IsolationDependencies) == 0
}

func w3K3ProjectionWitness(s w3K3ProjectionSpec, stage Stage) (Witness, []byte, error) {
	var w Witness
	rows := 0
	err := w3K3EdgeRead(s.Witness, false, func(line []byte) error {
		rows++
		if rows != 1 {
			return fmt.Errorf("duplicate stage witness")
		}
		return json.Unmarshal(line, &w)
	})
	if err != nil {
		return w, nil, err
	}
	if rows != 1 || w.Stage != stage || w.Profile != FullProfile || !w3K3HeldCoverage(w.Relations) ||
		(stage == StageRelations && w.Contracts != nil) || (stage == StageSearch && (w.Contracts == nil || w.Contracts.OmittedRecords != 0)) {
		return w, nil, fmt.Errorf("missing or foreign supported built stage witness")
	}
	raw, err := encodeWitness(w)
	return w, raw, err
}

// Reuse the exact transport/seal reader. Only decode values for named
// families so a private nil-valued sidecar is not a serving candidate.
func w3K3ProjectionPhysical(input w3K3EdgeInput, keep func([]byte) bool, visit func([]byte, []byte) error) error {
	var prior []byte
	return w3K3EdgeRead(input, true, func(line []byte) error {
		parts, err := w3K3EdgeArray(line, 2)
		if err != nil {
			return err
		}
		s, err := w3K3EdgeString(parts[0])
		if err != nil {
			return err
		}
		key, err := hex.DecodeString(s)
		if err != nil || len(key) == 0 || hex.EncodeToString(key) != s || bytes.Compare(key, prior) <= 0 {
			return fmt.Errorf("malformed, duplicate or unordered physical key")
		}
		prior = key
		if !keep(key) {
			return nil
		}
		s, err = w3K3EdgeString(parts[1])
		if err != nil {
			return err
		}
		value, err := base64.StdEncoding.Strict().DecodeString(s)
		if err != nil || base64.StdEncoding.EncodeToString(value) != s {
			return fmt.Errorf("noncanonical physical value transport")
		}
		return visit(key, value)
	})
}

// SHA-256/length refer to the exact independent raw value, not decoded
// physical primaries. Body binds the separate logical stream (JSON only).
type w3K3ProjectionWire struct {
	sha, body [32]byte
	size int
}

func w3K3ProjectionEdgeBody(e *graph.Edge) ([]byte, error) {
	return json.Marshal(struct {
		*graph.Edge
		ConfidenceBits uint64 `json:"confidence_bits"`
		Meta map[string]any `json:"meta"`
	}{e, math.Float64bits(e.Confidence), e.Meta})
}

func w3K3ProjectionWireOf(raw, body []byte) w3K3ProjectionWire {
	return w3K3ProjectionWire{sha256.Sum256(raw), sha256.Sum256(body), len(raw)}
}

func (w w3K3ProjectionWire) matches(raw []byte) bool {
	return len(raw) == w.size && sha256.Sum256(raw) == w.sha
}

type w3K3ProjectionNode struct {
	n graph.Node // Meta is not retained
	wire w3K3ProjectionWire
	folded string
	seed, recording, content bool
}

type w3K3ProjectionEdge struct {
	e graph.Edge // Meta is not retained
	wire w3K3ProjectionWire
	owner sourceOwner
}

type w3K3Projection struct {
	nodes map[string]w3K3ProjectionNode
	pending map[string]w3K3ProjectionEdge
	shapes map[string]w3K3ProjectionWire
	charged int64
}

func (p *w3K3Projection) charge(n int) error {
	p.charged += int64(n)
	if p.charged > w3K3EdgeMaxProjection {
		return fmt.Errorf("serving projection exceeds receipt resource bound")
	}
	return nil
}

func (p *w3K3Projection) addNode(n graph.Node, raw []byte) error {
	if n.ID == "" || !graph.ValidNodeKind(n.Kind) || n.Kind == graph.KindBuiltin || graph.IsBuiltinStub(n.ID) || graph.IsProxyID(n.ID) || graph.IsProxyNode(&n) {
		return fmt.Errorf("invalid expected node identity")
	}
	body, err := json.Marshal(&n)
	if err != nil {
		return err
	}
	seed := rebuildDependencySeed(&n)
	// Keep the fixture marker only for owner attribution before dropping Meta.
	// The owner notes below are built from this independently decoded raw N.
	recording := n.ID == n.FilePath && n.Language == "go" &&
		(n.Kind == graph.KindFile || (n.Kind == graph.KindFixture && fixtures.IsFixturePath(n.FilePath) && n.Meta["fixture"] == true))
	content := graph.IsContentNode(&n)
	folded := strings.ToLower(n.Name)
	if err := p.charge(384 + 2*len(body) + len(folded)); err != nil {
		return err
	}
	// These booleans are stored explicitly; do not retain unbounded typed Meta.
	p.nodes[n.ID] = w3K3ProjectionNode{
		n: graph.Node{ID: n.ID, Kind: n.Kind, Name: n.Name, QualName: n.QualName, FilePath: n.FilePath, Language: n.Language, RepoPrefix: n.RepoPrefix},
		wire: w3K3ProjectionWireOf(raw, body), folded: folded, seed: seed, recording: recording, content: content,
	}
	return nil
}

func (p *w3K3Projection) addEdge(e graph.Edge, raw []byte) error {
	if e.From == "" || e.To == "" || e.Kind == "" || graph.IsProxyID(e.From) || graph.IsProxyID(e.To) || math.IsNaN(e.Confidence) || math.IsInf(e.Confidence, 0) {
		return fmt.Errorf("invalid expected edge identity")
	}
	body, err := w3K3ProjectionEdgeBody(&e)
	if err != nil {
		return err
	}
	key := string(pendingEdgeKey(&e))
	if err := p.charge(384 + len(key) + 2*len(body)); err != nil {
		return err
	}
	p.pending[key] = w3K3ProjectionEdge{
		e: graph.Edge{From: e.From, To: e.To, Kind: e.Kind, FilePath: e.FilePath, Line: e.Line, Origin: e.Origin},
		wire: w3K3ProjectionWireOf(raw, body),
	}
	return nil
}

func (p *w3K3Projection) readPrivate(input w3K3EdgeInput) error {
	return w3K3ProjectionPhysical(input, func(key []byte) bool {
		return key[0] == familyNode || bytes.HasPrefix(key, []byte{familyEdge, edgeOut})
	}, func(key, raw []byte) error {
		if key[0] == familyNode {
			n, err := decodeNode(raw)
			if err != nil || !bytes.Equal(key, pendingNodeKey(n.ID)) || len(p.nodes) >= w3K3EdgeMaxNodes {
				return fmt.Errorf("invalid private N identity or limit reached: %v", err)
			}
			return p.addNode(*n, raw)
		}
		e, err := decodeEdge(raw)
		if err != nil || !bytes.Equal(key, pendingEdgeKey(e)) || len(p.pending) >= w3K3EdgeMaxEdges {
			return fmt.Errorf("invalid private E1 identity or limit reached: %v", err)
		}
		return p.addEdge(*e, raw)
	})
}

// Decode the existing producer type tree. This does not decode Pebble or
// infer a Go type from JSON. Opaque leaves have no byte proof and STOP.
func w3K3ProjectionLeaf[T any](raw json.RawMessage) (T, error) {
	var value T
	err := json.Unmarshal(raw, &value)
	if err == nil {
		encoded, marshalErr := json.Marshal(value)
		if marshalErr != nil || !bytes.Equal(encoded, raw) || bytes.Contains(encoded, []byte("\uFFFD")) {
			err = fmt.Errorf("inexact typed prewrite JSON")
		}
	}
	return value, err
}

func w3K3ProjectionMeta(raw json.RawMessage, depth int) (any, error) {
	if depth > 64 {
		return nil, fmt.Errorf("over-limit metadata type tree")
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil || len(parts) < 2 || len(parts) > 3 {
		return nil, fmt.Errorf("missing terminal metadata tags")
	}
	tag, err := w3K3EdgeString(parts[0])
	if err != nil {
		return nil, err
	}
	v := parts[1]
	if tag == "map[string]interface {}" || tag == "[]interface {}" || tag == "[]map[string]interface {}" {
		if len(parts) != 3 || !(bytes.Equal(v, []byte("true")) || bytes.Equal(v, []byte("false"))) {
			return nil, fmt.Errorf("missing terminal metadata nil tag")
		}
		isNil := bytes.Equal(v, []byte("true"))
		switch tag {
		case "map[string]interface {}":
			children, err := w3K3ProjectionLeaf[map[string]json.RawMessage](parts[2])
			if err != nil || children == nil || (isNil && len(children) != 0) {
				return nil, fmt.Errorf("malformed tagged metadata map")
			}
			if isNil {
				return map[string]any(nil), nil
			}
			values := make(map[string]any, len(children))
			for key, child := range children {
				if strings.ContainsRune(key, '\uFFFD') {
					return nil, fmt.Errorf("inexact tagged metadata key")
				}
				value, err := w3K3ProjectionMeta(child, depth+1)
				if err != nil {
					return nil, err
				}
				values[key] = value
			}
			return values, nil
		case "[]interface {}":
			return w3K3ProjectionMetaList[any](parts[2], isNil, depth)
		case "[]map[string]interface {}":
			return w3K3ProjectionMetaList[map[string]any](parts[2], isNil, depth)
		}
	}
	if len(parts) != 2 {
		return nil, fmt.Errorf("malformed terminal metadata leaf")
	}
	switch tag {
	case "<nil>":
		if bytes.Equal(v, []byte("null")) {
			return nil, nil
		}
	case "string":
		return w3K3ProjectionLeaf[string](v)
	case "bool":
		return w3K3ProjectionLeaf[bool](v)
	case "int":
		return w3K3ProjectionLeaf[int](v)
	case "int64":
		return w3K3ProjectionLeaf[int64](v)
	case "uint64":
		return w3K3ProjectionLeaf[uint64](v)
	case "float64":
		return w3K3ProjectionLeaf[float64](v)
	case "[]string":
		return w3K3ProjectionLeaf[[]string](v)
	case "[]int":
		return w3K3ProjectionLeaf[[]int](v)
	case "[]int64":
		return w3K3ProjectionLeaf[[]int64](v)
	case "[]uint64":
		return w3K3ProjectionLeaf[[]uint64](v)
	case "[]float64":
		return w3K3ProjectionLeaf[[]float64](v)
	case "[]bool":
		return w3K3ProjectionLeaf[[]bool](v)
	case "map[string]int":
		return w3K3ProjectionLeaf[map[string]int](v)
	case "map[string]string":
		return w3K3ProjectionLeaf[map[string]string](v)
	case "[]map[string]string":
		return w3K3ProjectionLeaf[[]map[string]string](v)
	}
	return nil, fmt.Errorf("unsupported or inexact terminal metadata tag %q", tag)
}

func w3K3ProjectionMetaList[T any](raw json.RawMessage, isNil bool, depth int) ([]T, error) {
	var children []json.RawMessage
	if err := json.Unmarshal(raw, &children); err != nil || children == nil || (isNil && len(children) != 0) {
		return nil, fmt.Errorf("malformed tagged metadata list")
	}
	if isNil {
		return nil, nil
	}
	values := make([]T, 0, len(children))
	for _, child := range children {
		value, err := w3K3ProjectionMeta(child, depth+1)
		if err != nil {
			return nil, err
		}
		if value == nil && reflect.TypeFor[T]() == reflect.TypeFor[any]() {
			var zero T
			values = append(values, zero)
			continue
		}
		v, ok := value.(T)
		if !ok {
			return nil, fmt.Errorf("foreign typed metadata list child")
		}
		values = append(values, v)
	}
	return values, nil
}

func (p *w3K3Projection) readBatch(input w3K3EdgeInput) error {
	claimed := make(map[string]struct{})
	claim := func(key string) error {
		if _, exists := claimed[key]; exists {
			return fmt.Errorf("duplicate qualified terminal batch row")
		}
		claimed[key] = struct{}{}
		return p.charge(80+len(key))
	}
	return w3K3EdgeRead(input, false, func(line []byte) error {
		parts, err := w3K3EdgeArray(line, 3)
		if err != nil {
			return err
		}
		tag, err := w3K3EdgeString(parts[0])
		if err != nil {
			return err
		}
		if tag == "shape" {
			id, err := w3K3EdgeString(parts[1])
			if err != nil {
				return err
			}
			n, ok := p.nodes[id]
			if !ok || (n.n.Kind != graph.KindType && n.n.Kind != graph.KindInterface) {
				return fmt.Errorf("missing or foreign split shape owner")
			}
			if err := claim(string(contractShapeKey(id))); err != nil {
				return err
			}
			shape, err := w3K3ProjectionLeaf[*contracts.Shape](parts[2])
			if err != nil {
				return err
			}
			// All pinned selected shape extractors leave Notes nil; do not
			// accept an out-of-scope producer for which omitempty is lossy.
			if shape == nil || shape.Notes != nil {
				return fmt.Errorf("unqualified split shape Notes representation")
			}
			raw, err := encodeContractShape(shape)
			if err != nil {
				return err
			}
			p.shapes[id] = w3K3ProjectionWireOf(raw, parts[2])
			return p.charge(112+len(id))
		}
		if tag != "N" && tag != "E" {
			return fmt.Errorf("foreign supported prewrite batch family %q", tag)
		}
		fields, err := w3K3ProjectionLeaf[map[string]json.RawMessage](parts[2])
		entity := fields["node"]
		if tag == "E" {
			entity = fields["edge"]
		}
		if err != nil || len(fields) != 2 || entity == nil || fields["meta_types"] == nil {
			return fmt.Errorf("malformed supported prewrite batch row")
		}
		value, err := w3K3ProjectionMeta(fields["meta_types"], 0)
		if err != nil {
			return err
		}
		meta, ok := value.(map[string]any)
		if !ok {
			return fmt.Errorf("missing prewrite metadata map")
		}
		if tag == "N" {
			id, err := w3K3EdgeString(parts[1])
			var n graph.Node
			if err != nil || json.Unmarshal(entity, &n) != nil || n.ID == "" || id != n.ID ||
				(n.Kind != graph.KindContract && n.Kind != graph.KindConfigKey) || (n.Kind == graph.KindContract && n.Language != "contract") ||
				graph.IsUnresolvedTarget(id) || strings.HasPrefix(id, rebuildExternalImportPrefix) || !n.FetchedAt.IsZero() {
				return fmt.Errorf("invalid or inexact terminal N prewrite row")
			}
			n.Meta = meta
			if _, hasShape := meta["shape"]; hasShape {
				return fmt.Errorf("terminal N prewrite has inline shape")
			}
			body, err := json.Marshal(&n)
			if err != nil || !bytes.Equal(entity, body) || bytes.Contains(body, []byte("\uFFFD")) {
				return fmt.Errorf("typed terminal N body disagrees with prewrite JSON")
			}
			if err := claim(string(pendingNodeKey(id))); err != nil {
				return err
			}
			prior, exists := p.nodes[id]
			if exists && !(prior.seed && n.Kind == graph.KindContract && n.Meta["type"] == string(contracts.ContractDependency)) {
				return fmt.Errorf("terminal N cannot overwrite this incumbent")
			}
			if !exists && len(p.nodes) >= w3K3EdgeMaxNodes {
				return fmt.Errorf("over-limit expected terminal nodes")
			}
			raw, err := encodeNodeRecord(&n, appendContractRowMetadata)
			if err != nil {
				return err
			}
			return p.addNode(n, raw)
		}
		var e w3K3EdgeLogical
		if err := json.Unmarshal(entity, &e); err != nil {
			return err
		}
		e.Confidence, e.Meta = math.Float64frombits(e.ConfidenceBits), meta
		key, err := json.Marshal(w3K3EdgeLogicalKey(&e.Edge))
		if err != nil || !bytes.Equal(key, parts[1]) || e.From == "" || e.To == "" || graph.StructuralEdgeTargetInvalid(e.Kind, e.To) {
			return fmt.Errorf("invalid terminal E prewrite identity")
		}
		switch e.Kind {
		case graph.EdgeProvides, graph.EdgeConsumes, graph.EdgeHandlesRoute, graph.EdgeReadsConfig:
		case graph.EdgeCalls:
			if e.Meta["via"] != "spring.Bean" {
				return fmt.Errorf("unproved terminal call kind")
			}
		default:
			return fmt.Errorf("foreign terminal edge kind")
		}
		body, err := w3K3ProjectionEdgeBody(&e.Edge)
		if err != nil || !bytes.Equal(entity, body) || bytes.Contains(body, []byte("\uFFFD")) {
			return fmt.Errorf("typed terminal E body disagrees with prewrite JSON")
		}
		pending := string(pendingEdgeKey(&e.Edge))
		if err := claim(pending); err != nil {
			return err
		}
		if _, exists := p.pending[pending]; exists {
			return nil // INSERT OR IGNORE, even if origin differs.
		}
		if len(p.pending) >= w3K3EdgeMaxEdges {
			return fmt.Errorf("over-limit expected terminal edges")
		}
		raw, err := encodeEdgeRecord(&e.Edge, appendContractRowMetadata)
		if err != nil {
			return err
		}
		return p.addEdge(e.Edge, raw)
	})
}

func (n w3K3ProjectionNode) indexMatches(key []byte) bool {
	id, repo, lang := n.n.ID, n.n.RepoPrefix, n.n.Language
	var fields []string
	prefix := key[:1]
	switch key[0] {
	case familyFile:
		fields = []string{repo, n.n.FilePath, id}
	case familyRepo:
		fields = []string{repo, id}
	case familyNodeKind:
		fields = []string{string(n.n.Kind), id}
	case familyName:
		if len(key) < 2 {
			return false
		}
		prefix = key[:2]
		switch key[1] {
		case nameExact:
			fields = []string{n.n.Name, id}
		case nameQualified:
			if n.n.QualName == "" {
				return false
			}
			fields = []string{n.n.QualName, id}
		case nameLanguage:
			fields = []string{lang, id}
		case nameRepoLanguage:
			fields = []string{repo, lang, id}
		case nameNonContent:
			if n.content {
				return false
			}
			fields = []string{repo, id}
		case nameGram:
			gram, _, err := readKeyString(key[2:])
			if err != nil || len(gram) < 1 || len(gram) > 3 || !strings.Contains(n.folded, gram) {
				return false
			}
			fields = []string{gram, id}
		default:
			return false
		}
	default:
		return false
	}
	return bytes.Equal(key, keyStrings(bytes.Clone(prefix), fields...))
}

func w3K3ProjectionOwners(p *w3K3Projection, input *w3K3EdgeInput) (map[[16]byte]w3K3ProjectionEdge, int, error) {
	facts := make(map[[32]byte]w3K3EdgeOwnerFact)
	if input != nil {
		err := w3K3EdgeRead(*input, false, func(line []byte) error {
			parts, err := w3K3EdgeArray(line, 4)
			if err != nil {
				return err
			}
			tag, _ := w3K3EdgeString(parts[0])
			digest, _ := w3K3EdgeString(parts[1])
			kind, _ := w3K3EdgeString(parts[2])
			file, _ := w3K3EdgeString(parts[3])
			if tag != "owner" || !w3K3EdgeDigest(digest) || (kind != "go-node-free" && kind != "go-builtin") || file == "" {
				return fmt.Errorf("invalid qualified owner fact")
			}
			decoded, _ := hex.DecodeString(digest)
			id := [32]byte(decoded)
			if _, found := facts[id]; found || len(facts) >= w3K3EdgeMaxEdges {
				return fmt.Errorf("duplicate or over-limit qualified owner fact")
			}
			facts[id] = w3K3EdgeOwnerFact{Kind: kind, FileID: file}
			return p.charge(128+len(file))
		})
		if err != nil {
			return nil, 0, err
		}
	}
	count := len(facts)
	nodes := make(map[string]w3K3EdgeNode, len(p.nodes))
	for id, n := range p.nodes {
		nodes[id] = w3K3EdgeNode{Repo: n.n.RepoPrefix, RecordingGoFile: n.recording}
	}
	edges := make(map[[16]byte]w3K3ProjectionEdge, len(p.pending))
	for _, entry := range p.pending {
		owner, err := w3K3EdgeOwner(&entry.e, entry.wire.body, nodes, facts)
		if err != nil {
			return nil, 0, err
		}
		entry.owner = owner
		id := edgeIdentity(&entry.e)
		if _, exists := edges[id]; exists {
			return nil, 0, fmt.Errorf("duplicate or colliding native edge identity")
		}
		edges[id] = entry
	}
	if len(facts) != 0 {
		return nil, 0, fmt.Errorf("extra qualified owner facts")
	}
	return edges, count, p.charge(96*len(nodes)+512*len(edges))
}

func (p *w3K3Projection) bindLogical(input w3K3EdgeInput) error {
	seen := make(map[string]struct{})
	err := w3K3EdgeRead(input, false, func(line []byte) error {
		parts, err := w3K3EdgeArray(line, 3)
		if err != nil {
			return err
		}
		tag, err := w3K3EdgeString(parts[0])
		if err != nil {
			return err
		}
		var key string
		var wire w3K3ProjectionWire
		switch tag {
		case "N":
			id, err := w3K3EdgeString(parts[1])
			n, exists := p.nodes[id]
			if err != nil || !exists {
				return fmt.Errorf("foreign logical N identity")
			}
			key, wire = string(pendingNodeKey(id)), n.wire
		case "E":
			var e w3K3EdgeLogical
			if err := json.Unmarshal(parts[2], &e); err != nil {
				return err
			}
			key = string(pendingEdgeKey(&e.Edge))
			native, exists := p.pending[key]
			fields, err := json.Marshal(w3K3EdgeLogicalKey(&e.Edge))
			if !exists || err != nil || !bytes.Equal(fields, parts[1]) {
				return fmt.Errorf("foreign logical E identity")
			}
			wire = native.wire
		default:
			return fmt.Errorf("foreign logical family %q", tag)
		}
		if _, duplicate := seen[key]; duplicate || sha256.Sum256(parts[2]) != wire.body {
			return fmt.Errorf("duplicate or changed logical %s body against independent bytes", tag)
		}
		seen[key] = struct{}{}
		return p.charge(64+len(key))
	})
	if err != nil {
		return err
	}
	if len(seen) != len(p.nodes)+len(p.pending) {
		return fmt.Errorf("missing logical N/E rows")
	}
	return nil
}

func (p *w3K3Projection) expectations(edges map[[16]byte]w3K3ProjectionEdge) (map[string]int, [256]int, error) {
	counts := make(map[string]int)
	var rows [256]int
	var countErr error
	add := func(n int, fields ...string) {
		if countErr != nil {
			return
		}
		key := string(countKey(fields...))
		old, exists := counts[key]
		if n <= 0 || old > math.MaxInt-n {
			countErr = fmt.Errorf("invalid ordinary counter increment")
			return
		}
		if !exists {
			countErr = p.charge(64+len(key))
		}
		counts[key] = old+n
	}
	for _, n := range p.nodes {
		repo, kind, lang := n.n.RepoPrefix, string(n.n.Kind), n.n.Language
		rows[familyNode]++
		rows[familyFile]++
		rows[familyRepo]++
		rows[familyNodeKind]++
		rows[familyName] += 3 + len(nameGrams(n.folded)) // exact, lang, repo-lang, grams
		if n.n.QualName != "" {
			rows[familyName]++
		}
		if !n.content {
			rows[familyName]++
		}
		add(1, "nodes")
		add(1, "repo", repo)
		add(1, "node kind", kind)
		add(1, "repo kind", repo, kind)
		if lang != "" {
			add(1, "language", lang)
			add(1, "repo language", repo, lang)
		}
		add(n.wire.size, "repo node bytes", repo)
	}
	for _, entry := range edges {
		e, repo := entry.e, entry.owner.repo
		kind := string(e.Kind)
		rows[familyEdge] += 4
		if entry.owner.present {
			rows[familyEdge]++
		} else {
			repo = ""
		}
		add(1, "edges")
		add(1, "repo edges", repo)
		add(1, "edge kind", kind)
		add(1, "out total", e.From)
		add(1, "in total", e.To)
		add(1, "out kind", e.From, kind)
		add(1, "in kind", e.To, kind)
		add(entry.wire.size, "repo edge bytes", repo)
	}
	rows[familyShape] = len(p.shapes)
	for id, wire := range p.shapes {
		add(wire.size, "repo node bytes", p.nodes[id].n.RepoPrefix)
	}
	rows[familyCount] = len(counts)
	rows[familyWitness] = 1
	return counts, rows, countErr
}

func w3K3ProjectionTracked(f byte) bool {
	switch f {
	case familyNode, familyFile, familyName, familyRepo, familyNodeKind, familyEdge, familyCount, familyShape, familyWitness:
		return true
	}
	return false
}

func w3K3ProjectionCarried(key []byte) bool {
	// Exact matches only. In particular C<revisions><tail> is foreign.
	return bytes.Equal(key, countKey("revisions")) || bytes.Equal(key, countKey("external import endpoints")) ||
		bytes.Equal(key, countKey("go dataflow source endpoints"))
}

type w3K3ProjectionResult struct {
	Families map[string]int `json:"checked_rows"`
	Edges [5]int `json:"e1_e2_e3_e4_e5"`
	Owners int `json:"exceptional_owners"`
	Carried int `json:"delegated_carried_c_rows"`
	Charged int64 `json:"charged_projection_bytes"`
}

func w3K3ProjectionCheck(spec w3K3ProjectionSpec) (w3K3ProjectionResult, error) {
	var result w3K3ProjectionResult
	stage, err := spec.stage()
	if err != nil {
		return result, err
	}
	witness, wRaw, err := w3K3ProjectionWitness(spec, stage)
	if err != nil {
		return result, err
	}
	p := w3K3Projection{nodes: make(map[string]w3K3ProjectionNode), pending: make(map[string]w3K3ProjectionEdge), shapes: make(map[string]w3K3ProjectionWire)}
	if err := p.readPrivate(spec.Private); err != nil {
		return result, err
	}
	if spec.Batch != nil {
		if err := p.readBatch(*spec.Batch); err != nil {
			return result, err
		}
	}
	if err := p.bindLogical(spec.Logical); err != nil {
		return result, err
	}
	edges, owners, err := w3K3ProjectionOwners(&p, spec.Owners)
	if err != nil {
		return result, err
	}
	p.pending = nil
	counts, want, err := p.expectations(edges)
	if err != nil {
		return result, err
	}
	var seen [256]int
	hashes := goldWitness{digest: blake3.New()}
	err = w3K3ProjectionPhysical(spec.Physical, func(key []byte) bool {
		return w3K3ProjectionTracked(key[0])
	}, func(key, value []byte) error {
		family := key[0]
		if family != familyWitness {
			hashes.add(row{key:key, value:value})
		}
		switch family {
		case familyWitness:
			if !bytes.Equal(key, publicationWitnessKey) || !bytes.Equal(value, wRaw) {
				return fmt.Errorf("foreign physical stage witness")
			}
		case familyCount:
			if w3K3ProjectionCarried(key) {
				result.Carried++
				return nil
			}
			expected, ok := counts[string(key)]
			if !ok {
				return fmt.Errorf("unexpected ordinary or foreign C key %x", key)
			}
			if !bytes.Equal(value, encodeCount(expected)) {
				return fmt.Errorf("wrong ordinary C value for %x: want %d", key, expected)
			}
		case familyNode, familyShape:
			id, tail, err := readKeyString(key[1:])
			wire, ok := p.shapes[id]
			if family == familyNode {
				n, exists := p.nodes[id]
				wire, ok = n.wire, exists
			}
			if err != nil || len(tail) != 0 || !ok || !wire.matches(value) {
				return fmt.Errorf("unexpected %c key or wrong typed primary bytes", family)
			}
		case familyFile, familyName, familyRepo, familyNodeKind:
			n, ok := p.nodes[string(value)]
			if !ok || !n.indexMatches(key) {
				return fmt.Errorf("unexpected %c index key or owner", family)
			}
		case familyEdge:
			if len(key) < 18 || key[1] < edgeOut || key[1] > edgeKind {
				return fmt.Errorf("foreign E family")
			}
			id := [16]byte(key[len(key)-16:])
			item, ok := edges[id]
			if !ok {
				return fmt.Errorf("unexpected E%d identity", key[1])
			}
			primary := outEdgeKey(&item.e, id)
			if key[1] == edgeOut {
				if !bytes.Equal(key, primary) || !item.wire.matches(value) {
					return fmt.Errorf("unexpected E1 key or wrong typed primary bytes")
				}
			} else {
				found := false
				for _, pair := range edgeIndexRows(&item.e, id, item.owner, primary, nil) {
					if bytes.Equal(pair.key, key) {
						found = true
						break
					}
				}
				if !found || (key[1] == edgeKind && !bytes.Equal(value, primary)) ||
					(key[1] != edgeKind && !item.wire.matches(value)) {
					return fmt.Errorf("unexpected E%d index key, owner, or value", key[1])
				}
			}
			result.Edges[key[1]-1]++
		}
		seen[family]++
		return nil
	})
	if err != nil {
		return w3K3ProjectionResult{}, err
	}
	result.Families = make(map[string]int)
	for family, total := range want {
		if !w3K3ProjectionTracked(byte(family)) {
			continue
		}
		if seen[family] != total {
			return w3K3ProjectionResult{}, fmt.Errorf("missing %c rows: want %d, observed %d", family, total, seen[family])
		}
		result.Families[string(rune(family))] = total
	}
	// Increasing ordered keys + exact membership + exact cardinality implies
	// no missing rows. Separately bind each checked family to this cut's W.
	// The C witness includes carried rows; it cannot qualify their values.
	hashes.flush()
	wantWitness := slices.DeleteFunc(slices.Clone(witness.Families), func(f FamilyWitness) bool { return !w3K3ProjectionTracked(f.Family) })
	if !slices.Equal(hashes.families, wantWitness) {
		return w3K3ProjectionResult{}, fmt.Errorf("sealed stage witness differs from checked family inventory")
	}
	result.Owners, result.Charged = owners, p.charged
	return result, nil
}

var w3K3ProjectionSpecPath = flag.String("w3-k3-serving-spec", "", "absolute JSON descriptor for one independently qualified arm/cut")

func TestW3K3ServingProjectionReceipt(t *testing.T) {
	if *w3K3ProjectionSpecPath == "" {
		t.Skip("explicit sealed receipt invocation only")
	}
	path := *w3K3ProjectionSpecPath
	if !filepath.IsAbs(path) {
		t.Fatal("STOP: descriptor path must be absolute")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || !stat.Mode().IsRegular() || stat.Size() > 64<<10 {
		t.Fatal("STOP: invalid descriptor file")
	}
	var spec w3K3ProjectionSpec
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if err := d.Decode(&spec); err != nil {
		t.Fatal(err)
	}
	var extra json.RawMessage
	if d.Decode(&extra) != io.EOF {
		t.Fatal("STOP: trailing descriptor input")
	}
	if err := w3K3GeneratedDescriptor(path, spec.GeneratedDir, spec.Cut+"-spec.json"); err != nil { t.Fatal(err) }
	result, err := w3K3ProjectionCheck(spec)
	if err != nil {
		t.Fatalf("STOP: %v", err)
	}
	body, err := json.Marshal(map[string]any{"status":"ordinary-serving-codec-only", "serving_credit":false, "input":spec, "result":result})
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("W3_K3_SERVING_PROJECTION %s\n", body)
}
