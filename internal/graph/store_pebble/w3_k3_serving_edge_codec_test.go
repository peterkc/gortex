// Disposable R51 receipt checker; do not copy to the Product branch.
// This proves only the E1-E5 serving projection of an independently qualified
// same-arm, same-cut logical receipt, not graph correctness or publication credit.
package store_pebble

import (
	"bufio"
	"bytes"
	"compress/gzip"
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
	"slices"
	"strings"
	"testing"

	"github.com/zzet/gortex/internal/fixtures"
	"github.com/zzet/gortex/internal/graph"
)

// The loader must qualify the arm, cut, producer, and immutable seal before
// invoking this checker. Hash the exact bytes consumed by each streaming scan,
// including gzip transport, not a reopened path or decoded JSON.
type w3K3EdgeInput struct {
	Path string `json:"path"`
	SHA string `json:"sha256"`
	Size int64 `json:"size"`
}

// Explicit caps on retained projections, not measured peak RSS. No full graph,
// database, or physical-row map is loaded. The record cap also covers non-E
// transport rows. A larger receipt requires a new resource review, not fallback.
const (
	w3K3EdgeMaxLine = 64 << 20
	w3K3EdgeMaxNodes = 2_000_000
	w3K3EdgeMaxEdges = 8_000_000
	w3K3EdgeMaxProjection = 6 << 30
)

func w3K3EdgeDigest(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == sha256.Size && hex.EncodeToString(b) == s
}

func w3K3EdgeRead(input w3K3EdgeInput, zipped bool, visit func([]byte) error) error {
	if !filepath.IsAbs(input.Path) || filepath.Clean(input.Path) != input.Path || !w3K3EdgeDigest(input.SHA) || input.Size < 0 || input.Size == math.MaxInt64 {
		return fmt.Errorf("invalid sealed input descriptor")
	}
	resolved, err := filepath.EvalSymlinks(input.Path)
	if err != nil || resolved != input.Path {
		return fmt.Errorf("missing or aliased sealed input %s: %v", input.Path, err)
	}
	f, err := os.Open(input.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() != input.Size {
		return fmt.Errorf("sealed input size/type differs: %s", input.Path)
	}
	h := sha256.New()
	raw := io.TeeReader(io.LimitReader(f, input.Size+1), h)
	var r io.Reader = raw
	if zipped {
		z, err := gzip.NewReader(raw)
		if err != nil {
			return err
		}
		defer z.Close()
		r = z
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 128<<10), w3K3EdgeMaxLine)
	// Unlike ScanLines, require the encoder's final newline and reject
	// truncated last records. Memory is bounded by the one-line cap.
	scanner.Split(func(data []byte, eof bool) (int, []byte, error) {
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			return i+1, data[:i], nil
		}
		if eof && len(data) != 0 {
			return 0, nil, io.ErrUnexpectedEOF
		}
		return 0, nil, nil
	})
	var line int64
	for scanner.Scan() {
		line++
		if err := visit(scanner.Bytes()); err != nil {
			return fmt.Errorf("%s line %d: %w", filepath.Base(input.Path), line, err)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(input.Path), err)
	}
	position, err := f.Seek(0, io.SeekCurrent)
	if err != nil || position != input.Size || hex.EncodeToString(h.Sum(nil)) != input.SHA {
		return fmt.Errorf("sealed input digest or byte count differs: %s", input.Path)
	}
	return nil
}

// The logical stream is W3ProductPublished, not graph response JSON. Preserve
// confidence bits and Meta's JSON representation; do not unmarshal Meta via
// float64 and lose large integers. The E1 join uses the observer's exact JSON
// body (including ordering, nil and empty), which cannot distinguish all Go
// metadata types. E2/E3/E4 must nevertheless match its actual typed wire bytes.
type w3K3EdgeLogical struct {
	graph.Edge
	ConfidenceBits uint64 `json:"confidence_bits"`
	Metadata json.RawMessage `json:"meta"`
}

func w3K3EdgeLogicalKey(e *graph.Edge) []any {
	return []any{e.From, e.Kind, e.To, e.FilePath, e.Line}
}

