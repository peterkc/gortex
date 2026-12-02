package indexer

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
)

const (
	w3K1Fixture     = "k1-call-occurrence"
	w3K1Manifest    = "2f8ccae5b1802f82ee2cfa63d37de0f510bca2b93019296ffe4a886c30daf50d"
	w3K1Go          = "internal/analysis/proxy_filter.go"
	w3K1TS          = "bench/fixtures/di/angular/src/app/users/users.service.ts"
	w3R53MiniDir    = "testdata/w3-r53-minicorpus"
	w3R53MiniCorpus = "gortex-r53-minicorpus"
	w3R53MiniCommit = "bac1db5d89d0b8fa2fa4a73628cefa98293e1e69"
)

type w3K1Key struct {
	FilePath string         `json:"file_path"`
	From     string         `json:"from"`
	To       string         `json:"to"`
	Kind     graph.EdgeKind `json:"kind"`
	Line     int            `json:"line"`
}

type w3K1ID struct {
	FilePath     string `json:"file_path"`
	EmittedIndex int    `json:"emitted_index"`
}

type w3K1Emission struct {
	w3K1Key
	Start          int             `json:"start"`
	End            int             `json:"end"`
	ASTOccurrence  string          `json:"ast_occurrence"`
	EmittedIndex   int             `json:"emitted_index"`
	EmissionOrder  int             `json:"emission_order"`
	SourceSHA256   string          `json:"source_sha256"`
	Row            json.RawMessage `json:"row"`
}

func (e w3K1Emission) id() w3K1ID { return w3K1ID{e.FilePath, e.EmittedIndex} }

type w3K1Row struct {
	w3K1Key
	Row        json.RawMessage `json:"row"`
	Occurrence *w3K1ID         `json:"occurrence,omitempty"`
}

type w3K1Claim struct {
	w3K1Emission
	OfferIndex int     `json:"offer_index"`
	RawIndex   int     `json:"raw_index"`
	RawOwner   *w3K1ID `json:"raw_selected_occurrence,omitempty"`
}

type w3K1Capture struct {
	mu           sync.Mutex
	pointers     map[*graph.Edge]w3K1ID
	orders       map[string]int
	err          error
	Inputs       map[string]string `json:"accepted_inputs"`
	Emissions    []w3K1Emission    `json:"emissions"`
	Offers       []w3K1Row         `json:"raw_offers"`
	Raw          []w3K1Row         `json:"native_raw_live"`
	Publication  []w3K1Row         `json:"publication"`
	Claims       []w3K1Claim       `json:"selected"`
	Writer       string            `json:"raw_writer"`
	Shadow       bool              `json:"shadow"`
	RawCuts      int               `json:"raw_cuts"`
	DrainedEdges int               `json:"drained_edges"`
}

func w3K1Digest(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }

func (c *w3K1Capture) row(edge *graph.Edge) w3K1Row {
	if edge == nil {
		return w3K1Row{Row: json.RawMessage("null")}
	}
	// Same full logical edge representation as the seed recorder, including
	// graph.Edge's non-JSON confidence and Meta fields.
	b, err := json.Marshal(struct {
		*graph.Edge
		ConfidenceBits uint64         `json:"confidence_bits"`
		Meta           map[string]any `json:"meta"`
	}{edge, math.Float64bits(edge.Confidence), edge.Meta})
	if err != nil {
		c.err = err
	}
	r := w3K1Row{w3K1Key: w3K1Key{edge.FilePath, edge.From, edge.To, edge.Kind, edge.Line}, Row: b}
	if id, found := c.pointers[edge]; found {
		r.Occurrence = &id
	}
	return r
}

