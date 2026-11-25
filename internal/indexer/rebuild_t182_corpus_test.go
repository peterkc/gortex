//go:build linux

package indexer

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/contracts"
	"github.com/zzet/gortex/internal/fixtures"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

const t182AdmissionSHA = "1bd7756a06e3769fd4ee97f424ed2305e3ebf9c7435d96841180d09dd5511dec"
const t182Path = "eval/tests/test_config_properties.py"

var t182Pending = graph.EdgeIdentity{From: t182Path, To: "unresolved::import::config", FilePath: t182Path, Kind: graph.EdgeImports, Line: 16}
var t182Bound = graph.EdgeIdentity{From: t182Path, To: "bench/fixtures/di/fastapi/app/config/__init__.py", FilePath: t182Path, Kind: graph.EdgeImports, Line: 16}

// Selection is fixed by the exact admitted effective-language census, before
// any relation writes. This is the entire Imports family from admitted Go,
// JavaScript and TypeScript file callers, including deferred or external
// destinations. It does not establish selection of other D72 families.
type t182Comparison struct {
	FileMeta             map[string]graph.FileMetaRow
	Contracts            map[string][]contracts.Contract
	Imports              map[string][]graph.Edge   // actual native per-caller adjacency order
	CallerKinds          map[string]graph.NodeKind // includes admitted callers with no Imports
	Receiver             rebuildEvidenceReceiver
	Pending, Bound       *graph.Edge
	RawPending           *graph.Edge
	Counts               map[string]int
	ComparisonCharge     uint64
	NodeCount, EdgeCount int
	Wall                 time.Duration
}