func w3K3EdgeWireJoin(e *graph.Edge, want [32]byte) error {
	body, err := json.Marshal(struct {
		*graph.Edge
		ConfidenceBits uint64 `json:"confidence_bits"`
		Meta map[string]any `json:"meta"`
	}{e, math.Float64bits(e.Confidence), e.Meta})
	if err != nil || sha256.Sum256(body) != want {
		return fmt.Errorf("E1 typed/logical value differs")
	}
	return nil
}

// Only retain facts needed for the owner rule. In particular, ordinary repo
// ownership comes from From's actual logical node, even when RepoPrefix is "".
type w3K3EdgeNode struct {
	Repo string
	RecordingGoFile bool
}

// External owner facts are NOT derived from E1/E3 or a path suffix. The
// supplying loader must separately prove these exact exceptional logical
// edges against independent same-arm/cut custody and Go recording-file
// evidence (build.go:217-236). A digest on an assertion is not that proof.
// One canonical NDJSON row per exceptional edge:
// ["owner", <sha256 of exact logical E body>, "go-node-free"|"go-builtin", <recording file ID>]
// Absent owner receipt is allowed only for a cut with no exceptional sources.
// No unqualified builtin fallback, including the existing carried counters.
type w3K3EdgeOwnerFact struct {
	Kind string
	FileID string
}

func w3K3EdgeOwner(e *graph.Edge, digest [32]byte, nodes map[string]w3K3EdgeNode, facts map[[32]byte]w3K3EdgeOwnerFact) (sourceOwner, error) {
	n, exists := nodes[e.From]
	if exists && !graph.IsBuiltinStub(e.From) {
		return sourceOwner{repo:n.Repo, present:true}, nil
	}
	fact, ok := facts[digest]
	if !ok {
		return sourceOwner{}, fmt.Errorf("missing independently qualified exceptional source custody: %q", e.From)
	}
	delete(facts, digest)
	if fact.FileID != e.FilePath || !nodes[fact.FileID].RecordingGoFile {
		return sourceOwner{}, fmt.Errorf("missing or foreign Go recording file custody")
	}
	if graph.IsBuiltinStub(e.From) {
		entry, valid := rebuildGoBuiltinSource(e)
		file := nodes[fact.FileID]
		if exists || fact.Kind != "go-builtin" || !valid || e.Line <= 0 || entry.ID(file.Repo) != e.From {
			return sourceOwner{}, fmt.Errorf("invalid independently qualified builtin owner")
		}
		return sourceOwner{repo:file.Repo, present:true}, nil
	}
	if fact.Kind != "go-node-free" || !(rebuildGoDataflowReceiptSource(e) || rebuildGoArgumentSource(e, func(string) string { return "go" })) {
		return sourceOwner{}, fmt.Errorf("invalid independently qualified node-free owner")
	}
	return sourceOwner{}, nil
}

// Each native key ends with the same native edgeIdentity. Use that suffix only
// to find the expected record; exact membership is checked against all bytes
// independently produced from logical N/E and owner facts below.
type w3K3EdgeExpected struct {
	Keys [5][]byte
	Logical [32]byte
	Wire []byte
	Seen uint8
	Need uint8
}

type w3K3EdgeResult struct {
	Nodes int `json:"nodes"`
	Edges int `json:"edges"`
	Families [5]int `json:"e1_e2_e3_e4_e5"`
	ExceptionalOwners int `json:"exceptional_owners"`
	ProjectedBytes int64 `json:"projected_bytes"`
	PeakWireBytes int64 `json:"peak_wire_bytes"`
}

func w3K3EdgeArray(line []byte, count int) ([]json.RawMessage, error) {
	var parts []json.RawMessage
	if err := json.Unmarshal(line, &parts); err != nil || len(parts) != count {
		return nil, fmt.Errorf("wrong JSON row shape")
	}
	return parts, nil
}

func w3K3EdgeString(raw json.RawMessage) (string, error) {
	var s string
	if len(raw) == 0 || raw[0] != '"' || json.Unmarshal(raw, &s) != nil {
		return "", fmt.Errorf("expected JSON string")
	}
	return s, nil
}

