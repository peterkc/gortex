// Command gortex-hybrid-poc is a throwaway, offline parse/link experiment.
package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/gob"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zeebo/blake3"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
	_ "modernc.org/sqlite"
)

const outputBase = "/tmp/gxh/hybrid"

func init() {
	// Same interface payloads as parser/crashpool. Edge.Meta is excluded from
	// JSON, so gob is necessary to retain the resolver's extraction hints.
	gob.Register(map[string]any{})
	gob.Register([]any{})
	gob.Register([]string{})
	gob.Register([]int{})
	gob.Register([]map[string]string{})
	gob.Register([]map[string]any{})
}

type artifact struct {
	Path, Blob, Version, Prefix string
	Nodes                       []*graph.Node
	Edges                       []*graph.Edge
	ConstValues                 []parser.ConstValue
}

type fileRecord struct {
	Path            string  `json:"path"`
	Blob            string  `json:"blob"`
	Artifact        string  `json:"artifact"`
	SourceBytes     int64   `json:"source_bytes"`
	RawBytes        int64   `json:"raw_bytes"`
	CompressedBytes int64   `json:"compressed_bytes"`
	Seconds         float64 `json:"seconds"`
	Nodes           int     `json:"nodes"`
	Edges           int     `json:"edges"`
	Error           string  `json:"error,omitempty"`
}

type metrics struct {
	Stage        string         `json:"stage"`
	WallSeconds  float64        `json:"wall_seconds"`
	PeakRSSBytes int64          `json:"peak_rss_bytes"`
	Details      map[string]any `json:"details"`
}

type manifest struct {
	Version, Root, Prefix string
	Workers               int
	Files                 []fileRecord
	Metrics               metrics
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: gortex-hybrid-poc extract|link|compare|load|link-reduced|link-sqlite|identity|master|post [flags]")
	}
	fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
	source := fs.String("root", "/tmp/gxh/src", "read-only source checkout")
	reference := fs.String("reference", "/tmp/gxh/h/store.sqlite", "read-only schema 21 reference")
	prefix := fs.String("prefix", "src", "reference repository prefix")
	version := fs.String("version", "b36a02d0", "Gortex core revision used in artifact keys")
	workers := fs.Int("workers", runtime.NumCPU(), "parallel extractor workers")
	dir := fs.String("artifacts", outputBase+"/extract", "per-file artifact directory")
	linked := fs.String("graph", outputBase+"/linked.gob.gz", "full linked graph artifact")
	destination := fs.String("destination", outputBase+"/loaded.sqlite", "new graph-only SQLite file")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	switch args[0] {
	case "extract":
		if *workers < 1 {
			return errors.New("workers must be positive")
		}
		return extract(*source, *reference, *prefix, *version, *dir, *workers)
	case "link":
		return link(*dir, *linked)
	case "compare":
		return compare(*reference, *linked)
	case "load":
		return load(*linked, *destination)
	case "link-reduced":
		return linkReduced(*dir, *linked)
	case "link-sqlite":
		return linkSQLite(*dir, *destination, *linked)
	case "identity":
		return compareArtifacts(*reference, *linked)
	case "post":
		return postLink(*reference, *linked, *prefix)
	case "master":
		return buildMaster(*source, *reference, *destination)
	default:
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

func outputPath(path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(outputBase, abs)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return fmt.Errorf("output must be below %s: %s", outputBase, path)
	}
	// Reject symlink parents, including a pre-existing output directory.
	for p := abs; p != filepath.Dir(outputBase); p = filepath.Dir(p) {
		st, err := os.Lstat(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink output parent: %s", p)
		}
	}
	return nil
}

func readReference(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: abs, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	var schema int
	if err = db.QueryRow("PRAGMA user_version").Scan(&schema); err != nil {
		db.Close()
		return nil, err
	}
	if schema != 21 {
		db.Close()
		return nil, fmt.Errorf("reference schema %d, need 21", schema)
	}
	return db, nil
}