func (c *w3K1Capture) emit(edge *graph.Edge, src []byte, kind string, start, end, index int) {
	if edge.FilePath != w3K1Go && edge.FilePath != w3K1TS {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.row(edge)
	order := c.orders[edge.FilePath]
	c.orders[edge.FilePath]++
	e := w3K1Emission{r.w3K1Key, start, end, kind, index, order, w3K1Digest(src), r.Row}
	if _, repeated := c.pointers[edge]; repeated {
		c.err = fmt.Errorf("K1_FOREIGN_IDENTITY: emission reused the edge pointer for %v", e.id())
	}
	c.pointers[edge] = e.id()
	c.Emissions = append(c.Emissions, e)
}

func (c *w3K1Capture) input(path, lang string, src []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, repeated := c.Inputs[path]; repeated {
		c.err = fmt.Errorf("repeated accepted %s input %s", lang, path)
	}
	c.Inputs[path] = w3K1Digest(src)
}

func (c *w3K1Capture) offer(writer string, edges []*graph.Edge) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Writer != "" && c.Writer != writer {
		c.err = fmt.Errorf("mixed raw parse writers: %s and %s", c.Writer, writer)
	}
	c.Writer = writer
	for _, edge := range edges {
		c.Offers = append(c.Offers, c.row(edge))
	}
}

// The seed raw-live cut is after parse writers finish and before resolution.
// Graph.AllEdges returns the resident *Edge. SQLite reads cannot return it.
func (c *w3K1Capture) raw(shadow bool, g graph.Store) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Shadow = shadow
	c.RawCuts++
	switch g.(type) {
	case *graph.Graph:
		if !shadow {
			c.err = fmt.Errorf("direct route used a memory graph at raw-live")
		}
	case *store_sqlite.Store:
		if shadow {
			c.err = fmt.Errorf("shadow route used SQLite at raw-live")
		}
	default:
		c.err = fmt.Errorf("foreign raw-live store %T", g)
	}
	for _, edge := range g.AllEdges() {
		c.Raw = append(c.Raw, c.row(edge))
	}
}

// Source oracle: these unique expressions come from the sealed source, not
// from edge metadata, the parse hook, a previous receipt, or raw-live rows.
var w3K1Sites = []struct{ file, caller, target, expression string }{
	{w3K1Go, "excludeProxyIDs", "unresolved::make", "make([]string, 0, len(ids))"},
	{w3K1Go, "excludeProxyIDs", "unresolved::len", "len(ids)"},
	{w3K1Go, "excludeProxyIDs", "unresolved::extern::github.com/zzet/gortex/internal/graph::IsProxyID", "graph.IsProxyID(id)"},
	{w3K1Go, "excludeProxyIDs", "unresolved::append", "append(out, id)"},
	{w3K1Go, "edgeTouchesProxy", "unresolved::extern::github.com/zzet/gortex/internal/graph::IsProxyID", "graph.IsProxyID(e.From)"},
	{w3K1Go, "edgeTouchesProxy", "unresolved::extern::github.com/zzet/gortex/internal/graph::IsProxyID", "graph.IsProxyID(e.To)"},
	{w3K1TS, "UsersService.findOne", "unresolved::*.get", "this.store.get(id)"},
	{w3K1TS, "UsersService.findAll", "unresolved::*.from", "Array.from(this.store.values())"},
	{w3K1TS, "UsersService.findAll", "unresolved::*.values", "this.store.values()"},
	{w3K1TS, "UsersService.create", "unresolved::*.set", "this.store.set(id, u)"},
}