func t182DetachedEdge(e *graph.Edge) (*graph.Edge, error) {
	if e == nil {
		return nil, nil
	}
	c := *e
	var err error
	c.Meta, err = copyRebuildFixtureMeta(e.Meta)
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// The comparison charge includes all independently held typed comparison
// payloads other than the receiver's independently enforced family caps.
const t182ComparisonLimit = uint64(256 << 20)

func (c *t182Comparison) charge(v any) error {
	left := t182ComparisonLimit - c.ComparisonCharge
	if err := t182Charge(reflect.ValueOf(v), &left, 0); err != nil {
		return fmt.Errorf("comparison cap: %w", err)
	}
	c.ComparisonCharge = t182ComparisonLimit - left
	return nil
}
func t182Find(g *graph.Graph, key graph.EdgeIdentity) (*graph.Edge, error) {
	var found *graph.Edge
	for _, e := range g.GetOutEdges(key.From) {
		if graph.EdgeIdentityFor(e) == key {
			if found != nil {
				return nil, fmt.Errorf("duplicate control key %+v", key)
			}
			var err error
			found, err = t182DetachedEdge(e)
			if err != nil {
				return nil, err
			}
		}
	}
	return found, nil
}

func t182Prelink(g *graph.Graph, reg *contracts.Registry, c *t182Comparison) error {
	rows, err := g.FileMetasForRepo("")
	if err != nil {
		return err
	}
	if len(rows) > t182ReceiptCountLimit {
		return fmt.Errorf("file metadata cap: %d", len(rows))
	}
	c.FileMeta = make(map[string]graph.FileMetaRow, len(rows))
	for _, r := range rows {
		if _, ok := c.FileMeta[r.FilePath]; ok {
			return fmt.Errorf("duplicate metadata %s", r.FilePath)
		}
		if err := c.charge(r); err != nil {
			return err
		}
		c.FileMeta[r.FilePath] = r
	}
	all := reg.ByRepo("")
	if len(all) > 100000 {
		return fmt.Errorf("prelink contracts row cap: %d", len(all))
	}
	c.Contracts = make(map[string][]contracts.Contract)
	for _, r := range all {
		if err := c.charge(r); err != nil {
			return err
		}
		r.Meta, err = copyRebuildFixtureMeta(r.Meta)
		if err != nil {
			return fmt.Errorf("contract %s: %w", r.ID, err)
		}
		c.Contracts[r.ID] = append(c.Contracts[r.ID], r)
	}
	c.RawPending, err = t182Find(g, t182Pending)
	if err != nil {
		return err
	}
	if c.RawPending == nil {
		return fmt.Errorf("prelink missing deferred positive control %+v", t182Pending)
	}
	bound, err := t182Find(g, t182Bound)
	if err != nil {
		return err
	}
	if bound != nil {
		return fmt.Errorf("control already bound before resolver")
	}
	return c.charge(c.RawPending)
}

func t182ReadImports(g *graph.Graph, c *t182Comparison, inputs map[string]t182Input, classifyFixtures bool) error {
	c.Imports = make(map[string][]graph.Edge)
	c.CallerKinds = make(map[string]graph.NodeKind)
	n, fixtureCount := 0, 0
	for _, path := range slices.Sorted(maps.Keys(inputs)) {
		in := inputs[path]
		if in.lang != "go" && in.lang != "typescript" && in.lang != "javascript" {
			continue
		}
		// Fixture classification changes the file kind in place. The caller
		// ID, path and every outgoing Imports row remain in the selection.
		want := graph.KindFile
		if classifyFixtures && fixtures.IsFixturePath(path) {
			want = graph.KindFixture
		}
		node := g.GetNode(path)
		if node == nil {
			return fmt.Errorf("selected file caller absent: %s (expected %s)", path, want)
		}
		if node.ID != path || node.FilePath != path || node.Kind != want || (want == graph.KindFixture && node.Meta["fixture"] != true) {
			return fmt.Errorf("selected file caller identity differs: %s expected kind=%s; got id=%q path=%q kind=%s fixture=%v", path, want, node.ID, node.FilePath, node.Kind, node.Meta["fixture"])
		}
		if err := c.charge(path); err != nil {
			return err
		}
		if err := c.charge(node.Kind); err != nil {
			return err
		}
		c.CallerKinds[path] = node.Kind
		if want == graph.KindFixture {
			fixtureCount++
		}
		seen := make(map[graph.EdgeIdentity]bool)
		for _, e := range g.GetOutEdges(path) {
			if e.Kind != graph.EdgeImports {
				continue
			}
			key := graph.EdgeIdentityFor(e)
			if seen[key] || e.FilePath != path {
				return fmt.Errorf("nonunique or foreign selected import %+v", key)
			}
			seen[key] = true
			n++
			if n > 100000 {
				return fmt.Errorf("selected Imports row cap")
			}
			if err := c.charge(e); err != nil {
				return err
			}
			v, err := t182DetachedEdge(e)
			if err != nil {
				return err
			}
			c.Imports[path] = append(c.Imports[path], *v)
		}
	}
	c.Counts["selected_import_rows"] = n
	c.Counts["selected_import_callers"] = len(c.Imports)
	c.Counts["selected_admitted_callers"] = len(c.CallerKinds)
	c.Counts["selected_fixture_callers"] = fixtureCount
	if n == 0 {
		return fmt.Errorf("empty selected imports")
	}
	return nil
}

func t182StreamSHA(f *os.File, n int64, want string) ([32]byte, error) {
	var sum [32]byte
	h := sha256.New()
	size, err := io.Copy(h, io.NewSectionReader(f, 0, n))
	if err != nil {
		return sum, err
	}
	copy(sum[:], h.Sum(nil))
	if size != n || fmt.Sprintf("%x", sum) != want {
		return sum, fmt.Errorf("stream SHA/size differs from P0 manifest: %s", f.Name())
	}
	return sum, nil
}

// The first call exits with only detached typed comparison values and one
// immutable receipt population. The next call constructs a fresh Graph and
// consumes the receipts. No Graph or Indexer pointer leaves this function.
func t182Arm(t *testing.T, root string, cfg config.IndexConfig, manifest map[string]string, p *t182Receipts, full bool) t182Comparison {
	t.Helper()
	start := time.Now()
	g := graph.New()
	registry := parser.NewRegistry()
	languages.RegisterAll(registry)
	idx := New(g, registry, cfg, zap.NewNop())
	defer idx.Close()
	idx.SetRootPath(root)
	idx.SetSemanticManager(nil)
	idx.SetResolverLSPHelper(nil)
	require.Nil(t, idx.SemanticManager())
	require.Nil(t, idx.resolver.LSPHelper())
	require.Nil(t, idx.embedder)
	require.False(t, idx.crashIsolationEnabled())
	require.False(t, idx.deferResolve.Load())
	if !full {
		idx.resolver.RebuildProjectionEvidenceSkip = &t182Pending
	}
	c := t182Comparison{Counts: make(map[string]int)}
	inputs := make(map[string]t182Input, 3258)
	// Only lightweight path/dispatch metadata, never a second fact population.
	var order []string
	issue := func(in t182Input, src []byte, extract func() (*parser.ExtractionResult, error)) (*parser.ExtractionResult, error) {
		if _, ok := inputs[in.path]; ok || len(inputs) >= t182ReceiptCountLimit {
			return nil, fmt.Errorf("duplicate input or path cap: %s", in.path)
		}
		if manifest[in.path] == "" {
			return nil, fmt.Errorf("unbound input %s", in.path)
		}
		inputs[in.path] = in
		order = append(order, in.path)
		c.Counts[in.mode]++
		c.Counts["lang:"+in.lang]++
		if !full {
			return p.replay(in, src)
		}
		f, err := extract()
		if err != nil || f == nil {
			f.ReleaseTree()
			return nil, fmt.Errorf("native extraction %s: %v", in.path, err)
		}
		if f.Tree != nil && (in.lang != "go" || len(src) == 0) {
			f.ReleaseTree()
			return nil, fmt.Errorf("unproved non-Go or empty tree lease: %s", in.path)
		}
		if err := p.capture(in, f); err != nil {
			f.ReleaseTree()
			return nil, err
		}
		c.Counts["native_extractions"]++
		if f.Tree != nil {
			c.Counts["original_go_trees"]++
		}
		return f, nil
	}
	idx.rebuildEvidenceByte = func(path, lang string, mtime int64, src []byte, extract func() (*parser.ExtractionResult, bool, error)) (*parser.ExtractionResult, bool, error) {
		in := t182Input{path: path, lang: lang, mode: "bytes", size: int64(len(src)), mtime: mtime, sum: sha256.Sum256(src)}
		// P0 export is independently verified before and after the arm. Native
		// transforms (none in this pinned config) precede this byte hook.
		// CRLF is accepted only if the actual transformed bytes match both arms.
		facts, err := issue(in, src, func() (*parser.ExtractionResult, error) {
			f, skipped, err := extract()
			if skipped && err == nil {
				err = fmt.Errorf("unexpected extraction skip")
			}
			return f, err
		})
		return facts, false, err
	}
	idx.rebuildEvidenceCorpusStream = func(path string, wf walkedFile, f *os.File, extract func(io.ReaderAt) (*parser.ExtractionResult, error)) (*parser.ExtractionResult, error) {
		if wf.path != filepath.Join(root, filepath.FromSlash(path)) {
			return nil, fmt.Errorf("literal stream path mismatch: %s", path)
		}
		sum, err := t182StreamSHA(f, wf.size, manifest[path])
		if err != nil {
			return nil, err
		}
		in := t182Input{path: path, lang: wf.lang, mode: "streaming", size: wf.size, mtime: wf.mtimeNano, sum: sum}
		facts, err := issue(in, nil, func() (*parser.ExtractionResult, error) { return extract(f) })
		if err != nil {
			return nil, err
		}
		if _, err := t182StreamSHA(f, wf.size, manifest[path]); err != nil {
			return nil, err
		}
		return facts, nil
	}
	idx.rebuildEvidenceCensus = &rebuildEvidenceColdCensus{
		observe: func(wf walkedFile, key, lang, mode string, r *parser.ExtractionResult, skipped bool, err error) {
			if err != nil || r == nil || skipped || extractionDispositionFor(r).omitSecondarySourceScans() {
				c.Counts["bad_dispatch"]++
				return
			}
			in, ok := inputs[key]
			if !ok || in.lang != lang || in.mode != mode || wf.path != filepath.Join(root, filepath.FromSlash(key)) {
				c.Counts["bad_dispatch"]++
			}
			c.Counts["observed"]++
		},
		finish: func(files []walkedFile, size, content []skippedFile, errs []IndexError, workers int, shadow, flush bool) error {
			if len(size)+len(content)+len(errs)+c.Counts["bad_dispatch"] != 0 || workers != 1 || shadow || flush || len(files) != 3258 || len(inputs) != len(files) || c.Counts["observed"] != len(files) {
				return fmt.Errorf("native admission mismatch: files=%d inputs=%d errors=%d size/content=%d/%d workers=%d shadow/flush=%t/%t counts=%v", len(files), len(inputs), len(errs), len(size), len(content), workers, shadow, flush, c.Counts)
			}
			h := sha256.New()
			for _, path := range slices.Sorted(maps.Keys(inputs)) {
				in := inputs[path]
				fmt.Fprintf(h, "%s\t%s\t%s\n", path, in.lang, in.mode)
			}
			if fmt.Sprintf("%x", h.Sum(nil)) != t182AdmissionSHA || c.Counts["lang:go"] != 2917 || c.Counts["bytes"] != 3221 || c.Counts["streaming"] != 37 {
				return fmt.Errorf("exact T165 admission mismatch: SHA=%x counts=%v", h.Sum(nil), c.Counts)
			}
			if err := p.checkPrevious(); err != nil {
				return err
			}
			if full {
				p.order = slices.Clone(order)
			} else if !slices.Equal(p.order, order) {
				return fmt.Errorf("native replay dispatch order differs")
			}
			return nil
		},
	}
	idx.rebuildEvidencePrelink = func(reg *contracts.Registry) error {
		if full && len(p.rows) != 3258 || !full && (len(p.rows) != 0 || p.bytes != 0) {
			return fmt.Errorf("receipt lifecycle mismatch full=%t remaining=%d charged=%d", full, len(p.rows), p.bytes)
		}
		if err := t182Prelink(g, reg, &c); err != nil {
			return err
		}
		if len(c.FileMeta) != c.Counts["bytes"] {
			return fmt.Errorf("byte metadata coverage %d != %d", len(c.FileMeta), c.Counts["bytes"])
		}
		for path, in := range inputs {
			row, ok := c.FileMeta[path]
			if ok != (in.mode == "bytes") || ok && int64(row.Size) != in.size {
				return fmt.Errorf("byte metadata missing, unexpected, or changed for %s", path)
			}
		}
		return nil
	}
	idx.rebuildEvidenceCapability = c.Receiver.Observe
	result, err := idx.IndexCtx(t.Context(), root)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Same(t, g, idx.graph)
	require.True(t, c.Receiver.Complete, "must observe native actual capability turn")
	require.NoError(t, p.checkPrevious())
	require.NoError(t, t182ReadImports(g, &c, inputs, cfg.Coverage.IsEnabled("fixtures")))
	require.Len(t, c.CallerKinds, 2955, "all T165 admitted Go/JS/TS callers, including no-Imports callers")
	require.Equal(t, 13, c.Counts["selected_fixture_callers"], "all T165 testdata Go/JS/TS callers")
	c.Pending, err = t182Find(g, t182Pending)
	require.NoError(t, err)
	c.Bound, err = t182Find(g, t182Bound)
	require.NoError(t, err)
	if full {
		require.Nil(t, c.Pending)
		require.NotNil(t, c.Bound)
	} else {
		require.Equal(t, c.RawPending, c.Pending)
		require.Nil(t, c.Bound)
	}
	c.NodeCount, c.EdgeCount = g.NodeCount(), g.EdgeCount()
	c.Wall = time.Since(start)
	t.Logf("T182 arm full=%t nodes=%d edges=%d counts=%v charged_receipts=%d comparison=%d elapsed=%s", full, c.NodeCount, c.EdgeCount, c.Counts, p.peak, c.ComparisonCharge, c.Wall)
	return c
}

// Pinned T175 native receipt (Gortex P0, config SHA in the receipt is
// over a recursively sorted JSON object, not Go's struct declaration order).
const t182ExpectedIndexConfig = `{"AffectedByReresolveMax":0,"Content":{"IndexData":false,"MaxDataBytes":67108864,"MaxDocumentBytes":10485760,"MaxImageBytes":0},"Coverage":{"Clones":{"Enabled":null,"Threshold":0},"Codegen":{"Enabled":null,"Languages":null},"Concurrency":{"Enabled":null,"Languages":null},"Configs":{"Enabled":null,"Languages":null},"Constants":{"Enabled":null,"Languages":null},"CrossLanguage":{"Enabled":null,"Languages":null},"Fixtures":{"Enabled":null,"Languages":null},"Flags":{"Enabled":null,"Recognizers":null},"FunctionShape":{"Enabled":null,"Languages":null},"Licenses":{"Enabled":null,"Languages":null},"Modules":{"Enabled":null,"Languages":null},"Observability":{"Enabled":null,"Languages":null},"Ownership":{"Enabled":null,"Languages":null},"Pubsub":{"Enabled":null,"Languages":null},"SQL":{"Dialect":"","Enabled":null,"Migrations":{"Format":"","Paths":null},"ORM":{"Detect":null},"StringLiterals":{"Enabled":null,"MinConfidence":""}},"Todos":{"Enabled":null,"MaxText":0,"Tags":null},"TypeShape":{"Enabled":null,"Languages":null}},"CrashIsolation":false,"EventBus":null,"Exclude":["vendor/**","node_modules/**","**/*_test.go","dist/**","*.pb.go",".venv","venv","env",".pyenv",".git",".claude/worktrees/**","results/**"],"ExtractorPlugins":null,"FallbackChunkers":null,"Grammars":null,"HTTPClientAliases":null,"Include":null,"IndexGeneratedParsers":false,"IndexMinified":false,"IndexProse":true,"Languages":["go","typescript","python","rust","java"],"MaxExtractMillis":0,"MaxFileSize":0,"MaxParseBytesInFlight":536870912,"Merkle":false,"ScopedGlobalPasses":null,"SkipEmbed":null,"SkipSearch":null,"SkipUntrackedAssets":false,"SynthesizeExternalCalls":null,"SynthesizeSpeculativeDispatch":null,"Transforms":null,"Workers":8}`
const t182ExpectedIndexConfigSHA = "5ca9b31599d9fd6c57eda2e93fc1ed69dff4a827392ee90049018bb8397b4a7a"

func t182CheckIndexConfig(t *testing.T, raw []byte) string {
	t.Helper()
	var want, got map[string]any
	require.NoError(t, json.Unmarshal([]byte(t182ExpectedIndexConfig), &want))
	require.NoError(t, json.Unmarshal(raw, &got))
	canonical, err := json.Marshal(got)
	require.NoError(t, err)
	// Compare the complete typed JSON object before hashing; the diff names
	// changed fields and includes both full public P0 config bodies.
	require.Equal(t, want, got, "T175 expected JSON: %s\nActual JSON: %s", t182ExpectedIndexConfig, canonical)
	digest := fmt.Sprintf("%x", sha256.Sum256(canonical))
	require.Equal(t, t182ExpectedIndexConfigSHA, digest)
	return digest
}

func TestT182IndexConfigPin(t *testing.T) {
	var cfg config.IndexConfig
	require.NoError(t, json.Unmarshal([]byte(t182ExpectedIndexConfig), &cfg))
	raw, err := json.Marshal(cfg)
	require.NoError(t, err)
	require.Equal(t, "88b1dd7310aa380f38a57ce6584121b577630ec9d690f316f6d35ec2c5d4c3f9", fmt.Sprintf("%x", sha256.Sum256(raw)), "struct order differs from sorted map order")
	require.Equal(t, t182ExpectedIndexConfigSHA, t182CheckIndexConfig(t, raw))
	var changed map[string]any
	require.NoError(t, json.Unmarshal(raw, &changed))
	changed["Workers"] = float64(1)
	mutated, err := json.Marshal(changed)
	require.NoError(t, err)
	require.NotEqual(t, t182ExpectedIndexConfigSHA, fmt.Sprintf("%x", sha256.Sum256(mutated)), "changed option must not match the pin")
}

func TestT182SelectedFixtureImports(t *testing.T) {
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	t.Setenv("GORTEX_STREAMING_FLUSH", "0")
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	const fixture, ordinary = "testdata/p.go", "p.go"
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "testdata"), 0700))
	writeFile(t, filepath.Join(root, fixture), "package p\nimport \"sync\"\nvar mutex sync.Mutex\n")
	writeFile(t, filepath.Join(root, ordinary), "package p\nfunc ordinary() {}\n")
	g := graph.New()
	registry := parser.NewRegistry()
	languages.RegisterAll(registry)
	cfg := config.Default().Index
	cfg.Workers = 1
	require.True(t, cfg.Coverage.IsEnabled("fixtures"))
	idx := New(g, registry, cfg, zap.NewNop())
	t.Cleanup(idx.Close)
	result, err := idx.IndexCtx(t.Context(), root)
	require.NoError(t, err)
	require.Empty(t, result.FailedFiles)
	inputs := map[string]t182Input{fixture: {path: fixture, lang: "go"}, ordinary: {path: ordinary, lang: "go"}}
	c := t182Comparison{Counts: make(map[string]int)}
	require.NoError(t, t182ReadImports(g, &c, inputs, true))
	require.Equal(t, map[string]graph.NodeKind{fixture: graph.KindFixture, ordinary: graph.KindFile}, c.CallerKinds)
	require.Len(t, c.Imports[fixture], 1)
	require.Equal(t, fixture, c.Imports[fixture][0].From)
	require.Equal(t, fixture, c.Imports[fixture][0].FilePath)
	require.Equal(t, 2, c.Imports[fixture][0].Line)
	require.Empty(t, c.Imports[ordinary])
	require.Equal(t, 2, c.Counts["selected_admitted_callers"])
	require.Equal(t, 1, c.Counts["selected_fixture_callers"])
	require.Equal(t, 1, c.Counts["selected_import_callers"])

	// No post-hoc dropping if a selected caller is absent or has the wrong kind.
	bad := t182Comparison{Counts: make(map[string]int)}
	require.ErrorContains(t, t182ReadImports(g, &bad, inputs, false), "selected file caller identity differs")
	inputs["missing.go"] = t182Input{path: "missing.go", lang: "go"}
	require.ErrorContains(t, t182ReadImports(g, &bad, inputs, true), "selected file caller absent: missing.go")
}