func w3K3EdgeCheck(logical, physical w3K3EdgeInput, owners *w3K3EdgeInput) (w3K3EdgeResult, error) {
	var result w3K3EdgeResult
	nodes := make(map[string]w3K3EdgeNode)
	edges := make(map[[16]byte]*w3K3EdgeExpected)
	facts := make(map[[32]byte]w3K3EdgeOwnerFact)
	var projected, liveWire int64
	charge := func(n int64) error {
		projected += n
		if projected+liveWire > w3K3EdgeMaxProjection {
			return fmt.Errorf("edge projection exceeds receipt resource bound")
		}
		return nil
	}
	if owners != nil {
		if err := w3K3EdgeRead(*owners, false, func(line []byte) error {
			parts, err := w3K3EdgeArray(line, 4)
			if err != nil { return err }
			tag, _ := w3K3EdgeString(parts[0])
			digest, _ := w3K3EdgeString(parts[1])
			kind, _ := w3K3EdgeString(parts[2])
			file, _ := w3K3EdgeString(parts[3])
			if tag != "owner" || !w3K3EdgeDigest(digest) || (kind != "go-node-free" && kind != "go-builtin") || file == "" {
				return fmt.Errorf("malformed qualified owner fact")
			}
			b, _ := hex.DecodeString(digest)
			key := [32]byte(b)
			if _, ok := facts[key]; ok || len(facts) >= w3K3EdgeMaxEdges {
				return fmt.Errorf("duplicate or over-limit qualified owner facts")
			}
			facts[key] = w3K3EdgeOwnerFact{kind, file}
			return charge(int64(128+len(kind)+len(file)))
		}); err != nil { return result, err }
		result.ExceptionalOwners = len(facts)
	}
	// W3ProductPublished walks Pebble in key order: E precedes N. Store the
	// compact logical edge identity until the N owner census is complete.
	// One logical scan, then one physical scan. No repeated whole-DB reads.
	type pending struct {
		edge graph.Edge
		digest [32]byte
	}
	var pendingEdges []pending
	logicalKeys := make(map[[32]byte]struct{})
	if err := w3K3EdgeRead(logical, false, func(line []byte) error {
		parts, err := w3K3EdgeArray(line, 3)
		if err != nil { return err }
		tag, err := w3K3EdgeString(parts[0])
		if err != nil { return err }
		switch tag {
		case "N":
			var n graph.Node
			id, err := w3K3EdgeString(parts[1])
			if err != nil || json.Unmarshal(parts[2], &n) != nil || id == "" || n.ID != id || !graph.ValidNodeKind(n.Kind) || graph.IsBuiltinStub(id) || graph.IsProxyID(id) || graph.IsProxyNode(&n) {
				return fmt.Errorf("invalid logical node identity")
			}
			if _, ok := nodes[id]; ok || len(nodes) >= w3K3EdgeMaxNodes {
				return fmt.Errorf("duplicate or over-limit logical nodes")
			}
			recording := n.ID == n.FilePath && n.Language == "go" && (n.Kind == graph.KindFile || (n.Kind == graph.KindFixture && fixtures.IsFixturePath(n.FilePath) && n.Meta["fixture"] == true))
			nodes[id] = w3K3EdgeNode{n.RepoPrefix, recording}
			return charge(int64(112+len(id)+len(n.RepoPrefix)))
		case "E":
			var e w3K3EdgeLogical
			if err := json.Unmarshal(parts[2], &e); err != nil { return err }
			e.Confidence = math.Float64frombits(e.ConfidenceBits)
			if e.From == "" || e.To == "" || e.Kind == "" || graph.IsProxyID(e.From) || graph.IsProxyID(e.To) || math.IsNaN(e.Confidence) || math.IsInf(e.Confidence, 0) || len(e.Metadata) == 0 {
				return fmt.Errorf("invalid logical edge value")
			}
			key, err := json.Marshal(w3K3EdgeLogicalKey(&e.Edge))
			if err != nil || !bytes.Equal(key, parts[1]) {
				return fmt.Errorf("logical edge key/value differs")
			}
			if len(pendingEdges) >= w3K3EdgeMaxEdges { return fmt.Errorf("over-limit logical edges") }
			logicalKey := sha256.Sum256(key)
			if _, duplicate := logicalKeys[logicalKey]; duplicate { return fmt.Errorf("duplicate logical edge key") }
			logicalKeys[logicalKey] = struct{}{}
			identity := graph.Edge{From:e.From, To:e.To, Kind:e.Kind, FilePath:e.FilePath, Line:e.Line, Origin:e.Origin}
			pendingEdges = append(pendingEdges, pending{identity, sha256.Sum256(parts[2])})
			return charge(int64(384+len(e.From)+len(e.To)+len(e.Kind)+len(e.FilePath)+len(e.Origin)))
		default:
			return fmt.Errorf("foreign logical row family %q", tag)
		}
	}); err != nil { return result, err }
	result.Nodes, result.Edges = len(nodes), len(pendingEdges)
	logicalKeys = nil
	for _, item := range pendingEdges {
		e := &item.edge
		id := edgeIdentity(e)
		if _, ok := edges[id]; ok { return result, fmt.Errorf("duplicate logical edge identity or native hash collision") }
		owner, err := w3K3EdgeOwner(e, item.digest, nodes, facts)
		if err != nil { return result, err }
		primary := outEdgeKey(e, id)
		expected := &w3K3EdgeExpected{Logical:item.digest}
		expected.Keys[edgeOut-1] = primary
		for _, pair := range edgeIndexRows(e, id, owner, primary, nil) {
			expected.Keys[pair.key[1]-1] = pair.key
		}
		var cost int64 = 256
		for i, key := range expected.Keys {
			if key == nil { continue }
			expected.Need |= 1 << i
			cost += int64(cap(key))
		}
		if err := charge(cost); err != nil { return result, err }
		edges[id] = expected
	}
	if len(facts) != 0 { return result, fmt.Errorf("extra qualified owner facts") }
	pendingEdges, nodes, facts = nil, nil, nil
	result.ProjectedBytes = projected
	var previous []byte
	if err := w3K3EdgeRead(physical, true, func(line []byte) error {
		parts, err := w3K3EdgeArray(line, 2)
		if err != nil { return err }
		s, err := w3K3EdgeString(parts[0])
		if err != nil { return err }
		key, err := hex.DecodeString(s)
		if err != nil || len(key) == 0 || hex.EncodeToString(key) != s || bytes.Compare(key, previous) <= 0 {
			return fmt.Errorf("malformed, duplicate or unordered physical key")
		}
		previous = key
		if key[0] != familyEdge { return nil }
		if len(key) < 18 || key[1] < edgeOut || key[1] > edgeKind {
			return fmt.Errorf("foreign E family or malformed key")
		}
		family := key[1]
		expected := edges[[16]byte(key[len(key)-16:])]
		if expected == nil || !bytes.Equal(key, expected.Keys[family-1]) || expected.Seen&(1<<(family-1)) != 0 {
			return fmt.Errorf("unexpected, duplicate or wrong E%d key", family)
		}
		// Only after the exact independent key entrance inspect observed value.
		encoded, err := w3K3EdgeString(parts[1])
		if err != nil { return err }
		value, err := base64.StdEncoding.Strict().DecodeString(encoded)
		if err != nil || base64.StdEncoding.EncodeToString(value) != encoded {
			return fmt.Errorf("invalid E%d value transport", family)
		}
		switch family {
		case edgeOut:
			e, err := decodeEdge(value)
			if err != nil { return err }
			if err := w3K3EdgeWireJoin(e, expected.Logical); err != nil { return err }
			liveWire += int64(cap(value))
			if projected+liveWire > w3K3EdgeMaxProjection { return fmt.Errorf("edge wire projection exceeds receipt resource bound") }
			if liveWire > result.PeakWireBytes { result.PeakWireBytes = liveWire }
			expected.Wire = value
		case edgeIn, edgeInRepo, edgeOutKind:
			if expected.Seen&1 == 0 || !bytes.Equal(value, expected.Wire) { return fmt.Errorf("E%d value does not mirror joined E1", family) }
		case edgeKind:
			if !bytes.Equal(value, expected.Keys[edgeOut-1]) { return fmt.Errorf("E5 pointer differs from independent E1 key") }
		}
		expected.Seen |= 1 << (family-1)
		result.Families[family-1]++
		if family == edgeOutKind {
			liveWire -= int64(cap(expected.Wire))
			expected.Wire = nil
		}
		return nil
	}); err != nil { return result, err }
	for _, expected := range edges {
		if expected.Seen != expected.Need { return result, fmt.Errorf("missing E family rows: want mask %#x, seen %#x", expected.Need, expected.Seen) }
	}
	return result, nil
}

