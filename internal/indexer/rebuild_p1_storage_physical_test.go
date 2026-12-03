package indexer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
	"github.com/zeebo/blake3"

	"github.com/zzet/gortex/internal/graph/store_pebble"
)

// The writer's enum values do not define the test's expected order.
var p1PhysicalStages = [...]store_pebble.Stage{
	store_pebble.StageManifest, store_pebble.StageFileGraph, store_pebble.StageRelations,
	store_pebble.StageContracts, store_pebble.StageDerived, store_pebble.StageSearch,
}

// Unsplit public families, then the public subfamilies for A, E, M and S.
// Private worker keys are not empty public buckets.
var p1PhysicalBuckets = [...]string{
	"C", "F", "H", "K", "L", "N", "O", "R", "T",
	"A/01", "A/03", "E/01", "E/02", "E/03", "E/04", "E/05",
	"M/01", "M/02", "M/03", "M/04", "M/05", "M/06",
	"S/doc", "S/exact", "S/post", "S/prefix-df", "S/stats", "S/term",
}

type p1PhysicalRow struct{ key, value []byte }
type p1PhysicalCount struct{ rows, bytes int }
type p1PhysicalBucket struct {
	name string
	p1PhysicalCount
}

func p1PhysicalFamily(key []byte) (string, error) {
	if len(key) != 0 {
		switch key[0] {
		case 'C', 'F', 'H', 'K', 'L', 'N', 'O', 'R', 'T':
			return string(key[:1]), nil
		case 'A', 'E', 'M':
			if len(key) >= 2 {
				name := fmt.Sprintf("%c/%02x", key[0], key[1])
				if slices.Contains(p1PhysicalBuckets[:], name) {
					return name, nil
				}
			}
		case 'S':
			name, _, framed := bytes.Cut(key[1:], []byte{0, 0})
			if bucket := "S/" + string(name); framed && slices.Contains(p1PhysicalBuckets[:], bucket) {
				return bucket, nil
			}
		}
	}
	return "", fmt.Errorf("physical unknown family for key %x", key)
}

func p1PhysicalCensus(rows []p1PhysicalRow) (map[string]p1PhysicalCount, error) {
	out := make(map[string]p1PhysicalCount)
	for i, r := range rows {
		if i > 0 && bytes.Compare(rows[i-1].key, r.key) >= 0 {
			return nil, fmt.Errorf("physical non-increasing key %x", r.key)
		}
		name, err := p1PhysicalFamily(r.key)
		if err != nil {
			return nil, err
		}
		c := out[name]
		out[name] = p1PhysicalCount{c.rows + 1, c.bytes + len(r.key) + len(r.value)}
	}
	return out, nil
}

// The explicit list remains complete even when a parent tag has no rows.
func p1PhysicalDeclare(rows []p1PhysicalRow) ([]p1PhysicalBucket, error) {
	counts, err := p1PhysicalCensus(rows)
	if err != nil {
		return nil, err
	}
	out := make([]p1PhysicalBucket, 0, len(p1PhysicalBuckets))
	for _, name := range p1PhysicalBuckets {
		out = append(out, p1PhysicalBucket{name, counts[name]})
	}
	return out, nil
}

func p1PhysicalInventory(declared []p1PhysicalBucket, rowCount int) error {
	seen := make(map[string]bool, len(declared))
	total := 0
	for _, b := range declared {
		if seen[b.name] {
			return fmt.Errorf("physical duplicate inventory family %s", b.name)
		}
		if !slices.Contains(p1PhysicalBuckets[:], b.name) {
			return fmt.Errorf("physical extra inventory family %s", b.name)
		}
		seen[b.name] = true
		total += b.rows
	}
	for _, name := range p1PhysicalBuckets {
		if !seen[name] {
			return fmt.Errorf("physical missing inventory family %s", name)
		}
	}
	if total != rowCount {
		return fmt.Errorf("physical inventory total %d != %d", total, rowCount)
	}
	return nil
}

func p1PhysicalCompare(t *testing.T, stage store_pebble.Stage, declared []p1PhysicalBucket, want, got []p1PhysicalRow) error {
	if err := p1PhysicalInventory(declared, len(want)); err != nil {
		return fmt.Errorf("%s: %w", stage, err)
	}
	wc, err := p1PhysicalCensus(want)
	if err != nil {
		return fmt.Errorf("%s expected: %w", stage, err)
	}
	gc, err := p1PhysicalCensus(got)
	if err != nil {
		return fmt.Errorf("%s observed: %w", stage, err)
	}
	var issues error
	for i, j := 0, 0; i < len(want) || j < len(got); {
		switch {
		case j == len(got) || (i < len(want) && bytes.Compare(want[i].key, got[j].key) < 0):
			family, _ := p1PhysicalFamily(want[i].key)
			issues = errors.Join(issues, fmt.Errorf("%s %s: physical missing key %x", stage, family, want[i].key))
			i++
		case i == len(want) || bytes.Compare(want[i].key, got[j].key) > 0:
			family, _ := p1PhysicalFamily(got[j].key)
			issues = errors.Join(issues, fmt.Errorf("%s %s: physical extra key %x", stage, family, got[j].key))
			j++
		default:
			if !bytes.Equal(want[i].value, got[j].value) {
				family, _ := p1PhysicalFamily(want[i].key)
				issues = errors.Join(issues, fmt.Errorf("%s %s: physical wrong value at %x: want %x got %x", stage, family, want[i].key, want[i].value, got[j].value))
			}
			i++
			j++
		}
	}
	wantTotal, gotTotal := 0, 0
	for _, bucket := range declared {
		wantCount, gotCount := wc[bucket.name], gc[bucket.name]
		wantTotal += wantCount.rows
		gotTotal += gotCount.rows
		t.Logf("%s %s: expected %d rows/%d bytes; scanned %d rows/%d bytes", stage, bucket.name,
			bucket.rows, bucket.bytes, gotCount.rows, gotCount.bytes)
		if wantCount != bucket.p1PhysicalCount || gotCount != bucket.p1PhysicalCount {
			issues = errors.Join(issues, fmt.Errorf("%s %s: physical count/bytes disagree: inventory %v, expected stream %v, scanned %v",
				stage, bucket.name, bucket.p1PhysicalCount, wantCount, gotCount))
		}
	}
	if wantTotal != len(want) || gotTotal != len(got) {
		return errors.Join(issues, fmt.Errorf("%s: physical census does not reconcile to the compared streams", stage))
	}
	t.Logf("%s: compared %d expected and %d observed data rows, excluding W", stage, wantTotal, gotTotal)
	return issues
}