func (c *w3K1Capture) check(key w3K1Key, observed w3K1Emission, k w3K1Claim, src []byte, expr string) error {
	start := bytes.Index(src, []byte(expr))
	if start < 0 || bytes.Count(src, []byte(expr)) != 1 || k.Start != start || k.End != start+len(expr) {
		return fmt.Errorf("K1_BAD_SPAN: %v span [%d,%d) does not identify %q", k.id(), k.Start, k.End, expr)
	}
	if k.ASTOccurrence != "call_expression" || k.SourceSHA256 != w3K1Digest(src) ||
		k.Line != bytes.Count(src[:start], []byte{'\n'})+1 || k.w3K1Key != key ||
		k.id() != observed.id() || k.EmittedIndex < 0 || k.EmissionOrder != observed.EmissionOrder ||
		!bytes.Equal(k.Row, observed.Row) {
		return fmt.Errorf("K1_FOREIGN_IDENTITY: %v is not the observed call_expression", k.id())
	}
	if k.OfferIndex < 0 || k.OfferIndex >= len(c.Offers) {
		return fmt.Errorf("K1_FOREIGN_IDENTITY: %v has no parse writer offer", k.id())
	}
	offer := c.Offers[k.OfferIndex]
	if offer.Occurrence == nil || *offer.Occurrence != k.id() || offer.w3K1Key != k.w3K1Key || !bytes.Equal(offer.Row, k.Row) {
		return fmt.Errorf("K1_FOREIGN_IDENTITY: %v does not own offer %d", k.id(), k.OfferIndex)
	}
	if k.RawIndex < 0 || k.RawIndex >= len(c.Raw) || c.Raw[k.RawIndex].w3K1Key != k.w3K1Key {
		return fmt.Errorf("K1_WRONG_WINNER: %v has a foreign raw-live row", k.id())
	}
	actual := c.Raw[k.RawIndex].Occurrence
	if !c.Shadow && actual == nil && k.RawOwner == nil {
		return nil // SQLite returns values, not the selected offer identity.
	}
	if !c.Shadow || actual == nil || k.RawOwner == nil || *actual != *k.RawOwner {
		return fmt.Errorf("K1_WRONG_WINNER: %v has an incorrect or unproved raw-live winner", k.id())
	}
	for _, row := range c.Offers {
		if row.Occurrence != nil && *row.Occurrence == *actual && row.w3K1Key == key {
			return nil
		}
	}
	return fmt.Errorf("K1_WRONG_WINNER: %v has no matching resident raw-live offer", k.id())
}

func TestW3K1NativeOccurrence(t *testing.T) {
	root, manifest := w3R53MiniFixture(t, w3K1Fixture)
	var spec struct {
		Files map[string]string `json:"files"`
	}
	input := w3R53MiniReadJSON(t, manifest, &spec)
	require.Equal(t, w3K1Manifest, w3K1Digest(input))
	exe, err := os.Executable()
	require.NoError(t, err)
	binary, err := os.Open(exe)
	require.NoError(t, err)
	hash := sha256.New()
	_, err = io.Copy(hash, binary)
	closeErr := binary.Close()
	require.NoError(t, err)
	require.NoError(t, closeErr)
	binarySHA := fmt.Sprintf("%x", hash.Sum(nil))
	archive := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(archive, "manifest.json"), input, 0600))
	for _, arm := range []struct{ route, fileLimit string }{
		{"shadow", "1000000"},
		{"direct", "0"},
		{"auto", ""},
	} {
		t.Run(arm.route, func(t *testing.T) {
			t.Setenv("GORTEX_SHADOW_MAX_FILES", arm.fileLimit)
			for _, key := range []string{"GORTEX_SHADOW_MAX_BYTES", "GORTEX_SHADOW_BUDGET_BYTES", "GORTEX_SHADOW_MAX_CONCURRENT", "GORTEX_STREAMING_FLUSH"} {
				t.Setenv(key, "")
			}
			g, err := store_sqlite.Open(filepath.Join(t.TempDir(), "native.sqlite"))
			require.NoError(t, err)
			defer func() { require.NoError(t, g.Close()) }()
			reg := parser.NewRegistry()
			languages.RegisterAll(reg)
			cfg := config.Default().Index
			cfg.Workers = 2
			cfg.SkipUntrackedAssets = false
			idx := New(g, reg, cfg, zap.NewNop())
			idx.SetRootPath(root)
			defer idx.Close()
			c := &w3K1Capture{pointers: make(map[*graph.Edge]w3K1ID), orders: make(map[string]int), Inputs: make(map[string]string)}
			languages.W3K1NativeCall = c.emit
			w3K1NativeObserver = &w3K1Observers{c.input, c.offer, c.raw, func(rows int) {
				c.mu.Lock()
				defer c.mu.Unlock()
				c.DrainedEdges += rows
			}}
			defer func() { languages.W3K1NativeCall, w3K1NativeObserver = nil, nil }()
			result, err := idx.IndexCtx(t.Context(), root)
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Empty(t, result.Errors)
			for _, e := range g.AllEdges() {
				c.Publication = append(c.Publication, c.row(e))
			}
			require.NoError(t, c.err)
			require.NotEmpty(t, c.Publication)
			require.Equal(t, 1, c.RawCuts)
			if arm.route != "auto" {
				require.Equal(t, arm.route == "shadow", c.Shadow)
			}
			if c.Shadow {
				require.Equal(t, "immediate-add-batch", c.Writer)
				require.Positive(t, c.DrainedEdges)
			} else {
				require.Equal(t, "direct-parse-add-batch", c.Writer)
				require.Zero(t, c.DrainedEdges)
			}
			for path, digest := range c.Inputs {
				require.Equal(t, spec.Files[path], digest, "foreign input %s", path)
			}
			for path, digest := range spec.Files {
				if path != "go.mod" {
					require.Equal(t, digest, c.Inputs[path], "missing parsed input %s", path)
				}
			}
			c.selectAndNegate(t, root)
			b, err := json.Marshal(struct {
				*w3K1Capture
				Schema      string `json:"schema"`
				Base        string `json:"base"`
				ManifestSHA string `json:"manifest_sha256"`
				Requested   string `json:"requested_path"`
				BinarySHA   string `json:"test_binary_sha256"`
				Go          string `json:"go"`
				GOOS        string `json:"goos"`
				GOARCH      string `json:"goarch"`
			}{c, "w3-k1-native-occurrence-v1", "1a742a090f940dfcd9469f7bebda56352fc5edf3", w3K1Manifest,
				arm.route, binarySHA, runtime.Version(), runtime.GOOS, runtime.GOARCH})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(archive, arm.route+".json"), append(b, '\n'), 0600))
		})
	}
	if !t.Failed() {
		w3K1Archive(t, archive)
	}
}