// Real-run ABI: explicit test flags, never ambient env. The caller owns the
// exact complete cut seal and independent owner qualification. A no-env
// fork test selects only TestW3K3ServingEdgeCodec, not this real-run entry.
var (
	w3K3EdgeArm = flag.String("w3-k3-edge-arm", "", "qualified PRODUCT or PRODUCT-1")
	w3K3EdgeCut = flag.String("w3-k3-edge-cut", "", "published-relations or publication")
	w3K3EdgeLogicalPath = flag.String("w3-k3-edge-logical", "", "absolute logical receipt")
	w3K3EdgeLogicalSHA = flag.String("w3-k3-edge-logical-sha256", "", "sealed logical receipt SHA-256")
	w3K3EdgeLogicalSize = flag.Int64("w3-k3-edge-logical-size", -1, "sealed logical receipt bytes")
	w3K3EdgePhysicalPath = flag.String("w3-k3-edge-physical", "", "absolute physical gzip receipt")
	w3K3EdgePhysicalSHA = flag.String("w3-k3-edge-physical-sha256", "", "sealed physical receipt SHA-256")
	w3K3EdgePhysicalSize = flag.Int64("w3-k3-edge-physical-size", -1, "sealed physical receipt bytes")
	w3K3EdgeOwnersPath = flag.String("w3-k3-edge-qualified-owners", "", "absolute independently qualified exceptional owner facts")
	w3K3EdgeOwnersSHA = flag.String("w3-k3-edge-qualified-owners-sha256", "", "qualified owner facts SHA-256")
	w3K3EdgeOwnersSize = flag.Int64("w3-k3-edge-qualified-owners-size", -1, "qualified owner facts bytes")
)