func writeJSON(path string, v any) error {
	if err := outputPath(path); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(b, '\n'))
	return errors.Join(werr, f.Close())
}

type countWriter struct {
	io.Writer
	n int64
}

func (w *countWriter) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.n += int64(n)
	return n, err
}

func writeArtifact(path string, a artifact) (raw, compressed int64, err error) {
	if err = outputPath(path); err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, 0, err
	}
	cw := &countWriter{Writer: f}
	gz, err := gzip.NewWriterLevel(cw, gzip.BestSpeed)
	if err != nil {
		f.Close()
		return 0, 0, err
	}
	rw := &countWriter{Writer: gz}
	encErr := gob.NewEncoder(rw).Encode(a)
	err = errors.Join(encErr, gz.Close(), f.Close())
	if err != nil {
		_ = os.Remove(path)
	}
	return rw.n, cw.n, err
}

func readArtifact(path string) (artifact, error) {
	var a artifact
	f, err := os.Open(path)
	if err != nil {
		return a, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return a, err
	}
	defer gz.Close()
	decoder := gob.NewDecoder(gz)
	if err := decoder.Decode(&a); err != nil {
		return a, err
	}
	for {
		var chunk artifact
		if err := decoder.Decode(&chunk); err == io.EOF {
			return a, nil // Reaching EOF also checks the gzip trailer.
		} else if err != nil {
			return a, err
		}
		a.Nodes = append(a.Nodes, chunk.Nodes...)
		a.Edges = append(a.Edges, chunk.Edges...)
	}
}

func finishMetrics(stage string, start time.Time, details map[string]any) (metrics, error) {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		return metrics{}, err
	}
	rss := usage.Maxrss
	if runtime.GOOS != "darwin" {
		rss *= 1024
	}
	return metrics{stage, time.Since(start).Seconds(), rss, details}, nil
}

func extract(root, reference, prefix, version, dir string, workers int) error {
	start := time.Now()
	if err := outputPath(dir); err != nil {
		return err
	}
	db, err := readReference(reference)
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.Query("SELECT file_path,content_hash FROM files WHERE view_gen=0 AND repo_prefix=? ORDER BY file_path", prefix)
	if err != nil {
		return err
	}
	var paths []string
	contentHashes := make(map[string]string)
	for rows.Next() {
		var p, hash string
		if err := rows.Scan(&p, &hash); err != nil {
			rows.Close()
			return err
		}
		if !strings.HasPrefix(p, prefix+"/") {
			rows.Close()
			return fmt.Errorf("unprefixed reference path: %s", p)
		}
		p = strings.TrimPrefix(p, prefix+"/")
		if !filepath.IsLocal(p) {
			rows.Close()
			return fmt.Errorf("nonlocal reference path: %s", p)
		}
		paths = append(paths, p)
		contentHashes[p] = hash
	}
	err = errors.Join(rows.Err(), rows.Close())
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		return errors.New("reference file set is empty")
	}
	git := exec.Command("git", "-C", root, "ls-files", "--stage", "-z")
	tracked, err := git.Output()
	if err != nil {
		return fmt.Errorf("git source blobs: %w", err)
	}
	blobs := make(map[string]string)
	for _, entry := range bytes.Split(tracked, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		parts := bytes.SplitN(entry, []byte{'\t'}, 2)
		if len(parts) != 2 {
			return errors.New("invalid git ls-files entry")
		}
		fields := strings.Fields(string(parts[0]))
		if len(fields) != 3 || fields[2] != "0" {
			return errors.New("source has unmerged git entries")
		}
		blobs[string(parts[1])] = fields[1]
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return err
	}
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	opts := parser.NewExtractionOptions(config.LoadLocalTemporalEnvHelpers(root))
	records := make([]fileRecord, len(paths))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				records[i] = extractFile(root, paths[i], blobs[paths[i]], contentHashes[paths[i]], prefix, version, dir, reg, opts)
			}
		}()
	}
	for i := range paths {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	var sourceBytes, rawBytes, compressedBytes int64
	var nodes, edges, failed int
	for _, r := range records {
		sourceBytes += r.SourceBytes
		rawBytes += r.RawBytes
		compressedBytes += r.CompressedBytes
		nodes += r.Nodes
		edges += r.Edges
		if r.Error != "" {
			failed++
		}
	}
	m, err := finishMetrics("extract", start, map[string]any{"files": len(paths), "failed": failed, "workers": workers, "source_bytes": sourceBytes, "raw_bytes": rawBytes, "compressed_bytes": compressedBytes, "nodes": nodes, "edges": edges})
	if err != nil {
		return err
	}
	if err := writeJSON(filepath.Join(dir, "manifest.json"), manifest{version, root, prefix, workers, records, m}); err != nil {
		return err
	}
	b, _ := json.Marshal(m)
	fmt.Println(string(b))
	if failed > 0 {
		return fmt.Errorf("%d files failed; see manifest", failed)
	}
	return nil
}