// Called synchronously in the owner's callback, after ingest and before ACK.
// Each checkpoint is owned by one case and is closed before the callback exits.
func p1PhysicalScan(ctx context.Context, head *store_pebble.Head, dir string) (_ []p1PhysicalRow, _ []byte, err error) {
	if err := head.Checkpoint(filepath.Join(dir, "head-copy")); err != nil {
		return nil, nil, err
	}
	db, err := pebble.Open(filepath.Join(dir, "head-copy"), &pebble.Options{ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	it, err := db.NewIterWithContext(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("physical open iterator: %w", err)
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	var rows []p1PhysicalRow
	var witness []byte
	var previous []byte
	seenWitness := false
	for ok := it.First(); ok; ok = it.Next() {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		key := bytes.Clone(it.Key())
		if previous != nil && bytes.Compare(previous, key) >= 0 {
			return nil, nil, fmt.Errorf("physical iterator non-increasing key %x", key)
		}
		previous = key
		v, err := it.ValueAndErr()
		if err != nil {
			return nil, nil, fmt.Errorf("physical iterator value for %x: %w", key, err)
		}
		if bytes.Equal(key, []byte{'W'}) {
			seenWitness, witness = true, bytes.Clone(v)
			continue
		}
		rows = append(rows, p1PhysicalRow{key, bytes.Clone(v)})
	}
	if err := errors.Join(ctx.Err(), it.Error()); err != nil {
		return nil, nil, fmt.Errorf("physical iterator terminal: %w", err)
	}
	if !seenWitness {
		return nil, nil, errors.New("physical missing singleton W")
	}
	return rows, witness, nil
}

// A single witness entry corresponds to a top-level tag, not a split bucket.
// Compute from sorted expected rows and separately from unmodified scan rows.
func p1PhysicalWitnessFamilies(rows []p1PhysicalRow) []store_pebble.FamilyWitness {
	var result []store_pebble.FamilyWitness
	for len(rows) > 0 {
		family := rows[0].key[0]
		h := blake3.New()
		n := 0
		for n < len(rows) && rows[n].key[0] == family {
			r := rows[n]
			for _, b := range [][]byte{r.key, r.value} {
				_, _ = h.Write(binary.AppendUvarint(nil, uint64(len(b))))
				_, _ = h.Write(b)
			}
			n++
		}
		result = append(result, store_pebble.FamilyWitness{Family: family, Count: uint64(n), Digest: store_pebble.HeadDigest(h.Sum(nil))})
		rows = rows[n:]
	}
	return result
}

// This fixture writer uses wire primitives and labelled fixture records. It
// does not take graph.Node/Edge, load receipts, or call a store writer.
func p1PhysicalKey(prefix string, fields ...string) []byte {
	key := []byte(prefix)
	for _, f := range fields {
		key = append(key, strings.ReplaceAll(f, "\x00", "\x00\xff")...)
		key = append(key, 0, 0)
	}
	return key
}

func p1PhysicalStrings(b []byte, fields ...string) []byte {
	for _, s := range fields {
		b = append(binary.AppendUvarint(b, uint64(len(s))), s...)
	}
	return b
}

func p1PhysicalInts(b []byte, fields ...int) []byte {
	for _, i := range fields {
		b = binary.AppendVarint(b, int64(i))
	}
	return b
}

func p1PhysicalMeta(b []byte, frame []byte) []byte {
	if frame == nil {
		return append(b, 0)
	}
	return p1PhysicalStrings(append(b, 1), string(frame))
}

type p1PhysicalNode struct {
	id, kind, name, qual, path, lang, origin string
	sl, el, sc, ec                           int
	meta                                     []byte
}

func (n p1PhysicalNode) wire() []byte {
	v := p1PhysicalStrings([]byte{0x31}, n.id, n.kind, n.name, n.qual, n.path)
	v = p1PhysicalInts(v, n.sl, n.el, n.sc, n.ec)
	v = p1PhysicalStrings(v, n.lang, "", "", "", "", n.origin)
	return p1PhysicalMeta(append(v, 0, 0), n.meta)
}

type p1PhysicalEdge struct {
	from, to, kind, path, origin string
	line                         int
	bits                         uint64
	meta                         []byte
	unowned                      bool
}

func (e p1PhysicalEdge) wire() []byte {
	v := p1PhysicalStrings([]byte{0x32}, e.from, e.to, e.kind, e.path)
	v = binary.LittleEndian.AppendUint64(p1PhysicalInts(v, e.line), e.bits)
	v = p1PhysicalStrings(v, "", e.origin, "")
	v = p1PhysicalStrings(append(v, 0), "", "", "", "")
	return p1PhysicalMeta(append(v, 0, 0), e.meta)
}

func (e p1PhysicalEdge) idBytes() []byte {
	b := p1PhysicalKey("", e.from, e.kind, e.to, e.path)
	b = binary.BigEndian.AppendUint64(b, uint64(e.line)^(1<<63))
	b = append(b, p1PhysicalKey("", e.origin)...)
	d := blake3.Sum256(b)
	return d[:16]
}

func (e p1PhysicalEdge) directed(prefix string, fields ...string) []byte {
	b := binary.BigEndian.AppendUint64(p1PhysicalKey(prefix, fields...), uint64(e.line)^(1<<63))
	return append(b, e.idBytes()...)
}

// Counts are derived from labelled selected membership. The labels contain
// only content-free nodes, owned edges, and repo "". An adjacency-only edge
// belongs only in adjacency counts, never the materialized edge count.
func p1PhysicalGraph(nodes []p1PhysicalNode, edges, adjacencyOnly []p1PhysicalEdge, shapes []p1PhysicalRow) []p1PhysicalRow {
	var rows []p1PhysicalRow
	add := func(key []byte, value []byte) { rows = append(rows, p1PhysicalRow{key, value}) }
	c := map[string]int{}
	count := func(n int, fields ...string) { c[string(p1PhysicalKey("C", fields...))] += n }
	for _, n := range nodes {
		v, id := n.wire(), []byte(n.id)
		add(p1PhysicalKey("N", n.id), v)
		add(p1PhysicalKey("F", "", n.path, n.id), id)
		add(p1PhysicalKey("K", n.kind, n.id), id)
		add(p1PhysicalKey("R", "", n.id), id)
		add(p1PhysicalKey("M\x01", n.name, n.id), id)
		if n.qual != "" {
			add(p1PhysicalKey("M\x02", n.qual, n.id), id)
		}
		grams := map[string]bool{}
		folded := strings.ToLower(n.name)
		for i := range len(folded) {
			for j := i + 1; j <= min(i+3, len(folded)); j++ {
				grams[folded[i:j]] = true
			}
		}
		for gram := range grams {
			add(p1PhysicalKey("M\x03", gram, n.id), id)
		}
		add(p1PhysicalKey("M\x04", n.lang, n.id), id)
		add(p1PhysicalKey("M\x05", "", n.lang, n.id), id)
		add(p1PhysicalKey("M\x06", "", n.id), id)
		count(1, "nodes")
		count(1, "repo", "")
		count(1, "node kind", n.kind)
		count(1, "repo kind", "", n.kind)
		if n.lang != "" {
			count(1, "language", n.lang)
			count(1, "repo language", "", n.lang)
		}
		count(len(v), "repo node bytes", "")
	}
	adj := func(e p1PhysicalEdge) {
		count(1, "out total", e.from)
		count(1, "in total", e.to)
		count(1, "out kind", e.from, e.kind)
		count(1, "in kind", e.to, e.kind)
	}
	for _, e := range adjacencyOnly {
		adj(e)
	}
	for _, e := range edges {
		adj(e)
		value := e.wire()
		out := e.directed("E\x01", e.from)
		add(out, value)
		add(append(p1PhysicalKey("E\x02", e.to, e.kind), e.idBytes()...), value)
		if !e.unowned {
			add(append(p1PhysicalKey("E\x03", e.to, ""), e.idBytes()...), value)
		}
		add(e.directed("E\x04", e.from, e.kind), value)
		add(e.directed("E\x05", e.kind, e.from), out)
		count(1, "edges")
		count(1, "repo edges", "")
		count(1, "edge kind", e.kind)
		count(len(value), "repo edge bytes", "")
	}
	for _, row := range shapes {
		add(row.key, row.value)
		count(len(row.value), "repo node bytes", "")
	}
	for key, n := range c {
		add([]byte(key), binary.BigEndian.AppendUint64(nil, uint64(n)))
	}
	return rows
}

// These labels are for the seeded fixture cases only. The first offered
// reference wins by the fixture contract. Do not load p1StorageSeed here.
const (
	p1PhysicalAlpha    = "a.go::AlphaNeedleNeedle"
	p1PhysicalBeta     = "a.go::BetaNeedle"
	p1PhysicalLocal    = "a.go::AlphaNeedleNeedle::localMarker"
	p1PhysicalGone     = "gone.go::DepartedQuill"
	p1PhysicalCloneSig = "YppYCAJlmRHEQf+IpG8QTzDyFwMWcOoTUhCtGd0kcgr6qNaHQNP7FZxhNivP7nLVlUZ3FMsbvibGV38J5uQyBVnx0AgCDsIetlL+EWRR4RErYYgCl0+mCRYoojH33YEEYOdRB5AnNCnNtFUbS4ClAM0uJAoSKjUH5xJMN1Pt2AMhWrsn1MbOCaaxuxFwpa07YMRnJtwQHimoX58MrHK/LujWJUFqYnwJDNOpAD5pHhqGN4YVP201EWWSkRJn54W0idxoFU83YBPdemUZwkrgLNGtqTA5lOQ3HC7CG9wO1DNjwbUS7koSH8+Czg6PjhYDNMLSNmcBiTJg1esCRNw0Iw=="
)

var p1PhysicalShingles = [...]uint64{1, 3, 5, 7, 11, 13, 17, 19}

func p1PhysicalSeeded(v1, full, finalized bool) ([]p1PhysicalNode, []p1PhysicalEdge, []p1PhysicalEdge) {
	marker := 7
	if v1 {
		marker = 8
	}
	alphaMeta := []byte{0, 1, 2} // flat map; two entries in finalized case
	if finalized {
		alphaMeta = p1PhysicalStrings(alphaMeta, "clone_sig")
		alphaMeta = p1PhysicalStrings(append(alphaMeta, 2), p1PhysicalCloneSig)
	} else {
		alphaMeta[2] = 3
		alphaMeta = append(p1PhysicalStrings(alphaMeta, "clone_shingles"), 0x11, 8)
		for _, shingle := range p1PhysicalShingles {
			alphaMeta = binary.AppendUvarint(alphaMeta, shingle)
		}
		alphaMeta = p1PhysicalInts(append(p1PhysicalStrings(alphaMeta, "clone_tokens"), 4), 80)
	}
	alphaMeta = p1PhysicalInts(append(p1PhysicalStrings(alphaMeta, "revision_marker"), 4), marker)
	nodes := []p1PhysicalNode{
		{id: "a.go", kind: "file", name: "a.go", path: "a.go", lang: "go"},
		{id: p1PhysicalAlpha, kind: "function", name: "AlphaNeedleNeedle", path: "a.go", lang: "go", sl: 3, el: 6, meta: alphaMeta},
		{id: p1PhysicalBeta, kind: "function", name: "BetaNeedle", path: "a.go", lang: "go", sl: 8, el: 8},
	}
	if full {
		nodes = append(nodes, p1PhysicalNode{id: p1PhysicalLocal, kind: "local", name: "localMarker", path: "a.go", lang: "go", sl: 4, el: 4})
	}
	if !v1 {
		nodes = append(nodes,
			p1PhysicalNode{id: "gone.go", kind: "file", name: "gone.go", path: "gone.go", lang: "go"},
			p1PhysicalNode{id: p1PhysicalGone, kind: "function", name: "DepartedQuill", path: "gone.go", lang: "go", sl: 3, el: 3})
	}
	if !finalized {
		return nodes, nil, nil
	}
	m := append(p1PhysicalStrings([]byte{0, 1, 1}, "payload"), 8, 8)
	m = append(p1PhysicalStrings(m, "bool"), 3, 0)
	m = binary.LittleEndian.AppendUint64(append(p1PhysicalStrings(m, "float"), 6), 0x401c000000000000)
	m = append(p1PhysicalStrings(m, "integer"), 4, 14)
	m = p1PhysicalStrings(append(p1PhysicalStrings(m, "list"), 0x0a, 2, 2), "start")
	m = append(p1PhysicalStrings(append(m, 8, 1), "number"), 4, 18)
	m = append(p1PhysicalStrings(m, "null"), 1)
	m = append(p1PhysicalStrings(m, "signed"), 5, 14)
	m = p1PhysicalStrings(append(p1PhysicalStrings(m, "text"), 2), "7")
	m = append(p1PhysicalStrings(m, "unsigned"), 0x0c, 7)
	edges := []p1PhysicalEdge{
		{from: p1PhysicalAlpha, to: p1PhysicalBeta, kind: "references", path: "a.go", line: 4, bits: 0x3fe0000000000001, meta: m},
		{from: p1PhysicalAlpha, to: p1PhysicalBeta, kind: "references", path: "a.go", line: 5},
	}
	if !v1 {
		edges = append(edges, p1PhysicalEdge{from: p1PhysicalGone, to: p1PhysicalAlpha, kind: "references", path: "gone.go", line: 3})
	}
	contains := p1PhysicalEdge{from: "a.go", to: p1PhysicalAlpha, kind: "contains", path: "a.go", line: 3}
	if full {
		edges = append(edges, contains, p1PhysicalEdge{from: p1PhysicalAlpha, to: p1PhysicalLocal, kind: "references", path: "a.go", line: 4})
		return nodes, edges, nil
	}
	return nodes, edges, []p1PhysicalEdge{contains}
}

func p1PhysicalShingleRow() p1PhysicalRow {
	v := binary.LittleEndian.AppendUint64([]byte{1}, 80)
	for _, shingle := range p1PhysicalShingles {
		v = binary.LittleEndian.AppendUint64(v, shingle)
	}
	return p1PhysicalRow{p1PhysicalKey("A\x01", "", p1PhysicalAlpha), v}
}

func p1PhysicalFileRows(path, language string, source []byte, extractor [32]byte, extracted int) (p1PhysicalRow, p1PhysicalRow) {
	content := blake3.Sum256(source)
	h := p1PhysicalInts(p1PhysicalStrings([]byte{1, 'f'}, language), len(source))
	h = append(append(h, content[:]...), extractor[:]...)
	a := p1PhysicalInts(p1PhysicalStrings([]byte{1}, fmt.Sprintf("%x", content)), len(source), extracted)
	return p1PhysicalRow{p1PhysicalKey("H", path), h}, p1PhysicalRow{p1PhysicalKey("A\x03", "", path), append(a, 0)}
}

// The admitted file labels are fixed by the fixture, not read from H. Source
// bytes may be read from the sealed fixture inputs, not from a built store.
type p1PhysicalSource struct {
	path, language string
	body           []byte
}

func p1PhysicalInputRoot(files []p1PhysicalSource) store_pebble.HeadDigest {
	var root, held []string
	for _, f := range files {
		entry := fmt.Sprintf("%s\x00f%x\x01%s", path.Base(f.path), blake3.Sum256(f.body), f.language)
		if f.path == "testdata/held.py" {
			held = append(held, entry)
		} else if !strings.Contains(f.path, "/") {
			root = append(root, entry)
		} else {
			panic("unexpected path in original physical fixture")
		}
	}
	slices.Sort(held)
	if len(held) != 0 {
		root = append(root, fmt.Sprintf("testdata\x00d%x", blake3.Sum256([]byte(strings.Join(held, "\n")+"\n"))))
	}
	slices.Sort(root)
	return blake3.Sum256([]byte(strings.Join(root, "\n") + "\n"))
}

func p1PhysicalRecipe(frozen store_pebble.HeadDigest) store_pebble.HeadDigest {
	blob := []byte("gortex/rebuild/project-name/v10\x00tracked-set:0\x00dependency-exports:ABSENT\x00")
	blob = append(blob, 0, 0) // placeholder sources kept; external calls off
	blob = append(blob, "semantic:off\x00resolver-lsp:off\x00"...)
	blob = binary.BigEndian.AppendUint64(blob, math.Float64bits(0.95))
	blob = append(blob, frozen[:]...)
	base := [32]byte{2}
	blob = append(blob, base[:]...)
	return blake3.Sum256(append(blob, "p1storage"...))
}

func p1PhysicalVersion(input, recipe store_pebble.HeadDigest) store_pebble.HeadDigest {
	b := append(append([]byte(nil), input[:]...), recipe[:]...)
	b = append(b, "gortex/platform-catalog/v1\x00"...)
	return blake3.Sum256(binary.BigEndian.AppendUint32(b, 1))
}

// Fixture request sidecar: five common admitted files and one checked,
// non-parse go.mod. V0 adds gone.go; V1 adds a closed directory. The portable
// declaration of the root module and the explicit go.work miss follow the
// namespace. These are inputs to the request hash, not rows read from W.
func p1PhysicalFrozen(v1 bool, mod []byte) store_pebble.HeadDigest {
	b := []byte("gortex/build-inputs/v1\n")
	modHash := blake3.Sum256(mod)
	add := func(s string, args ...any) { b = fmt.Appendf(b, s+"\n", args...) }
	// Go encodes []byte path as padded base64, and [32]byte as decimal JSON array.
	jsonHash, err := json.Marshal(modHash)
	if err != nil {
		panic(err)
	}
	add(`{"kind":14,"path":"Z28ubW9k","classification":{"size":%d,"max_file_size":0,"prefix_bytes":%d,"prefix_digest":%s}}`, len(mod), len(mod), jsonHash)
	namespace := func(tag int, name string) {
		add(`{"kind":%d,"path":"%s"}`, tag, base64.StdEncoding.EncodeToString([]byte(name)))
	}
	for _, file := range []string{"a.go", "control.ts", "go.mod"} {
		namespace(5, file)
	}
	if !v1 {
		namespace(5, "gone.go")
	}
	for _, file := range []string{"handler.go", "observer.ts", "routes.go"} {
		namespace(5, file)
	}
	if v1 {
		namespace(6, "testdata")
	}
	namespace(10, ".")
	if v1 {
		namespace(5, "testdata/held.py")
		namespace(10, "testdata")
	}
	add(`{"kind":11,"path":"Z28ubW9k","present":true,"digest":%s,"config":{"root_claim":"example.org/p1storage","owner_module":"example.org/p1storage"}}`, jsonHash)
	namespace(11, "go.work")
	// The checked root TypeScript callers capture both absent alias configs.
	namespace(12, "jsconfig.json")
	namespace(12, "tsconfig.json")
	return blake3.Sum256(b)
}

// Each document must be labelled in expected row-id order. Terms are already
// lowercase ASCII FTS5 terms; repetitions in the literal are frequencies.
// This writer never takes a graph node or calls a tokenizer.
type p1PhysicalDoc struct {
	id, path, name, kind, terms string
	exact                       bool
}

func p1PhysicalSearch(docs []p1PhysicalDoc) []p1PhysicalRow {
	var rows []p1PhysicalRow
	add := func(key []byte, v []byte) { rows = append(rows, p1PhysicalRow{key, v}) }
	freqs := make([]map[string]int, len(docs))
	lengths := make([]int, len(docs))
	var tokens int
	paths := map[[2]string][]int{} // term, path -> selected fixture row IDs
	terms := map[string]bool{}
	df := map[string]int{}
	for i, d := range docs {
		id := i + 1
		words := strings.Fields(d.terms)
		lengths[i] = len(words)
		tokens += len(words)
		tf := map[string]int{}
		for _, term := range words {
			tf[term]++
		}
		freqs[i] = map[string]int{}
		v := p1PhysicalInts([]byte{0x51}, id, len(words))
		v = p1PhysicalStrings(append(v, 1), d.id, "", d.path, d.name, d.kind)
		v = p1PhysicalInts(v, len(tf))
		for _, term := range slices.Sorted(maps.Keys(tf)) {
			v = p1PhysicalInts(p1PhysicalStrings(v, term), tf[term])
			terms[term] = true
			group := [2]string{term, d.path}
			paths[group] = append(paths[group], id)
			for j := 1; j <= len(term); j++ {
				freqs[i][term[:j]] += tf[term]
			}
		}
		for p := range freqs[i] {
			df[p]++
		}
		add(binary.BigEndian.AppendUint64(p1PhysicalKey("S", "doc"), uint64(id)), v)
		if d.exact {
			add(p1PhysicalKey("S", "exact", "", d.name, d.id), []byte(d.id))
		}
	}
	add(p1PhysicalKey("S", "stats"), p1PhysicalStrings(p1PhysicalInts([]byte{0x53}, len(docs), tokens, len(docs), 1), ""))
	prefixIDs := map[string]int{}
	for i, prefix := range slices.Sorted(maps.Keys(df)) {
		p := i + 1
		prefixIDs[prefix] = p
		add(p1PhysicalKey("S", "prefix-df", prefix), p1PhysicalInts(nil, df[prefix], p))
	}
	for term := range terms {
		add(p1PhysicalKey("S", "term", "", term), []byte(term))
	}
	avg := float64(tokens) / float64(len(docs))
	for group, ids := range paths {
		if len(ids) > 128 {
			panic("physical fixture label would span more than one block")
		}
		maxima := map[int]float32{}
		for _, id := range ids {
			for prefix, n := range freqs[id-1] {
				// BM25 normalization, rounded upward to the next representable f32.
				freq := float64(n)
				numerator := float64(freq * float64(1.2+1.0))
				normalization := float64(0.75*float64(lengths[id-1])) / avg
				denominator := freq + float64(1.2*float64(0.25+normalization))
				f := numerator / denominator
				hi := float32(f)
				if float64(hi) < f {
					hi = math.Nextafter32(hi, float32(math.Inf(1)))
				}
				p := prefixIDs[prefix]
				maxima[p] = max(maxima[p], hi)
			}
		}
		prefixes := slices.Sorted(maps.Keys(maxima))
		width := byte(1)
		if len(prefixes) > 0 && prefixes[len(prefixes)-1] > 255 {
			width = 2
		}
		v := p1PhysicalInts([]byte{0x59, width}, len(prefixes))
		for _, p := range prefixes {
			if width == 1 {
				v = append(v, byte(p))
			} else {
				v = binary.LittleEndian.AppendUint16(v, uint16(p))
			}
			v = binary.LittleEndian.AppendUint32(v, math.Float32bits(maxima[p]))
		}
		v = p1PhysicalInts(v, len(ids))
		for _, id := range ids {
			ref := append(p1PhysicalInts([]byte{0x59}, id), 1)
			v = p1PhysicalStrings(v, string(ref))
		}
		key := p1PhysicalKey("S", "post", "", group[0], group[1])
		add(binary.BigEndian.AppendUint64(key, uint64(ids[0])), v)
	}
	return rows
}

type p1PhysicalCutWant struct {
	rows      []p1PhysicalRow
	inventory []p1PhysicalBucket
}

type p1PhysicalWant struct {
	input, recipe, frozen, version store_pebble.HeadDigest
	profile                        store_pebble.Profile
	incarnation                    string
	deferred                       []string
	isolation                      []store_pebble.RebuildIsolationDependency
	omitted                        uint64
	cuts                           [6]p1PhysicalCutWant
}

func (w p1PhysicalWant) checkWitness(got store_pebble.Witness, version store_pebble.HeadDigest, cut int) error {
	stage := p1PhysicalStages[cut]
	if got.Stage != stage || got.Input != w.input || got.Recipe != w.recipe || got.FrozenInputs != w.frozen || version != w.version ||
		got.Profile != w.profile || len(got.Dependencies) != 0 || got.UsesGitIgnorePolicy || got.PlatformCatalogRevision != 1 {
		return fmt.Errorf("%s: physical witness request identity differs: got input %x recipe %x frozen %x version %x profile %s",
			stage, got.Input, got.Recipe, got.FrozenInputs, version, got.Profile)
	}
	if cut < 2 {
		if got.Relations != nil {
			return fmt.Errorf("%s: physical early relations coverage", stage)
		}
	} else if got.Relations == nil || !got.Relations.IsolationChecked || !slices.Equal(w.deferred, got.Relations.DeferredLanguages) ||
		!slices.Equal(w.isolation, got.Relations.IsolationDependencies) {
		return fmt.Errorf("%s: physical relation witness coverage differs: %v", stage, got.Relations)
	}
	if cut < 3 {
		if got.Contracts != nil {
			return fmt.Errorf("%s: physical early contracts coverage", stage)
		}
	} else if got.Contracts == nil || got.Contracts.OmittedRecords != w.omitted {
		return fmt.Errorf("%s: physical contract witness coverage differs: %v", stage, got.Contracts)
	}
	var unsupported []store_pebble.UnsupportedFamily
	if cut >= 4 {
		for _, family := range []string{"analysis_cache", "blame", "churn", "content_search", "coverage", "releases"} {
			unsupported = append(unsupported, store_pebble.UnsupportedFamily{Family: family, Reason: "D64"})
		}
	}
	if !slices.Equal(unsupported, got.Unsupported) {
		return fmt.Errorf("%s: physical D64 witness coverage differs: %v", stage, got.Unsupported)
	}
	return nil
}

func p1PhysicalCheckCut(ctx context.Context, t *testing.T, head *store_pebble.Head, want p1PhysicalWant, cut int, digest store_pebble.HeadDigest) (err error) {
	stage := p1PhysicalStages[cut]
	got, record, err := head.ReconcilePublication(nil)
	if err != nil {
		return fmt.Errorf("%s: physical snapshot witness: %w", stage, err)
	}
	if record.Incarnation != want.incarnation || record.WitnessDigest != digest {
		return fmt.Errorf("%s: physical custody mismatch: witness %x incarnation %s", stage, record.WitnessDigest, record.Incarnation)
	}
	if err = want.checkWitness(got, record.Version, cut); err != nil {
		return err
	}
	checkpoint := t.TempDir()
	defer func() { err = errors.Join(err, os.RemoveAll(checkpoint)) }()
	actual, raw, err := p1PhysicalScan(ctx, head, checkpoint)
	if err != nil {
		return fmt.Errorf("%s: %w", stage, err)
	}
	if blake3.Sum256(raw) != digest {
		return fmt.Errorf("%s: physical checkpoint custody mismatch", stage)
	}
	caseWant := want.cuts[cut]
	if cut == 2 {
		_, edges, _ := p1PhysicalSeeded(false, true, true)
		elected := edges[0]
		key := elected.directed("E\x01", p1PhysicalAlpha)
		at, found := slices.BinarySearchFunc(actual, key, func(r p1PhysicalRow, key []byte) int {
			return bytes.Compare(r.key, key)
		})
		if !found {
			return errors.New("RED setup: elected outgoing row not present")
		}
		wire := actual[at].value
		oldLen := binary.AppendUvarint(nil, uint64(len(elected.meta)))
		pos := len(wire) - len(oldLen) - len(elected.meta)
		bad, wrong := []byte("\x07integer\x04\x0e"), []byte("\x07integer\x02\x01"+"7")
		if pos < 0 || !bytes.Equal(wire[pos:pos+len(oldLen)], oldLen) || !bytes.Equal(wire[pos+len(oldLen):], elected.meta) || bytes.Count(elected.meta, bad) != 1 {
			return errors.New("RED setup: expected typed integer frame not present")
		}
		frame := bytes.Replace(wire[pos+len(oldLen):], bad, wrong, 1)
		actual[at].value = append(binary.AppendUvarint(bytes.Clone(wire[:pos]), uint64(len(frame))), frame...)
	}
	t.Logf("%s: expected %d and scanned %d complete rows, including singleton W", stage, len(caseWant.rows)+1, len(actual)+1)
	if err := p1PhysicalCompare(t, stage, caseWant.inventory, caseWant.rows, actual); err != nil {
		return err
	}
	if witness := p1PhysicalWitnessFamilies(caseWant.rows); !slices.Equal(witness, got.Families) {
		return fmt.Errorf("%s: physical family witness differs from oracle: want %v got %v", stage, witness, got.Families)
	}
	if witness := p1PhysicalWitnessFamilies(actual); !slices.Equal(witness, got.Families) {
		return fmt.Errorf("%s: physical family witness differs from scan: scan %v witness %v", stage, witness, got.Families)
	}
	return nil
}

func p1PhysicalBuildAndCheck(t *testing.T, rev p1StorageRevision, want p1PhysicalWant) {
	t.Helper()
	var prior store_pebble.HeadDigest
	var next int
	head, path := buildP1StorageHead(t, rev, want.profile,
		func(ctx context.Context, head *store_pebble.Head, offer store_pebble.StageTables, digest store_pebble.HeadDigest) error {
			if next >= len(p1PhysicalStages) {
				return fmt.Errorf("physical extra stage %s", offer.Witness.Stage)
			}
			if expected := p1PhysicalStages[next]; offer.Witness.Stage != expected {
				return fmt.Errorf("physical expected stage %s, got %s", expected, offer.Witness.Stage)
			}
			if offer.Base != prior || offer.Incarnation != want.incarnation || digest == (store_pebble.HeadDigest{}) {
				return fmt.Errorf("%s: physical offer custody mismatch", offer.Witness.Stage)
			}
			if err := want.checkWitness(offer.Witness, offer.Witness.Version(), next); err != nil {
				return err
			}
			if err := p1PhysicalCheckCut(ctx, t, head, want, next, digest); err != nil {
				return err
			}
			prior, next = digest, next+1
			return nil
		})
	require.NoError(t, head.Close())
	require.Equal(t, len(p1PhysicalStages), next, "physical incomplete stage sequence")
	reopened, err := store_pebble.OpenHead(path, want.incarnation, want.profile)
	require.NoError(t, err)
	defer func() { require.NoError(t, reopened.Close()) }()
	require.NoError(t, p1PhysicalCheckCut(t.Context(), t, reopened, want, next-1, prior), "reopened physical search")
}

// Read just the edge-kind discriminator to select the scope extension. Rows
// outside the module/workspace projection are still counted in the scan.
// For E/05 the kind is in the key; for E/01-04 it is field 3 of the value.
func p1PhysicalEdgeKind(row p1PhysicalRow) (string, error) {
	if len(row.key) < 2 || row.key[0] != 'E' || row.key[1] < 1 || row.key[1] > 5 {
		return "", fmt.Errorf("physical bad edge key %x", row.key)
	}
	if row.key[1] == 5 {
		field, _, ok := bytes.Cut(row.key[2:], []byte{0, 0})
		if !ok || len(field) == 0 {
			return "", fmt.Errorf("physical missing indexed edge kind at %x", row.key)
		}
		return string(field), nil
	}
	if len(row.value) == 0 || row.value[0] != 0x32 {
		return "", fmt.Errorf("physical bad edge value format at %x", row.key)
	}
	b := row.value[1:]
	for i := 0; i < 3; i++ {
		length, width := binary.Uvarint(b)
		if width <= 0 || length > uint64(len(b)-width) {
			return "", fmt.Errorf("physical bad edge field at %x", row.key)
		}
		field := b[width : width+int(length)]
		if i == 2 {
			return string(field), nil
		}
		b = b[width+int(length):]
	}
	panic("unreachable edge discriminator")
}

func p1PhysicalModuleEdges() []p1PhysicalEdge {
	meta := p1PhysicalStrings([]byte{0, 1, 2}, "ecosystem")
	meta = p1PhysicalStrings(append(meta, 2), "npm", "member_dir")
	meta = p1PhysicalStrings(append(meta, 2), "packages/member")
	// The root Go manifest requires exactly example.org/p1-leaf v1.2.3.
	// The root npm manifest declares exactly packages/member. The exclude
	// example.org/p1-excluded v0.1.0 is not a Require. The other package is
	// present in the checkout but absent from the workspace declaration.
	return []p1PhysicalEdge{
		{from: "go.mod", to: "module::go:example.org/p1-leaf@v1.2.3", kind: "depends_on_module", path: "go.mod", line: 3, origin: "ast_resolved"},
		{from: "pkgws::npm:.", to: "packages/member/package.json", kind: "package_workspace_member", path: "package.json", origin: "ast_resolved", meta: meta},
	}
}

func p1PhysicalCheckModuleEdges(ctx context.Context, t *testing.T, head *store_pebble.Head, stage store_pebble.Stage, digest store_pebble.HeadDigest, started bool) (err error) {
	w, rec, err := head.ReconcilePublication(nil)
	if err != nil {
		return err
	}
	if w.Stage != stage || w.Profile != store_pebble.FullProfile || rec.Incarnation != "0198abcd-0123-7abc-8def-000000000005" || rec.WitnessDigest != digest {
		return fmt.Errorf("%s: physical modules custody mismatch", stage)
	}
	checkpoint := t.TempDir()
	defer func() { err = errors.Join(err, os.RemoveAll(checkpoint)) }()
	rows, raw, err := p1PhysicalScan(ctx, head, checkpoint)
	if err != nil {
		return err
	}
	if blake3.Sum256(raw) != digest {
		return fmt.Errorf("%s: physical module checkpoint custody mismatch", stage)
	}
	if _, err := p1PhysicalCensus(rows); err != nil {
		return err
	}
	if !slices.Equal(p1PhysicalWitnessFamilies(rows), w.Families) {
		return fmt.Errorf("%s: physical module witness differs from scan", stage)
	}
	var want, got []p1PhysicalRow
	seenOther := false
	for _, r := range rows {
		if bytes.Equal(r.key, p1PhysicalKey("N", "module::go:example.org/p1-excluded@v0.1.0")) {
			return fmt.Errorf("%s: physical excluded module exists at %x", stage, r.key)
		}
		if bytes.Equal(r.key, p1PhysicalKey("H", "packages/other/package.json")) {
			seenOther = true
		}
	}
	if !seenOther {
		return fmt.Errorf("%s: physical unlisted member control was not admitted", stage)
	}
	if started {
		for _, row := range p1PhysicalGraph(nil, p1PhysicalModuleEdges(), nil, nil) {
			if row.key[0] == 'E' {
				want = append(want, row)
			}
		}
		slices.SortFunc(want, func(a, b p1PhysicalRow) int { return bytes.Compare(a.key, b.key) })
	}
	for _, r := range rows {
		if r.key[0] != 'E' {
			continue
		}
		kind, err := p1PhysicalEdgeKind(r)
		if err != nil {
			return err
		}
		if kind == "depends_on_module" || kind == "package_workspace_member" {
			got = append(got, r)
		}
	}
	// Reuse the exact ordered merge with a complete projection inventory.
	// This scope extension supplements, not substitutes for, the original
	// fixture's expected full-head inventory.
	inventory, err := p1PhysicalDeclare(want)
	if err != nil {
		return err
	}
	return p1PhysicalCompare(t, stage, inventory, want, got)
}

func TestRebuildP1StoragePhysicalModules(t *testing.T) {
	var prior store_pebble.HeadDigest
	var at int
	head, dir := buildP1StorageModulesHead(t, func(ctx context.Context, head *store_pebble.Head, offer store_pebble.StageTables, digest store_pebble.HeadDigest) error {
		if at >= len(p1PhysicalStages) || p1PhysicalStages[at] != offer.Witness.Stage || offer.Base != prior ||
			offer.Incarnation != "0198abcd-0123-7abc-8def-000000000005" {
			return fmt.Errorf("physical module stage/custody mismatch at offer %d", at)
		}
		if err := p1PhysicalCheckModuleEdges(ctx, t, head, offer.Witness.Stage, digest, at >= 2); err != nil {
			return err
		}
		prior, at = digest, at+1
		return nil
	})
	require.NoError(t, head.Close())
	require.Len(t, p1PhysicalStages, at)
	reopened, err := store_pebble.OpenHead(dir, "0198abcd-0123-7abc-8def-000000000005", store_pebble.FullProfile)
	require.NoError(t, err)
	defer func() { require.NoError(t, reopened.Close()) }()
	require.NoError(t, p1PhysicalCheckModuleEdges(t.Context(), t, reopened, store_pebble.StageSearch, prior, true))
}

// Literal wire configuration for the original fixture. It records the
// default policy plus modules=false and clones=false/0.95, with Workers
// removed from identity (encoded as zero). It is not marshalled from Product
// settings. The test must set GORTEX_EVENT_BUS_DISABLE=1 before the build.
const p1PhysicalConfig = `{"Languages":null,"Exclude":null,"Include":null,"Workers":0,"SkipEmbed":null,"SkipSearch":null,"` +
	`IndexProse":true,"MaxFileSize":0,"MaxParseBytesInFlight":536870912,"IndexMinified":false,"IndexG` +
	`eneratedParsers":false,"CrashIsolation":false,"Merkle":false,"MaxExtractMillis":0,"SynthesizeExt` +
	`ernalCalls":null,"SynthesizeSpeculativeDispatch":null,"ScopedGlobalPasses":null,"AffectedByReres` +
	`olveMax":0,"Transforms":null,"Grammars":null,"Coverage":{"FunctionShape":{"Enabled":null,"Langua` +
	`ges":null},"Concurrency":{"Enabled":null,"Languages":null},"Constants":{"Enabled":null,"Language` +
	`s":null},"TypeShape":{"Enabled":null,"Languages":null},"Codegen":{"Enabled":null,"Languages":nul` +
	`l},"Todos":{"Enabled":null,"Tags":null,"MaxText":0},"Ownership":{"Enabled":null,"Languages":null` +
	`},"Licenses":{"Enabled":null,"Languages":null},"Modules":{"Enabled":false,"Languages":null},"Con` +
	`figs":{"Enabled":null,"Languages":null},"Flags":{"Enabled":null,"Recognizers":null},"Observabili` +
	`ty":{"Enabled":null,"Languages":null},"Pubsub":{"Enabled":null,"Languages":null},"SQL":{"Enabled` +
	`":null,"Dialect":"","Migrations":{"Paths":null,"Format":""},"ORM":{"Detect":null},"StringLiteral` +
	`s":{"Enabled":null,"MinConfidence":""}},"Fixtures":{"Enabled":null,"Languages":null},"CrossLangu` +
	`age":{"Enabled":null,"Languages":null},"Clones":{"Enabled":false,"Threshold":0.95}},"HTTPClientA` +
	`liases":null,"ExtractorPlugins":null,"FallbackChunkers":null,"EventBus":null,"Content":{"MaxDocu` +
	`mentBytes":10485760,"IndexData":false,"MaxDataBytes":67108864,"MaxImageBytes":0},"SkipUntrackedA` +
	`ssets":false}`

func p1PhysicalExtractor(language string) [32]byte {
	var base [32]byte
	domain, version := "gortex/rebuild/contract-parse\x00", byte(2)
	prefix := []byte{'r', 4, 0}
	switch language {
	case "go":
		base[0], domain, version = 1, "gortex/rebuild/contract-parse-receiver\x00", 6
		prefix = append(prefix, base[:]...)
		prefix = append(prefix, 0, 0) // no owners or Temporal aliases
	case "typescript":
		base[0], domain, version = 3, "gortex/rebuild/contract-parse-receiver\x00", 4
		prefix = append(prefix, base[:]...)
		prefix = append(prefix, 0) // no owners
	case "python":
		base[0] = 2
		prefix = append(prefix, base[:]...)
		prefix = append(prefix, 0) // no owners
	default:
		panic("language outside the original fixture")
	}
	ordinary := blake3.Sum256(prefix)
	b := append([]byte(domain), ordinary[:]...)
	b = append(b, 5) // portable contract parse-receipt format
	if language == "go" || language == "typescript" {
		b = append(b, 8) // receiver-checked capture
	}
	b = append(b, 4, 2, version, 0) // detached capture, post-extraction, language, no refinements
	b = p1PhysicalStrings(b, "contract-extraction-v1", "contract-dependencies-v1", "contract-records-v1")
	config := blake3.Sum256([]byte(`{"Settings":` + p1PhysicalConfig + `,"EventBus":null}`))
	return blake3.Sum256(append(b, config[:]...))
}

// These are source labels, not extracted receipts. The edge order is the
// raw emission order and intentionally precedes published edge election.
// The cold relation (resolved) projection is specified separately.
type p1PhysicalColdNode struct {
	p1PhysicalNode
	fields map[string]any
}

type p1PhysicalColdEdge struct {
	p1PhysicalEdge
	fields map[string]any
}

func p1PhysicalColdGo(file string) ([]p1PhysicalColdNode, []p1PhysicalColdEdge) {
	var nodes []p1PhysicalColdNode
	var edges []p1PhysicalColdEdge
	node := func(id, kind, name string, start, end int, fields map[string]any) {
		nodes = append(nodes, p1PhysicalColdNode{p1PhysicalNode{id: id, kind: kind, name: name, path: file, lang: "go", sl: start, el: end}, fields})
	}
	edge := func(from, to, kind string, line int, origin string, fields map[string]any) {
		edges = append(edges, p1PhysicalColdEdge{p1PhysicalEdge{from: from, to: to, kind: kind, path: file, line: line, origin: origin}, fields})
	}
	var owner, signature string
	var line int
	switch file {
	case "handler.go":
		owner, signature, line = "handler.go::Serve", "func Serve(w http.ResponseWriter, r *http.Request)", 9
		node(file, "file", file, 1, 12, nil)
	case "routes.go":
		owner, signature, line = "routes.go::Register", "func Register(m *http.ServeMux)", 5
		node(file, "file", file, 1, 8, nil)
	default:
		panic("not a cold Go fixture path")
	}
	importID := file + "::import::net/http"
	node(importID, "import", "http", 3, 3, map[string]any{"is_external": false, "path": "net/http"})
	edge(file, importID, "contains", 3, "", nil)
	edge(file, "unresolved::import::net/http", "imports", 3, "", nil)
	if file == "handler.go" {
		const ownerID = "handler.go::Payload"
		const fieldID = "handler.go::Payload.ID"
		node(ownerID, "type", "Payload", 5, 7, map[string]any{
			"search_qual_name": "Payload", "search_signature": "type Payload struct",
			"type_flavor": "struct", "visibility": "public",
		})
		edge(file, ownerID, "defines", 5, "", nil)
		node(fieldID, "field", "ID", 6, 6, map[string]any{
			"field_type": "string", "receiver": "Payload", "visibility": "public",
			"search_qual_name": "Payload.ID",
			// The field has no column span; its Go header continues to the next opening brace.
			"search_signature": "ID string } func Serve(w http.ResponseWriter, r *http.Request)",
		})
		edge(file, fieldID, "defines", 6, "", nil)
		edge(fieldID, ownerID, "member_of", 6, "", nil)
	}
	name := strings.SplitN(owner, "::", 2)[1]
	node(owner, "function", name, line, line+2, map[string]any{"signature": signature, "visibility": "public", "search_signature": signature, "search_qual_name": name})
	edge(file, owner, "defines", line, "", nil)
	param := func(name, typ string, i int) {
		id := owner + "#param:" + name
		node(id, "param", name, line, line, map[string]any{"position": i, "type": typ})
		edge(id, owner, "param_of", line, "ast_resolved", nil)
		edge(id, "unresolved::"+typ, "typed_as", line, "ast_inferred", nil)
	}
	if file == "handler.go" {
		param("w", "ResponseWriter", 0)
		param("r", "Request", 1)
		edge(owner+"#param:w", "unresolved::WriteJSON", "arg_of", 10, "ast_inferred", map[string]any{"arg_position": 0})
		edge("unresolved::extern::net/http::StatusCreated", "unresolved::WriteJSON", "arg_of", 10, "ast_inferred", map[string]any{"arg_position": 1})
		edge(owner, "unresolved::WriteJSON", "calls", 10, "", map[string]any{"arg_names": []string{"w", "StatusCreated", ""}, "callee": "WriteJSON", "return_usage": "discarded"})
		edge(owner, "unresolved::Payload", "instantiates", 10, "", nil)
		edge(file, "unresolved::string", "references", 6, "", nil)
		edge(owner, "unresolved::*.StatusCreated", "reads", 10, "", nil)
		// The bare-value tail omits one-letter lowercase identifiers.
		// The w input still appears in the earlier arg_of row.
		edge(owner, "unresolved::temporal-executor::Payload::ID", "calls", 10, "", map[string]any{"executor_type": "Payload", "executor_field": "ID", "executor_value": "p", "via": "temporal.executor-field"})
		// The qualified value is an ungated callback candidate. No declaration
		// matches it, and the callback pass does not delete the placeholder.
		edge(owner, "unresolved::fnvalue::StatusCreated", "references", 10, "speculative", map[string]any{
			"via": "callback_candidate", "fn_value_name": "StatusCreated", "fn_ref_lang": "go", "fn_value_ungated": true,
		})
	} else {
		param("m", "ServeMux", 0)
		const route = "string::route::POST /items"
		edge("unresolved::Serve", "unresolved::*.HandleFunc", "arg_of", 6, "ast_inferred", map[string]any{"arg_position": 1})
		edge(owner, "unresolved::*.HandleFunc", "calls", 6, "", map[string]any{"arg_names": []string{"POST /items", "Serve"}, "callee": "HandleFunc", "receiver_type": "ServeMux", "return_usage": "discarded"})
		node(route, "string", "POST /items", 0, 0, map[string]any{"context": "route", "value": "POST /items"})
		// The default-off observability pass drops non-pubsub emits edges.
		// It retains the route string node above.
		edge(owner, "unresolved::Serve", "reads", 6, "", nil)
	}
	return nodes, edges
}

// This writer has only the four value kinds in the two hand-labelled Go
// files. It deliberately refuses any type outside this fixture's alphabet.
func p1PhysicalColdMetadata(fields map[string]any) []byte {
	if len(fields) == 0 {
		return nil
	}
	b := binary.AppendUvarint([]byte{0, 1}, uint64(len(fields)))
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		b = p1PhysicalStrings(b, k)
		switch v := fields[k].(type) {
		case string:
			b = p1PhysicalStrings(append(b, 2), v)
		case bool:
			b = append(b, 3, 0)
			if v {
				b[len(b)-1] = 1
			}
		case int:
			b = p1PhysicalInts(append(b, 4), v)
		case []string:
			b = p1PhysicalStrings(binary.AppendUvarint(append(b, 7), uint64(len(v))), v...)
		default:
			panic(fmt.Sprintf("unexpected fixture field %s (%T)", k, v))
		}
	}
	return b
}

func p1PhysicalSHA(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

// Stable record digests cover the labelled facts before relation linking.
// Positions contribute only to the metadata digest. There is no doc, body,
// clone, source text or artifact metadata on these two fixture files.
func p1PhysicalDigestFields(b []byte, fields map[string]any) []byte {
	b = binary.AppendUvarint(b, uint64(len(fields)))
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		j, err := json.Marshal(fields[k])
		if err != nil {
			panic(err)
		}
		b = p1PhysicalStrings(b, k, string(j))
	}
	return b
}

func (n p1PhysicalColdNode) digest(positions bool) [32]byte {
	b := p1PhysicalStrings([]byte{'N'}, n.id, n.kind, n.name, n.qual, n.path)
	if positions {
		b = p1PhysicalInts(b, n.sl, n.el, n.sc, n.ec)
	} else {
		b = append(b, 0, 0, 0, 0)
	}
	b = p1PhysicalDigestFields(p1PhysicalStrings(b, n.lang), n.fields)
	b = p1PhysicalStrings(b, "", "", "", "", n.origin)
	return sha256.Sum256(p1PhysicalStrings(append(b, 0), `"0001-01-01T00:00:00Z"`))
}

func (e p1PhysicalColdEdge) digest(positions bool) [32]byte {
	b := p1PhysicalStrings([]byte{'E'}, e.from, e.to, e.kind, e.path)
	line := 0
	if positions {
		line = e.line
	}
	b = binary.AppendUvarint(p1PhysicalInts(b, line), e.bits)
	b = p1PhysicalStrings(b, "", e.origin, "")
	return sha256.Sum256(p1PhysicalDigestFields(append(b, 0, 0), e.fields))
}

func p1PhysicalStable(rows [][32]byte) string {
	slices.SortFunc(rows, func(a, b [32]byte) int { return bytes.Compare(a[:], b[:]) })
	var b []byte
	for _, d := range rows {
		b = append(b, d[:]...)
	}
	return p1PhysicalSHA(b)
}

func p1PhysicalColdLabels(file string, source []byte) ([]p1PhysicalNode, []p1PhysicalColdEdge) {
	nodes, edges := p1PhysicalColdGo(file)
	var metadata, semantic, imports, runtime, decls, hierarchy, shared [][32]byte
	for _, n := range nodes {
		d := n.digest(false)
		metadata = append(metadata, n.digest(true))
		semantic = append(semantic, d)
		switch n.kind {
		case "import":
			imports = append(imports, d)
		case "type":
			hierarchy = append(hierarchy, d)
			fallthrough
		case "field":
			shared = append(shared, d)
			fallthrough
		case "function":
			decls = append(decls, d)
		}
	}
	raw := binary.AppendUvarint(p1PhysicalStrings(nil, "raw-edge-vector-v1"), uint64(len(edges)))
	for _, e := range edges {
		m, d := e.digest(true), e.digest(false)
		metadata = append(metadata, m)
		semantic = append(semantic, d)
		raw = append(append(raw, 1), m[:]...)
		raw = append(raw, 0, 0, 0, 0) // no edge Context, ReturnUsage, Via, NameOnly fields
		switch e.kind {
		case "imports":
			imports = append(imports, d)
		case "calls", "reads", "emits":
			runtime = append(runtime, d)
		}
	}
	decl, imp, run := p1PhysicalStable(decls), p1PhysicalStable(imports), p1PhysicalStable(runtime)
	set := p1PhysicalStable(semantic)
	cfg := p1PhysicalSHA([]byte(`{"Settings":` + p1PhysicalConfig + `,"EventBus":null,"Extractor":"*languages.GoExtractor","Records":"contract-records-v1","ContractPolicy":"contract-extraction-v1","ExtractorVersion":6,"ExtractionPolicyVersion":2}`))
	contractInput := fmt.Sprintf(`{"Version":"contract-dependencies-v1","Config":"%s","Language":"go","Source":"%s","Declarations":"%s","Imports":"%s","Runtime":"%s","Constants":"%s","SharedDeclarations":"%s","CrossFile":false}`,
		cfg, p1PhysicalSHA(source), decl, imp, run, p1PhysicalSHA([]byte("null")), p1PhysicalStable(shared))
	anchor := map[string]any{
		"source_semantic_fingerprint":          set,
		"source_core_fingerprint":              set,
		"source_metadata_fingerprint":          p1PhysicalStable(metadata),
		"source_raw_edges_fingerprint":         "v1:" + p1PhysicalSHA(raw),
		"source_derived_decl_fingerprint":      decl,
		"source_derived_import_fingerprint":    imp,
		"source_derived_runtime_fingerprint":   run,
		"source_derived_artifact_fingerprint":  p1PhysicalSHA(nil),
		"source_derived_hierarchy_fingerprint": p1PhysicalStable(hierarchy),
		"contract_dependency_inputs":           contractInput,
	}
	nodes[0].fields = anchor
	out := make([]p1PhysicalNode, 0, len(nodes))
	for _, n := range nodes {
		n.meta = p1PhysicalColdMetadata(n.fields)
		out = append(out, n.p1PhysicalNode)
	}
	for i := range edges {
		edges[i].meta = p1PhysicalColdMetadata(edges[i].fields)
	}
	return out, edges
}

// Exact T and L layouts. The type declarations have one required member,
// neither repeated nor annotated with a JSON alias, comment or shape note.
type p1PhysicalShapeValue struct{ kind, name, typ string }

func (s p1PhysicalShapeValue) wire() []byte {
	b := p1PhysicalStrings([]byte{1}, s.kind)
	b = p1PhysicalInts(b, 1)
	b = p1PhysicalStrings(b, s.name, s.typ, "", "")
	return p1PhysicalInts(append(b, 1, 0), -1)
}

func p1PhysicalShape(id, kind, name, typ string) p1PhysicalRow {
	return p1PhysicalRow{p1PhysicalKey("T", id), append([]byte{1}, p1PhysicalShapeValue{kind, name, typ}.wire()...)}
}

func p1PhysicalHeldScopes() []p1PhysicalRow {
	return []p1PhysicalRow{
		{p1PhysicalKey("L", "a.go", "go", "python", "held-endpoint"), binary.BigEndian.AppendUint64(nil, 1)},
		{p1PhysicalKey("L", "handler.go", "go", "python", "held-scope"), binary.BigEndian.AppendUint64(nil, 1)},
		{p1PhysicalKey("L", "observer.ts", "typescript", "python", "held-scope"), binary.BigEndian.AppendUint64(nil, 1)},
		{p1PhysicalKey("L", "routes.go", "go", "python", "held-scope"), binary.BigEndian.AppendUint64(nil, 1)},
	}
}

// Contract rows use metadata v2, including a signed length for the map and
// typed list lengths. Only the tags required by this fixture are emitted.
func p1PhysicalContractFields(b []byte, fields map[string]any) []byte {
	b = p1PhysicalInts(b, len(fields))
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		b = p1PhysicalStrings(b, k)
		switch v := fields[k].(type) {
		case string:
			b = p1PhysicalStrings(append(b, 2), v)
		case bool:
			b = append(b, 3, 0)
			if v {
				b[len(b)-1] = 1
			}
		case int:
			b = p1PhysicalInts(append(b, 4), v)
		case float64:
			b = binary.LittleEndian.AppendUint64(append(b, 6), math.Float64bits(v))
		case []int:
			b = p1PhysicalInts(p1PhysicalInts(append(b, 0x0f), len(v)), v...)
		case map[string]any:
			b = p1PhysicalContractFields(append(b, 8), v)
		case p1PhysicalShapeValue:
			b = append(append(b, 0x0b), v.wire()...)
		default:
			panic(fmt.Sprintf("unexpected fixture contract field %s (%T)", k, v))
		}
	}
	return b
}

// The supported registration dispatches Serve, whose response literal is a
// Payload and whose checked status value is 201. The handler identity is not
// the route registration function. Contract ownership is separate from the
// pre-Contracts route string node and Go graph.
func p1PhysicalRoute() (p1PhysicalNode, []p1PhysicalEdge) {
	const (
		route  = "http::POST::/items"
		source = "handler.go::Serve"
		file   = "routes.go"
	)
	meta := map[string]any{
		"method": "POST", "path": "/items", "framework": "net/http",
		"original_path": "/items", "route_kind": "static",
		"response_type": "handler.go::Payload", "status_codes": []int{201},
		"schema_source":  "extracted",
		"response_shape": p1PhysicalShapeValue{"struct", "ID", "string"},
	}
	n := p1PhysicalNode{id: route, name: route, kind: "contract", path: file, lang: "contract", meta: p1PhysicalContractFields([]byte{0, 2}, map[string]any{
		"type": "http", "role": "provider", "symbol_id": source, "line": 6, "confidence": 0.95,
		"contract_meta": meta, "contract_owner_record": true,
	})}
	owner := map[string]any{
		"contract_owner_repo_prefix": "", "contract_owner_workspace": "", "contract_owner_project": "",
		"contract_owner_type": "http", "contract_owner_confidence": 0.95, "contract_owner_meta": meta, "contract_owner_symbol_id": source,
	}
	e := p1PhysicalEdge{from: source, to: route, kind: "provides", path: file, line: 6, meta: p1PhysicalContractFields([]byte{0, 2}, owner)}
	h := e
	h.kind = "handles_route"
	owner["contract_type"] = "http"
	h.meta = p1PhysicalContractFields([]byte{0, 2}, owner)
	return n, []p1PhysicalEdge{e, h}
}

// The source labels define term repetitions. Positions in this table define
// row IDs after profile selection, not order of extraction or installation.
func p1PhysicalDocs(v1, full bool) []p1PhysicalDoc {
	docs := []p1PhysicalDoc{
		{p1PhysicalAlpha, "a.go", "AlphaNeedleNeedle", "function", "alpha needle needle go", true},
		{p1PhysicalBeta, "a.go", "BetaNeedle", "function", "beta needle go", true},
		{"control.ts::CoverageAnchor", "control.ts", "CoverageAnchor", "constant", "coverage anchor control ts", true},
		{p1PhysicalGone, "gone.go", "DepartedQuill", "function", "departed quill gone go", true},
		{"handler.go::Payload", "handler.go", "Payload", "type", "payload handler go payload type payload struct", true},
		{"handler.go::Payload.ID", "handler.go", "ID", "field", "id handler go payload id id string func serve http response writer http request", true},
		{"handler.go::Serve", "handler.go", "Serve", "function", "serve handler go serve func serve http response writer http request", true},
	}
	if full {
		docs = append(docs,
			p1PhysicalDoc{"handler.go::Serve#param:r", "handler.go", "r", "param", "handler go", false},
			p1PhysicalDoc{"handler.go::Serve#param:w", "handler.go", "w", "param", "handler go", false},
		)
	}
	docs = append(docs,
		p1PhysicalDoc{"http::POST::/items", "routes.go", "http::POST::/items", "contract", "http post items routes go", true},
		p1PhysicalDoc{"observer.ts::ObserverProbe", "observer.ts", "ObserverProbe", "function", "observer probe observer ts", true},
		p1PhysicalDoc{"routes.go::Register", "routes.go", "Register", "function", "register routes go register func register http serve mux", true},
	)
	if full {
		docs = append(docs, p1PhysicalDoc{"routes.go::Register#param:m", "routes.go", "m", "param", "routes go", false})
	}
	docs = append(docs, p1PhysicalDoc{"string::route::POST /items", "routes.go", "POST /items", "string", "post items routes go", true})
	if v1 {
		docs = slices.DeleteFunc(docs, func(d p1PhysicalDoc) bool { return d.id == p1PhysicalGone })
		const path = p1PhysicalHeldPath
		docs = append(docs,
			p1PhysicalDoc{"annotation::python::router.post", path, "router.post", "type", "router post testdata held py testdata held router post router post partial response model payload", true},
			p1PhysicalDoc{path, path, path, "fixture", "testdata held py testdata held py", true},
			p1PhysicalDoc{path + "::Payload", path, "Payload", "type", "payload testdata held py testdata held payload class payload", true},
			p1PhysicalDoc{path + "::partial", path, "partial", "function", "partial testdata held py testdata held partial def partial payload payload payload", true},
			p1PhysicalDoc{path + "::router", path, "router", "variable", "router testdata held py testdata held router router api router", true},
		)
		if full {
			docs = append(docs, p1PhysicalDoc{path + "::partial#param:payload@0", path, "payload", "param", "payload testdata held py", false})
		}
		slices.SortFunc(docs, func(a, b p1PhysicalDoc) int { return strings.Compare(a.id, b.id) })
	}
	return docs
}

// Read the named sealed embed members, not the offer/admitted list or the
// receipt. These two early-cut expectations are used in every original run.
func p1PhysicalOriginalEarly(t *testing.T, rev p1StorageRevision, profile store_pebble.Profile) (p1PhysicalWant, []p1PhysicalNode) {
	t.Helper()
	v1, full := rev == p1StorageV1, profile == store_pebble.FullProfile
	paths := []string{"a.go", "control.ts", "handler.go", "observer.ts", "routes.go"}
	incarnation := "0198abcd-0123-7abc-8def-000000000001"
	if v1 {
		paths = append(paths, "testdata/held.py")
		incarnation = "0198abcd-0123-7abc-8def-000000000003"
		if !full {
			incarnation = "0198abcd-0123-7abc-8def-000000000004"
		}
	} else {
		paths = append(paths, "gone.go")
		if !full {
			incarnation = "0198abcd-0123-7abc-8def-000000000002"
		}
	}
	want := p1PhysicalWant{profile: profile, incarnation: incarnation}
	if v1 {
		want.deferred = []string{"python"}
		want.isolation = []store_pebble.RebuildIsolationDependency{
			{SupportedLanguage: "go", DeferredLanguage: "python"},
			{SupportedLanguage: "typescript", DeferredLanguage: "python"},
		}
		want.omitted = 2
	}
	var files []p1PhysicalSource
	var h, a []p1PhysicalRow
	nodes, _, _ := p1PhysicalSeeded(v1, full, false)
	for _, p := range paths {
		body := p1StorageSource(t, rev, p)
		language, extracted := "go", 0
		switch p {
		case "a.go":
			extracted = 4
		case "gone.go":
			extracted = 2
		case "control.ts":
			language, extracted = "typescript", 2
			nodes = append(nodes,
				p1PhysicalNode{id: p, kind: "file", name: p, path: p, lang: language},
				p1PhysicalNode{id: "control.ts::CoverageAnchor", kind: "constant", name: "CoverageAnchor", path: p, lang: language, sl: 1, el: 1},
			)
		case "observer.ts":
			language, extracted = "typescript", 2
			nodes = append(nodes,
				p1PhysicalNode{id: p, kind: "file", name: p, path: p, lang: language},
				p1PhysicalNode{id: "observer.ts::ObserverProbe", kind: "function", name: "ObserverProbe", path: p, lang: language, sl: 1, el: 1},
			)
		case "handler.go", "routes.go":
			expected, _ := p1PhysicalColdLabels(p, body)
			extracted = len(expected)
			for _, n := range expected {
				if n.kind != "param" || full {
					nodes = append(nodes, n)
				}
			}
		case "testdata/held.py":
			language = "python"
			held := p1PhysicalHeldNodes()
			extracted = len(held)
			for _, n := range held {
				if n.kind != "param" || full {
					n.meta = p1PhysicalColdMetadata(n.fields)
					nodes = append(nodes, n.p1PhysicalNode)
				}
			}
		}
		files = append(files, p1PhysicalSource{p, language, body})
		manifest, metadata := p1PhysicalFileRows(p, language, body, p1PhysicalExtractor(language), extracted)
		h, a = append(h, manifest), append(a, metadata)
	}
	want.input = p1PhysicalInputRoot(files)
	want.frozen = p1PhysicalFrozen(v1, p1StorageSource(t, rev, "go.mod"))
	want.recipe = p1PhysicalRecipe(want.frozen)
	want.version = p1PhysicalVersion(want.input, want.recipe)
	a = append(a, p1PhysicalShingleRow())
	p1PhysicalSetCut(t, &want, 0, h)
	rows := append(slices.Clone(h), a...)
	rows = append(rows, p1PhysicalGraph(nodes, nil, nil, nil)...)
	p1PhysicalSetCut(t, &want, 1, rows)
	return want, nodes
}

func p1PhysicalSetCut(t *testing.T, want *p1PhysicalWant, cut int, rows []p1PhysicalRow) {
	t.Helper()
	rows = slices.Clone(rows)
	slices.SortFunc(rows, func(a, b p1PhysicalRow) int { return bytes.Compare(a.key, b.key) })
	inventory, err := p1PhysicalDeclare(rows)
	require.NoError(t, err, "invalid expected cut %s", p1PhysicalStages[cut])
	want.cuts[cut] = p1PhysicalCutWant{rows: rows, inventory: inventory}
}

// This Python receipt keeps declarations in every published cut. The link
// holdout restores only its checked intra-file contains/defines edges.
const p1PhysicalHeldPath = "testdata/held.py"

func p1PhysicalHeldNodes() []p1PhysicalColdNode {
	const path = p1PhysicalHeldPath
	return []p1PhysicalColdNode{
		{p1PhysicalNode{id: path, kind: "fixture", name: path, path: path, lang: "python", sl: 1, el: 11}, map[string]any{"fixture": true}},
		{p1PhysicalNode{id: path + "::import::fastapi", kind: "import", name: "fastapi", path: path, lang: "python", sl: 1, el: 1}, map[string]any{"path": "fastapi", "is_external": true}},
		{p1PhysicalNode{id: path + "::Payload", kind: "type", name: "Payload", path: path, lang: "python", sl: 5, el: 6}, map[string]any{"visibility": "public", "type_flavor": "class", "search_signature": "class Payload:", "search_qual_name": "testdata.held.Payload"}},
		{p1PhysicalNode{id: path + "::partial", kind: "function", name: "partial", path: path, lang: "python", sl: 9, el: 10}, map[string]any{"signature": "def partial(...)", "visibility": "public", "search_signature": "def partial(payload: Payload) -> Payload:", "search_qual_name": "testdata.held.partial"}},
		{p1PhysicalNode{id: "annotation::python::router.post", kind: "type", name: "router.post", path: path, lang: "python", sl: 8, el: 8}, map[string]any{"kind": "annotation", "synthetic": true, "search_signature": "@router.post('/partial', response_model=Payload)", "search_qual_name": "testdata.held.router.post"}},
		{p1PhysicalNode{id: path + "::partial#param:payload@0", kind: "param", name: "payload", path: path, lang: "python", sl: 9, el: 9}, map[string]any{"type": "Payload", "position": 0}},
		{p1PhysicalNode{id: path + "::router", kind: "variable", name: "router", path: path, lang: "python", sl: 3, el: 3}, map[string]any{"search_signature": "router = APIRouter()", "search_qual_name": "testdata.held.router"}},
	}
}

func p1PhysicalHeldDeclaredEdges() []p1PhysicalEdge {
	const source = p1PhysicalHeldPath
	return []p1PhysicalEdge{
		{from: source, to: source + "::import::fastapi", kind: "contains", path: source, line: 1},
		{from: source, to: source + "::router", kind: "defines", path: source, line: 3},
		{from: source, to: source + "::Payload", kind: "defines", path: source, line: 5},
		{from: source, to: source + "::partial", kind: "defines", path: source, line: 9},
	}
}

func p1PhysicalHeldOmissions() []p1PhysicalRow {
	const file = p1PhysicalHeldPath
	// Decorator line 8 precedes its function on line 9: the raw owner is empty.
	// The held router reducer leaves the final route ID unknown. Both schema
	// references name one raw local type, so there is one additional omission.
	record := p1PhysicalInts(p1PhysicalStrings(nil, "", file, "", "http::POST::/partial", "provider"), 8)
	digest := sha256.Sum256(record)
	shape := sha256.Sum256(append(append([]byte("shape\x00"), digest[:]...), file+"::Payload"...))
	return []p1PhysicalRow{
		{append(p1PhysicalKey("O", "", file, "http", ""), digest[:]...), []byte{1}},
		{append(p1PhysicalKey("O", "", file, "http", ""), shape[:]...), []byte{1}},
	}
}

// These are the fixture-local settled targets. No producer resolver or
// database observation determines an expected name, key or edge payload.
func p1PhysicalGoEdges() ([]p1PhysicalEdge, uint64) {
	var out []p1PhysicalEdge
	var revisions uint64
	for _, file := range []string{"handler.go", "routes.go"} {
		_, rows := p1PhysicalColdGo(file)
		for _, row := range rows {
			e := row.p1PhysicalEdge
			switch {
			case e.kind == "imports":
				e.to = "external::net/http"
			case e.to == "unresolved::Payload":
				e.to = "handler.go::Payload"
			case e.to == "unresolved::string":
				e.to = "builtin::go::type::string"
			case e.to == "unresolved::Serve":
				e.to, e.kind = "handler.go::Serve", "references"
			case e.from == "unresolved::Serve" && e.kind == "arg_of" && e.path == "routes.go" && e.line == 6:
				// The same-site reads move binds Serve and refreshes this ArgOf source.
				e.from = "handler.go::Serve"
				revisions++
			}
			e.unowned = strings.HasPrefix(e.from, "unresolved::")
			e.meta = p1PhysicalColdMetadata(row.fields)
			out = append(out, e)
		}
	}
	return out, revisions
}

// Default omits rows for locals and parameters, including their adjacency.
// Structural/dataflow groups between kept endpoints retain adjacency counts.
func p1PhysicalPickEdges(edges []p1PhysicalEdge, full bool) (kept, adjacencyOnly []p1PhysicalEdge) {
	if full {
		return edges, nil
	}
	for _, e := range edges {
		if strings.Contains(e.from, "#param:") || strings.Contains(e.to, "#param:") {
			continue
		}
		switch e.kind {
		case "defines", "contains", "param_of", "returns", "reads", "arg_of":
			adjacencyOnly = append(adjacencyOnly, e)
		default:
			kept = append(kept, e)
		}
	}
	return kept, adjacencyOnly
}

func p1PhysicalEndpointCounts(kept, adjacent []p1PhysicalEdge) []p1PhysicalRow {
	var external, source uint64
	for _, group := range [][]p1PhysicalEdge{kept, adjacent} {
		for _, e := range group {
			if e.to == "external::net/http" {
				external++
			}
			if strings.HasPrefix(e.from, "unresolved::") {
				source++
			}
		}
	}
	var rows []p1PhysicalRow
	for _, c := range []struct {
		key string
		n   uint64
	}{
		{"external import endpoints", external},
		{"go dataflow source endpoints", source},
	} {
		if c.n > 0 {
			rows = append(rows, p1PhysicalRow{p1PhysicalKey("C", c.key), binary.BigEndian.AppendUint64(nil, c.n)})
		}
	}
	return rows
}

func p1PhysicalOriginalExpected(t *testing.T, rev p1StorageRevision, profile store_pebble.Profile) p1PhysicalWant {
	t.Helper()
	v1, full := rev == p1StorageV1, profile == store_pebble.FullProfile
	w, nodes := p1PhysicalOriginalEarly(t, rev, profile)
	seed, edges, adjacencyOnly := p1PhysicalSeeded(v1, full, true)
	copy(nodes, seed)
	cold, revisions := p1PhysicalGoEdges()
	if v1 {
		cold = append(cold, p1PhysicalHeldDeclaredEdges()...)
	}
	cold, coldAdj := p1PhysicalPickEdges(cold, full)
	edges = append(edges, cold...)
	adjacencyOnly = append(adjacencyOnly, coldAdj...)
	var carry []p1PhysicalRow
	for _, r := range w.cuts[1].rows {
		if r.key[0] == 'H' || r.key[0] == 'A' {
			carry = append(carry, r)
		}
	}
	if v1 {
		carry = append(carry, p1PhysicalHeldScopes()...)
	}
	carry = append(carry, p1PhysicalEndpointCounts(edges, adjacencyOnly)...)
	// Count the private source refresh before profile filtering. Normal target
	// or kind moves do not increment the identity-revision counter.
	carry = append(carry, p1PhysicalRow{p1PhysicalKey("C", "revisions"), binary.BigEndian.AppendUint64(nil, revisions)})
	p1PhysicalSetCut(t, &w, 2, append(slices.Clone(carry), p1PhysicalGraph(nodes, edges, adjacencyOnly, nil)...))
	route, routeEdges := p1PhysicalRoute()
	nodes, edges = append(nodes, route), append(edges, routeEdges...)
	shapes := []p1PhysicalRow{p1PhysicalShape("handler.go::Payload", "struct", "ID", "string")}
	if v1 {
		// Its declaration survives isolation; the held shape does not.
		carry = append(carry, p1PhysicalHeldOmissions()...)
	}
	contracts := append(slices.Clone(carry), p1PhysicalGraph(nodes, edges, adjacencyOnly, shapes)...)
	p1PhysicalSetCut(t, &w, 3, contracts)
	p1PhysicalSetCut(t, &w, 4, contracts)
	p1PhysicalSetCut(t, &w, 5, append(contracts, p1PhysicalSearch(p1PhysicalDocs(v1, full))...))
	return w
}

func TestRebuildP1StoragePhysical(t *testing.T) {
	t.Setenv("GORTEX_EVENT_BUS_DISABLE", "1")
	t.Setenv("GORTEX_FTS_STEMMING", "0")
	for _, tc := range []struct {
		name    string
		rev     p1StorageRevision
		profile store_pebble.Profile
	}{
		{"v0-full", p1StorageV0, store_pebble.FullProfile},
		{"v0-default", p1StorageV0, store_pebble.DefaultProfile},
		{"v1-full", p1StorageV1, store_pebble.FullProfile},
		{"v1-default", p1StorageV1, store_pebble.DefaultProfile},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p1PhysicalBuildAndCheck(t, tc.rev, p1PhysicalOriginalExpected(t, tc.rev, tc.profile))
		})
	}
}