func TestW3K3ServingEdgeCodecReceipt(t *testing.T) {
	if *w3K3EdgeArm == "" && *w3K3EdgeCut == "" && *w3K3EdgeLogicalPath == "" && *w3K3EdgeLogicalSHA == "" && *w3K3EdgeLogicalSize == -1 && *w3K3EdgePhysicalPath == "" && *w3K3EdgePhysicalSHA == "" && *w3K3EdgePhysicalSize == -1 && *w3K3EdgeOwnersPath == "" && *w3K3EdgeOwnersSHA == "" && *w3K3EdgeOwnersSize == -1 {
		t.Skip("explicit sealed receipt invocation only")
	}
	arm, cut := *w3K3EdgeArm, *w3K3EdgeCut
	logical := w3K3EdgeInput{*w3K3EdgeLogicalPath, *w3K3EdgeLogicalSHA, *w3K3EdgeLogicalSize}
	physical := w3K3EdgeInput{*w3K3EdgePhysicalPath, *w3K3EdgePhysicalSHA, *w3K3EdgePhysicalSize}
	if (arm != "PRODUCT" && arm != "PRODUCT-1") || (cut != "published-relations" && cut != "publication") || filepath.Base(logical.Path) != cut+".ndjson" || filepath.Base(physical.Path) != cut+"-physical.ndjson.gz" || filepath.Dir(logical.Path) != filepath.Dir(physical.Path) || filepath.Base(filepath.Dir(logical.Path)) != arm {
		t.Fatal("STOP: wrong or incomplete arm/cut binding")
	}
	var owners *w3K3EdgeInput
	if *w3K3EdgeOwnersPath != "" || *w3K3EdgeOwnersSHA != "" || *w3K3EdgeOwnersSize != -1 {
		owners = &w3K3EdgeInput{*w3K3EdgeOwnersPath, *w3K3EdgeOwnersSHA, *w3K3EdgeOwnersSize}
		if filepath.Dir(owners.Path) != filepath.Dir(logical.Path) || filepath.Base(owners.Path) != cut+"-qualified-edge-owners.ndjson" { t.Fatal("STOP: foreign owner fact path") }
	}
	result, err := w3K3EdgeCheck(logical, physical, owners)
	if err != nil { t.Fatalf("STOP: %v", err) }
	body, err := json.Marshal(map[string]any{"status":"edge-codec-only", "serving_credit":false, "arm":arm, "cut":cut, "logical":logical, "physical":physical, "qualified_owners":owners, "result":result})
	if err != nil { t.Fatal(err) }
	fmt.Printf("W3_K3_EDGE_CODEC %s\n", body)
}