func (c *w3K1Capture) selectAndNegate(t *testing.T, root string) {
	t.Helper()
	used := make(map[w3K1ID]bool)
	for _, site := range w3K1Sites {
		src, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(site.file)))
		require.NoError(t, err)
		start := bytes.Index(src, []byte(site.expression))
		require.GreaterOrEqual(t, start, 0, site.expression)
		want := w3K1Key{site.file, site.file + "::" + site.caller, site.target,
			graph.EdgeCalls, bytes.Count(src[:start], []byte{'\n'}) + 1}
		var matching []w3K1Emission
		for _, e := range c.Emissions {
			if e.w3K1Key == want {
				matching = append(matching, e)
			}
		}
		require.NotEmpty(t, matching, "no native emission: %q", site.expression)
		// A same-line duplicate must have this site's actual byte span; it
		// must then join by pointer ID, never by the order of matching rows.
		var hits []w3K1Emission
		for _, e := range matching {
			if len(matching) == 1 || (e.Start == start && e.End == start+len(site.expression)) {
				hits = append(hits, e)
			}
		}
		require.Len(t, hits, 1, "K1_BAD_SPAN: missing or ambiguous occurrence %q", site.expression)
		e := hits[0]
		require.False(t, used[e.id()], "K1_FOREIGN_IDENTITY: %v", e.id())
		used[e.id()] = true
		k := w3K1Claim{w3K1Emission: e, OfferIndex: -1, RawIndex: -1}
		for i, row := range c.Offers {
			if row.Occurrence != nil && *row.Occurrence == e.id() {
				require.Equal(t, -1, k.OfferIndex, "duplicate occurrence offered: %v", e.id())
				k.OfferIndex = i
			}
		}
		for i, row := range c.Raw {
			if row.w3K1Key == e.w3K1Key {
				require.Equal(t, -1, k.RawIndex, "duplicate raw-live full key")
				k.RawIndex = i
				k.RawOwner = row.Occurrence
			}
		}
		require.NoError(t, c.check(want, e, k, src, site.expression))
		c.Claims = append(c.Claims, k)
		// Each RED alters one field of the actual observed claim and goes
		// through the exact validator used above. No bad claims are written.
		bad := k
		bad.End = 0
		require.ErrorContains(t, c.check(want, e, bad, src, site.expression), "K1_BAD_SPAN")
		bad.End = k.End + 1
		require.ErrorContains(t, c.check(want, e, bad, src, site.expression), "K1_BAD_SPAN")
		bad = k
		bad.ASTOccurrence = ""
		require.ErrorContains(t, c.check(want, e, bad, src, site.expression), "K1_FOREIGN_IDENTITY")
		bad = k
		bad.EmittedIndex++
		require.ErrorContains(t, c.check(want, e, bad, src, site.expression), "K1_FOREIGN_IDENTITY")
		bad = k
		bad.OfferIndex = (k.OfferIndex + 1) % len(c.Offers)
		require.ErrorContains(t, c.check(want, e, bad, src, site.expression), "K1_FOREIGN_IDENTITY")
		bad = k
		id := e.id()
		if k.RawOwner != nil && *k.RawOwner == id {
			id.EmittedIndex++
			for _, peer := range matching {
				if peer.id() != e.id() {
					id = peer.id() // Exercise the real, same-key losing offer.
					break
				}
			}
		}
		bad.RawOwner = &id
		require.ErrorContains(t, c.check(want, e, bad, src, site.expression), "K1_WRONG_WINNER")
	}
}