func extractFile(root, path, blob, contentHash, prefix, version, dir string, reg *parser.Registry, opts parser.ExtractionOptions) (r fileRecord) {
	start := time.Now()
	r.Path = path
	r.Blob = blob
	defer func() {
		r.Seconds = time.Since(start).Seconds()
		if p := recover(); p != nil {
			r.Error = fmt.Sprintf("extract panic: %v", p)
		}
	}()
	src, err := os.ReadFile(filepath.Join(root, path))
	if err != nil {
		r.Error = err.Error()
		return
	}
	r.SourceBytes = int64(len(src))
	if blob == "" {
		r.Error = "source is not tracked by Git"
		return
	}
	hash := blake3.Sum256(src)
	if contentHash == "" || fmt.Sprintf("%x", hash) != contentHash {
		r.Error = "source bytes do not match reference content hash"
		return
	}
	lang, ok := reg.DetectLanguageContent(path, src)
	if !ok {
		r.Error = "no detected language"
		return
	}
	ext, ok := reg.GetByLanguage(lang)
	if !ok {
		r.Error = "no extractor for " + lang
		return
	}
	src = bytes.TrimPrefix(src, []byte{0xef, 0xbb, 0xbf})
	result, err := parser.Extract(ext, path, src, opts)
	if result != nil {
		defer result.ReleaseTree()
	}
	if err != nil {
		r.Error = err.Error()
		return
	}
	if result == nil {
		r.Error = "extractor returned nil result"
		return
	}
	applyPrefix(result, prefix)
	key := sha256.Sum256([]byte(blob + "|" + path + "|" + version))
	r.Artifact = fmt.Sprintf("%x.gob.gz", key)
	a := artifact{Path: path, Blob: blob, Version: version, Prefix: prefix, Nodes: result.Nodes, Edges: result.Edges, ConstValues: result.ConstValues}
	r.RawBytes, r.CompressedBytes, err = writeArtifact(filepath.Join(dir, r.Artifact), a)
	if err != nil {
		r.Error = err.Error()
		return
	}
	r.Nodes = len(a.Nodes)
	r.Edges = len(a.Edges)
	return
}

// Minimal adapter for indexer.applyRepoPrefix, which is private. Extractors and
// resolver algorithms remain Gortex's own. This mutates a newly owned result.
func applyPrefix(r *parser.ExtractionResult, prefix string) {
	for _, n := range r.Nodes {
		n.ID = prefix + "/" + n.ID
		n.FilePath = prefix + "/" + n.FilePath
		n.RepoPrefix = prefix
		n.WorkspaceID = prefix
		n.ProjectID = prefix
	}
	for _, e := range r.Edges {
		e.From = prefix + "/" + e.From
		if !strings.HasPrefix(e.To, "unresolved::") {
			e.To = prefix + "/" + e.To
		}
		e.FilePath = prefix + "/" + e.FilePath
	}
	for i := range r.ConstValues {
		r.ConstValues[i].NodeID = prefix + "/" + r.ConstValues[i].NodeID
		r.ConstValues[i].FilePath = prefix + "/" + r.ConstValues[i].FilePath
	}
}