func TestT182NativeSameFactsCorpus(t *testing.T) {
	t.Setenv("GORTEX_SHADOW_MAX_FILES", "0")
	t.Setenv("GORTEX_STREAMING_FLUSH", "0")
	t.Setenv("GORTEX_PARSER_ISOLATION", "0")
	// The operator must supply an exclusive immutable export owned by this task.
	// Pre/post SHA checks detect drift, but cannot prove absence of transient writes.
	require.Equal(t, "exclusive-read-only-P0-export", os.Getenv("T182_SOURCE_OWNERSHIP"))
	root := rebuildCensusPath(t, "T182_CHECKOUT", true)
	manifestPath := rebuildCensusPath(t, "T182_MANIFEST", false)
	out := rebuildCensusPath(t, "T182_OUT", true)
	rel, err := filepath.Rel(root, out)
	require.NoError(t, err)
	require.False(t, rel == "." || filepath.IsLocal(rel), "output must be outside immutable input")
	pin := rebuildCensusPins[0]
	require.Equal(t, "gortex", pin.name)
	raw, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	require.Equal(t, pin.manifestSHA, fmt.Sprintf("%x", sha256.Sum256(raw)))
	var m rebuildCensusManifest
	require.NoError(t, json.Unmarshal(raw, &m))
	require.Equal(t, pin.commit, m.Commit)
	require.Equal(t, "330a76d56426ddd1a0b1c1c63c1e94416ab2768d09ee31de04b454a9a6ca7d28", m.ArchiveSHA256)
	require.Len(t, m.Files, 8117)
	verify := func() {
		_, rootSHA, err := rebuildCensusExport(root, m.Files)
		require.NoError(t, err)
		require.Equal(t, pin.inputRoot, rootSHA)
	}
	verify()
	require.Equal(t, "29cda5fd2b6fb92edde9f5755efa0d757e1ca0fabe1d71c6f874214b74f23484", m.Files[".gortex.yaml"])
	cfg, err := config.Load(filepath.Join(root, ".gortex.yaml"))
	require.NoError(t, err)
	require.Equal(t, 8, cfg.Index.Workers)
	require.Empty(t, cfg.Index.Transforms)
	original, err := json.Marshal(cfg.Index)
	require.NoError(t, err)
	originalConfigSHA := t182CheckIndexConfig(t, original)
	cfg.Index.Workers = 1
	cfg.Semantic.Enabled = false
	p := t182Receipts{}
	status := "incomplete"
	var full, masked t182Comparison
	defer func() {
		counts := func(c t182Comparison) map[string]any {
			return map[string]any{"counts": c.Counts, "nodes": c.NodeCount, "edges": c.EdgeCount, "file_meta": len(c.FileMeta), "contract_ids": len(c.Contracts), "receiver_methods": len(c.Receiver.Before.Methods), "receiver_fields": len(c.Receiver.Before.Fields), "receiver_writes": len(c.Receiver.Before.Writes), "receiver_calls": len(c.Receiver.Before.Calls), "receiver_direct": len(c.Receiver.Before.Direct), "receiver_before": len(c.Receiver.Before.Accesses), "receiver_after": len(c.Receiver.After), "actual_turn_completed": c.Receiver.Complete, "comparison_charge": c.ComparisonCharge, "wall_ns": c.Wall}
		}
		receipt := map[string]any{"status": status, "native_commit": rebuildProjectionNativeCommit, "input_commit": pin.commit, "manifest_sha256": pin.manifestSHA, "source_byte_root": pin.inputRoot, "admission_sha256": t182AdmissionSHA, "config": cfg.Index, "original_config_sha256": originalConfigSHA, "original_config_struct_sha256": fmt.Sprintf("%x", sha256.Sum256(original)), "scope": "one deferred Python Imports old-key suppression; Go/JS/TS file-caller Imports and receiver actual-turn projection only, no B2 or AC-54 parity", "full": counts(full), "suppressed": counts(masked), "original_extractions": p.files, "raw_nodes": p.rawNodes, "raw_edges": p.rawEdges, "replayed": p.replayed, "receipt_limit": t182ReceiptLimit, "receipt_peak_charge": p.peak, "receipt_remaining_charge": p.bytes, "fresh_go_tree": p.fresh, "control_old": t182Pending, "control_bound": t182Bound}
		// Public graph JSON omits Meta and numeric Confidence. Preserve them in
		// the compact saved positive-control evidence as well as the in-process checks.
		typed := func(e *graph.Edge) any {
			if e == nil {
				return nil
			}
			return map[string]any{"edge": e, "meta": e.Meta, "confidence": e.Confidence}
		}
		receipt["control_typed_rows"] = map[string]any{"full_prelink": typed(full.RawPending), "full_pending": typed(full.Pending), "full_bound": typed(full.Bound), "suppressed_prelink": typed(masked.RawPending), "suppressed_pending": typed(masked.Pending), "suppressed_bound": typed(masked.Bound)}
		b, e := json.MarshalIndent(receipt, "", "  ")
		if e != nil {
			t.Error(e)
			return
		}
		f, e := os.OpenFile(filepath.Join(out, "t182-native-same-facts.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if e != nil {
			t.Error(e)
			return
		}
		_, e = f.Write(b)
		if e != nil {
			t.Error(e)
		}
		if e = f.Close(); e != nil {
			t.Error(e)
		}
	}()
	full = t182Arm(t, root, cfg.Index, m.Files, &p, true)
	// Function exit and Close release the first Indexer. Only detached rows and
	// immutable receipts remain reachable; collect before constructing Graph 2.
	runtime.GC()
	verify()
	masked = t182Arm(t, root, cfg.Index, m.Files, &p, false)
	verify()
	require.EqualValues(t, 3258, p.files)
	require.EqualValues(t, 3258, p.replayed)
	require.Empty(t, p.rows)
	require.Zero(t, p.bytes)
	require.EqualValues(t, full.Counts["original_go_trees"], p.fresh.Calls)
	require.Positive(t, p.fresh.Calls)
	require.Zero(t, p.fresh.Nil)
	require.Zero(t, masked.Counts["native_extractions"])
	for _, q := range []struct {
		name string
		a, b any
	}{{"prelink FileMeta", full.FileMeta, masked.FileMeta}, {"whole typed prelink Contracts by ID", full.Contracts, masked.Contracts}, {"all selected caller identities and kinds", full.CallerKinds, masked.CallerKinds}, {"whole selected Imports in caller order", full.Imports, masked.Imports}, {"receiver actual input/output", full.Receiver, masked.Receiver}, {"deferred before-value", full.RawPending, masked.RawPending}} {
		require.True(t, reflect.DeepEqual(q.a, q.b), "T182 full/suppressed differ: %s", q.name)
	}
	require.Equal(t, full.RawPending, masked.Pending)
	require.NotNil(t, full.Bound)
	require.Nil(t, masked.Bound)
	status = "complete-scoped-same-facts-evidence"
	t.Logf("T182 complete same facts: %d receipts, selected Imports %d, receiver output %d, fresh Go trees %d CPU=%s wall=%s", p.replayed, full.Counts["selected_import_rows"], len(full.Receiver.After), p.fresh.Calls, p.fresh.CPU, p.fresh.Elapsed)
}