// The fixtures use independent explicit logical receipt JSON and native
// Product writeRows' wire producer calls, NOT w3K3EdgeCheck or its expected
// row generation. The mutations change the observed rows after production.
func w3K3EdgeFixtureRows(t *testing.T, e *graph.Edge, owner sourceOwner) []row {
	t.Helper()
	raw, err := encodeEdge(e)
	if err != nil { t.Fatal(err) }
	id := edgeIdentity(e)
	primary := outEdgeKey(e, id)
	return append([]row{{key:primary, value:raw}}, edgeIndexRows(e, id, owner, primary, raw)...)
}

func w3K3EdgeFixtureInput(t *testing.T, name string, data []byte) w3K3EdgeInput {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil { t.Fatal(err) }
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, data, 0600); err != nil { t.Fatal(err) }
	return w3K3EdgeInput{p, fmt.Sprintf("%x", sha256.Sum256(data)), int64(len(data))}
}

func w3K3EdgeFixturePhysical(t *testing.T, rows []row) w3K3EdgeInput {
	t.Helper()
	slices.SortFunc(rows, func(a, b row) int { return bytes.Compare(a.key,b.key) })
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	enc := json.NewEncoder(z)
	for _, r := range rows {
		if err := enc.Encode([]any{hex.EncodeToString(r.key), r.value}); err != nil { t.Fatal(err) }
	}
	if err := z.Close(); err != nil { t.Fatal(err) }
	return w3K3EdgeFixtureInput(t, "physical.ndjson.gz", buf.Bytes())
}