func w3R53MiniFixture(t *testing.T, fixture string) (root, manifest string) {
	t.Helper()
	dir := filepath.Join(w3R53MiniDir, fixture)
	manifest, err := filepath.Abs(filepath.Join(dir, "manifest.json"))
	require.NoError(t, err)
	var spec struct {
		Commit string            `json:"commit"`
		Corpus string            `json:"corpus"`
		Scope  string            `json:"scope"`
		Files  map[string]string `json:"files"`
	}
	w3R53MiniReadJSON(t, manifest, &spec)
	require.Equal(t, w3R53MiniCommit, spec.Commit)
	require.Equal(t, w3R53MiniCorpus, spec.Corpus)
	require.Equal(t, "supported", spec.Scope)
	require.NotEmpty(t, spec.Files)
	root, err = filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	src := os.DirFS(filepath.Join(dir, "src"))
	seen := 0
	require.NoError(t, fs.WalkDir(src, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !d.Type().IsRegular() || path == ".git" || strings.HasPrefix(path, ".git/") {
			return fmt.Errorf("unexpected fixture input %q", path)
		}
		b, err := fs.ReadFile(src, path)
		if err != nil {
			return err
		}
		if fmt.Sprintf("%x", sha256.Sum256(b)) != spec.Files[path] {
			return fmt.Errorf("fixture input digest or path changed: %q", path)
		}
		dest := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			return err
		}
		seen++
		return os.WriteFile(dest, b, 0600)
	}))
	require.Equal(t, len(spec.Files), seen, "fixture source inventory")
	return root, manifest
}

func w3R53MiniReadJSON(t *testing.T, path string, dst any) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, dst), "%s", path)
	return b
}

func w3K1Archive(t *testing.T, dir string) {
	t.Helper()
	var data bytes.Buffer
	z := gzip.NewWriter(&data)
	a := tar.NewWriter(z)
	require.NoError(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("fixture archive is not regular: %s", path)
		}
		name, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if err := a.WriteHeader(&tar.Header{Name: filepath.ToSlash(name), Mode: 0600, Size: info.Size()}); err != nil {
			return err
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		_, err = io.Copy(a, f)
		closeErr := f.Close()
		if err != nil {
			return err
		}
		return closeErr
	}))
	require.NoError(t, a.Close())
	require.NoError(t, z.Close())
	const chunk = 3072
	whole := data.Bytes()
	count := (len(whole) + chunk - 1) / chunk
	encoded := base64.StdEncoding.EncodedLen(len(whole))
	require.Positive(t, count)
	require.LessOrEqual(t, encoded, 1<<20, "native fixture encoded archive exceeds 1 MiB")
	fmt.Printf("W3_K1_CAPTURE_BEGIN native %d %d %x\n", count, encoded, sha256.Sum256(whole))
	for i := 0; i < count; i++ {
		part := whole[i*chunk : min((i+1)*chunk, len(whole))]
		fmt.Printf("W3_K1_CAPTURE_CHUNK native %d %x %s\n", i, sha256.Sum256(part), base64.StdEncoding.EncodeToString(part))
	}
	fmt.Printf("W3_K1_CAPTURE_END native %x\n", sha256.Sum256(whole))
}