func link(dir, output string) error {
	start := time.Now()
	if err := outputPath(output); err != nil {
		return err
	}
	data, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return err
	}
	var m manifest
	if err := json.Unmarshal(data, &m); err != nil {
		return err
	}
	if len(m.Files) == 0 {
		return errors.New("empty extraction manifest")
	}
	g := graph.New()
	var readBytes int64
	for _, f := range m.Files {
		if f.Error != "" {
			return fmt.Errorf("refusing incomplete extraction: %s: %s", f.Path, f.Error)
		}
		if filepath.Base(f.Artifact) != f.Artifact {
			return errors.New("nonlocal artifact filename")
		}
		a, err := readArtifact(filepath.Join(dir, f.Artifact))
		if err != nil {
			return fmt.Errorf("load %s: %w", f.Path, err)
		}
		if a.Path != f.Path || a.Blob != f.Blob || a.Prefix != m.Prefix || a.Version != m.Version || len(a.Nodes) != f.Nodes || len(a.Edges) != f.Edges {
			return fmt.Errorf("artifact/manifest mismatch: %s", f.Path)
		}
		g.AddBatch(a.Nodes, a.Edges)
		readBytes += f.CompressedBytes
	}
	loadSeconds := time.Since(start).Seconds()
	beforeNodes, beforeEdges := len(g.AllNodes()), len(g.AllEdges())
	r := resolver.New(g)
	r.SetStampTerminal(true)
	resolveStart := time.Now()
	stats, err := r.ResolveAllContext(context.Background())
	if err != nil {
		return err
	}
	resolveSeconds := time.Since(resolveStart).Seconds()
	inferStart := time.Now()
	implements := r.InferImplements()
	overrides := r.InferOverrides()
	inferSeconds := time.Since(inferStart).Seconds()
	a := artifact{Version: m.Version, Prefix: m.Prefix, Nodes: g.AllNodes(), Edges: g.AllEdges()}
	saveStart := time.Now()
	raw, size, err := writeArtifact(output, a)
	if err != nil {
		return err
	}
	var cross []*graph.Edge
	counts := make(map[string]int)
	files := nodeFiles(a.Nodes)
	for _, e := range a.Edges {
		class := edgeClass(e, files)
		counts[class]++
		if class == "cross_file" {
			cross = append(cross, e)
		}
	}
	_, crossSize, err := writeArtifact(output+".links.gob.gz", artifact{Version: m.Version, Prefix: m.Prefix, Edges: cross})
	if err != nil {
		return err
	}
	saveSeconds := time.Since(saveStart).Seconds()
	details := map[string]any{"files": len(m.Files), "input_bytes": readBytes, "load_seconds": loadSeconds, "resolve_seconds": resolveSeconds, "infer_seconds": inferSeconds, "save_seconds": saveSeconds, "before_nodes": beforeNodes, "before_edges": beforeEdges, "nodes": len(a.Nodes), "edges": len(a.Edges), "edge_classes": counts, "resolve_stats": stats, "implements_added": implements, "overrides_added": overrides, "graph_raw_bytes": raw, "graph_bytes": size, "cross_file_edges": len(cross), "links_bytes": crossSize}
	met, err := finishMetrics("link", start, details)
	if err != nil {
		return err
	}
	if err := writeJSON(output+".metrics.json", met); err != nil {
		return err
	}
	b, _ := json.Marshal(met)
	fmt.Println(string(b))
	return nil
}

func nodeFiles(nodes []*graph.Node) map[string]string {
	out := make(map[string]string, len(nodes))
	for _, n := range nodes {
		out[n.ID] = n.FilePath
	}
	return out
}
func edgeClass(e *graph.Edge, files map[string]string) string {
	from, ok := files[e.From]
	if !ok {
		return "source_missing"
	}
	to, ok := files[e.To]
	if !ok {
		return "target_missing"
	}
	if from == to {
		return "same_file"
	}
	return "cross_file"
}