func TestW3K3ServingEdgeCodec(t *testing.T) {
	const ordinaryE = `["E",["source","calls","target","different.go",7],{"from":"source","to":"target","kind":"calls","file_path":"different.go","line":7,"origin":"ast_resolved","confidence_bits":4607182418800017408,"meta":{"label":"proof","n":9007199254740993}}]` + "\n"
	const sourceN = `["N","source",{"id":"source","kind":"function","name":"source","file_path":"actual.go","start_line":1,"language":"go","repo_prefix":"actual-repo"}]` + "\n"
	const fileN = `["N","different.go",{"id":"different.go","kind":"file","name":"different.go","file_path":"different.go","start_line":0,"language":"go","repo_prefix":"foreign-repo"}]` + "\n"
	edge := &graph.Edge{From:"source", To:"target", Kind:graph.EdgeCalls, FilePath:"different.go", Line:7, Origin:"ast_resolved", Confidence:1, Meta:map[string]any{"label":"proof", "n":int64(9007199254740993)}}
	owner := sourceOwner{repo:"actual-repo", present:true}
	// A source node's repo wins over the recording filename's repo.
	for _, tc := range []struct {
		name string
		change func([]row) []row
		want string
	}{
		{name:"ordinary-repo"},
		{name:"one-byte-E1-hash", change:func(rows []row) []row { rows[0].key = bytes.Clone(rows[0].key); rows[0].key[len(rows[0].key)-1] ^= 1; return rows }, want:"unexpected, duplicate or wrong E1 key"},
		{name:"E1-value", change:func(rows []row) []row { changed := *edge; changed.Confidence = 0.5; return w3K3EdgeFixtureRows(t, &changed, owner) }, want:"typed/logical value differs"},
		{name:"wrong-E5-pointer", change:func(rows []row) []row { for i := range rows { if rows[i].key[1] == edgeKind { rows[i].value = bytes.Clone(rows[i].value); rows[i].value[len(rows[i].value)-1] ^= 1 } }; return rows }, want:"E5 pointer differs"},
		{name:"wrong-E3-repo", change:func(_ []row) []row { return w3K3EdgeFixtureRows(t, edge, sourceOwner{repo:"foreign-repo",present:true}) }, want:"unexpected, duplicate or wrong E3 key"},
		{name:"wrong-E4-wire", change:func(rows []row) []row { for i := range rows { if rows[i].key[1] == edgeOutKind { rows[i].value = append(bytes.Clone(rows[i].value), 0) } }; return rows }, want:"does not mirror joined E1"},
		{name:"missing-E2", change:func(rows []row) []row { return slices.DeleteFunc(rows,func(r row) bool { return r.key[1] == edgeIn }) }, want:"missing E family rows"},
		{name:"extra-E1", change:func(rows []row) []row { other := *edge; other.From = "other"; return append(rows, w3K3EdgeFixtureRows(t, &other, owner)[0]) }, want:"unexpected, duplicate or wrong E1 key"},
		{name:"duplicate", change:func(rows []row) []row { return append(rows, rows[0]) }, want:"duplicate or unordered physical key"},
		{name:"foreign-E-family", change:func(rows []row) []row { return append(rows, row{key:[]byte{'E',6},value:[]byte{1}}) }, want:"foreign E family"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logical := w3K3EdgeFixtureInput(t,"logical.ndjson",[]byte(ordinaryE+sourceN+fileN))
			rows := w3K3EdgeFixtureRows(t, edge, owner)
			if tc.change != nil { rows = tc.change(rows) }
			result, err := w3K3EdgeCheck(logical,w3K3EdgeFixturePhysical(t,rows),nil)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(),tc.want) { t.Fatalf("wanted %q; got %v",tc.want,err) }
				return
			}
			if err != nil || result.Edges != 1 || result.Nodes != 2 || result.Families != [5]int{1,1,1,1,1} { t.Fatalf("ordinary result %+v, %v", result,err) }
		})
	}
	t.Run("ordinary-empty-repo",func(t *testing.T) {
		logical := w3K3EdgeFixtureInput(t,"logical.ndjson",[]byte(ordinaryE+strings.Replace(sourceN,`"actual-repo"`,`""`,1)+fileN))
		physical := w3K3EdgeFixturePhysical(t,w3K3EdgeFixtureRows(t,edge,sourceOwner{present:true}))
		res,err := w3K3EdgeCheck(logical,physical,nil)
		if err != nil || res.Families != [5]int{1,1,1,1,1} { t.Fatalf("ordinary empty repo result %+v, %v",res,err) }
		missing := w3K3EdgeFixturePhysical(t,w3K3EdgeFixtureRows(t,edge,sourceOwner{}))
		if _,err := w3K3EdgeCheck(logical,missing,nil); err == nil || !strings.Contains(err.Error(),"missing E family rows") { t.Fatalf("empty-repo E3 absence accepted: %v",err) }
		body := strings.SplitN(ordinaryE,",{",2)[1]
		body = "{"+strings.TrimSuffix(body,"]\n")
		fact := fmt.Sprintf(`["owner","%x","go-node-free","different.go"]`+"\n",sha256.Sum256([]byte(body)))
		owners := w3K3EdgeFixtureInput(t,"owners.ndjson",[]byte(fact))
		if _,err := w3K3EdgeCheck(logical,physical,&owners); err == nil || !strings.Contains(err.Error(),"extra qualified owner facts") { t.Fatalf("foreign owner fact accepted: %v",err) }
	})
	t.Run("built-empty",func(t *testing.T) {
		// The checker proves the E set empty; an independent caller must
		// already have checked the cut's built witness (W is not proved here).
		logical := w3K3EdgeFixtureInput(t,"logical.ndjson",nil)
		physical := w3K3EdgeFixturePhysical(t,[]row{{key:[]byte{'W'},value:[]byte{1}}})
		result,err := w3K3EdgeCheck(logical,physical,nil)
		if err != nil || result.Edges != 0 || result.Families != [5]int{} { t.Fatalf("empty result %+v, %v",result,err) }
		if _,err := w3K3EdgeCheck(logical,w3K3EdgeFixturePhysical(t,w3K3EdgeFixtureRows(t,edge,owner)),nil); err == nil { t.Fatal("extra edge in empty cut accepted") }
	})
	t.Run("duplicate-logical",func(t *testing.T) {
		logical := w3K3EdgeFixtureInput(t,"logical.ndjson",[]byte(ordinaryE+ordinaryE+sourceN+fileN))
		if _,err := w3K3EdgeCheck(logical,w3K3EdgeFixturePhysical(t,w3K3EdgeFixtureRows(t,edge,owner)),nil); err == nil || !strings.Contains(err.Error(),"duplicate logical edge key") { t.Fatalf("duplicate logical edge: %v",err) }
	})
	t.Run("sealed-transport",func(t *testing.T) {
		logical := w3K3EdgeFixtureInput(t,"logical.ndjson",[]byte(ordinaryE+sourceN+fileN))
		physical := w3K3EdgeFixturePhysical(t,w3K3EdgeFixtureRows(t,edge,owner))
		badLogical, badPhysical := logical, physical
		badLogical.SHA = strings.Repeat("0",64)
		badPhysical.SHA = strings.Repeat("0",64)
		for _, pair := range [][2]w3K3EdgeInput{{badLogical,physical},{logical,badPhysical}} {
			if _,err := w3K3EdgeCheck(pair[0],pair[1],nil); err == nil || !strings.Contains(err.Error(),"digest") { t.Fatalf("foreign digest: %v",err) }
		}
		badPhysical = physical
		badPhysical.Size++
		if _,err := w3K3EdgeCheck(logical,badPhysical,nil); err == nil || !strings.Contains(err.Error(),"size/type") { t.Fatalf("foreign size: %v",err) }
		// Alter the same-size source node text without changing the expected E set.
		altered := strings.Replace(ordinaryE+sourceN+fileN,`"name":"source"`,`"name":"SOURCE"`,1)
		if err := os.WriteFile(logical.Path,[]byte(altered),0600); err != nil { t.Fatal(err) }
		if _,err := w3K3EdgeCheck(logical,physical,nil); err == nil || !strings.Contains(err.Error(),"digest") { t.Fatalf("same-size altered logical: %v",err) }
	})
	t.Run("exceptional-source-custody",func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
			edge graph.Edge
			owner sourceOwner
			fact string
			counts [5]int
		}{
			{"node-free",`{"from":"unresolved::source","to":"target","kind":"arg_of","file_path":"different.go","line":7,"origin":"ast_inferred","confidence_bits":4607182418800017408,"meta":null}`,graph.Edge{From:"unresolved::source",To:"target",Kind:graph.EdgeArgOf,FilePath:"different.go",Line:7,Origin:"ast_inferred",Confidence:1},sourceOwner{},"go-node-free",[5]int{1,1,0,1,1}},
			{"builtin",`{"from":"foreign-repo::builtin::go::len","to":"target","kind":"arg_of","file_path":"different.go","line":7,"origin":"ast_inferred","confidence_bits":4607182418800017408,"meta":null}`,graph.Edge{From:"foreign-repo::builtin::go::len",To:"target",Kind:graph.EdgeArgOf,FilePath:"different.go",Line:7,Origin:"ast_inferred",Confidence:1},sourceOwner{repo:"foreign-repo",present:true},"go-builtin",[5]int{1,1,1,1,1}},
		} {
			t.Run(tc.name,func(t *testing.T) {
				logical := w3K3EdgeFixtureInput(t,"logical.ndjson",[]byte(fmt.Sprintf(`["E",[%q,%q,"target","different.go",7],%s]`+"\n",tc.edge.From,tc.edge.Kind,tc.body)+fileN))
				physical := w3K3EdgeFixturePhysical(t,w3K3EdgeFixtureRows(t,&tc.edge,tc.owner))
				if _,err := w3K3EdgeCheck(logical,physical,nil); err == nil || !strings.Contains(err.Error(),"missing independently qualified") { t.Fatalf("unproved exceptional source: %v",err) }
				// Synthetic, intentionally supplied qualified facts; a real
				// producer of these needs separate custody verification.
				fact := fmt.Sprintf(`["owner","%x",%q,"different.go"]`+"\n",sha256.Sum256([]byte(tc.body)),tc.fact)
				qualified := w3K3EdgeFixtureInput(t,"owners.ndjson",[]byte(fact))
				result,err := w3K3EdgeCheck(logical,physical,&qualified)
				if err != nil || result.Families != tc.counts || result.ExceptionalOwners != 1 { t.Fatalf("qualified result %+v, %v",result,err) }
				foreign := w3K3EdgeFixtureInput(t,"owners.ndjson",[]byte(strings.Replace(fact,`"different.go"`,`"actual.go"`,1)))
				if _,err := w3K3EdgeCheck(logical,physical,&foreign); err == nil || !strings.Contains(err.Error(),"recording file custody") { t.Fatalf("foreign recording file: %v",err) }
				dup := w3K3EdgeFixtureInput(t,"owners.ndjson",[]byte(fact+fact))
				if _,err := w3K3EdgeCheck(logical,physical,&dup); err == nil || !strings.Contains(err.Error(),"duplicate") { t.Fatalf("duplicate owner fact: %v",err) }
			})
		}
	})
}
