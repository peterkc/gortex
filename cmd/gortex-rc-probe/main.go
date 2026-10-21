// Command gortex-rc-probe gathers local root-cause evidence only.
package main

import (
	"compress/gzip"
	"context"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/resolver"
)

type artifact struct {
	Nodes []*graph.Node
	Edges []*graph.Edge
}
type manifest struct {
	Files []struct{ Path, Artifact string }
}

var enc = json.NewEncoder(os.Stdout)

func emit(v any) {
	if err := enc.Encode(v); err != nil {
		panic(err)
	}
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
	err = gob.NewDecoder(gz).Decode(&a)
	return a, err
}
func selected(file string, line int) bool {
	return (strings.HasSuffix(file, "/review/prompt.go") && line == 70) ||
		(strings.HasSuffix(file, "/mcp/explore_owner_folding.go") && line == 288) ||
		(strings.HasSuffix(file, "/daemon-latency/main.go") && line == 467) ||
		(strings.HasSuffix(file, "/cmd/gortex/init.go") && line == 124) ||
		(strings.HasSuffix(file, "/parser/treesitter.go") && line == 252)
}
func caller() string {
	pcs := make([]uintptr, 12)
	n := runtime.Callers(2, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		if strings.Contains(f.Function, "/resolver.") {
			return fmt.Sprintf("%s:%d", f.Function, f.Line)
		}
		if !more {
			return ""
		}
	}
}
func logReindexes(backend string, batch []graph.EdgeReindex) {
	for _, r := range batch {
		if r.Edge != nil && selected(r.Edge.FilePath, r.Edge.Line) {
			emit(map[string]any{"backend": backend, "op": "reindex", "caller": caller(), "oldFrom": r.OldFrom, "oldTo": r.OldTo, "edge": r.Edge, "meta": r.Edge.Meta, "refresh": r.RefreshIdentity})
		}
	}
}
func logFound(backend string, ids []graph.EdgeIdentity, found map[graph.EdgeIdentity]*graph.Edge) {
	for _, id := range ids {
		if selected(id.FilePath, id.Line) {
			emit(map[string]any{"backend": backend, "op": "identity_lookup", "caller": caller(), "id": id, "found": found[id] != nil})
		}
	}
}

type tracedGraph struct{ *graph.Graph }

func (g *tracedGraph) ReindexEdges(batch []graph.EdgeReindex) {
	logReindexes("graph", batch)
	g.Graph.ReindexEdges(batch)
}
func (g *tracedGraph) FindEdgesByIdentities(ids []graph.EdgeIdentity) map[graph.EdgeIdentity]*graph.Edge {
	out := g.Graph.FindEdgesByIdentities(ids)
	logFound("graph", ids, out)
	return out
}
func (g *tracedGraph) GetEdgeCandidates(ep []graph.EdgeEndpoint, sites []graph.EdgeSite) graph.EdgeCandidateSet {
	out := g.Graph.GetEdgeCandidates(ep, sites)
	for _, site := range sites {
		for _, e := range out.Site(site.From, site.Line, site.Kind) {
			if selected(e.FilePath, e.Line) {
				emit(map[string]any{"backend": "graph", "op": "site_lookup", "caller": caller(), "edge": e, "meta": e.Meta})
			}
		}
	}
	return out
}

type tracedSQLite struct{ *store_sqlite.Store }

func (s *tracedSQLite) ReindexEdges(batch []graph.EdgeReindex) {
	logReindexes("sqlite", batch)
	s.Store.ReindexEdges(batch)
}
func (s *tracedSQLite) FindEdgesByIdentities(ids []graph.EdgeIdentity) map[graph.EdgeIdentity]*graph.Edge {
	out := s.Store.FindEdgesByIdentities(ids)
	logFound("sqlite", ids, out)
	return out
}
func (s *tracedSQLite) ReadUnresolvedEdgePage(ctx context.Context, scan graph.UnresolvedEdgeScan, after int64, rows, bytes int) (graph.UnresolvedEdgePage, error) {
	page, err := s.Store.ReadUnresolvedEdgePage(ctx, scan, after, rows, bytes)
	for _, e := range page.Edges {
		if selected(e.FilePath, e.Line) {
			emit(map[string]any{"backend": "sqlite", "op": "pending_page", "after": after, "high": scan.HighWaterID, "edge": e, "meta": e.Meta})
		}
	}
	return page, err
}
func trace(backend string) error {
	dir := "/tmp/gxh/hybrid/extract-final"
	data, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return err
	}
	var m manifest
	if err = json.Unmarshal(data, &m); err != nil {
		return err
	}
	var store graph.Store
	var disk *store_sqlite.Store
	if backend == "graph" {
		store = &tracedGraph{graph.New()}
	} else {
		path := "/tmp/gxh/rc1/trace.sqlite"
		if _, err = os.Stat(path); !os.IsNotExist(err) {
			return fmt.Errorf("destination exists or cannot stat: %v", err)
		}
		disk, err = store_sqlite.Open(path)
		if err != nil {
			return err
		}
		defer disk.Close()
		if !disk.BeginCoordinatedBulkLoad() {
			return fmt.Errorf("no bulk load")
		}
		store = &tracedSQLite{disk}
	}
	for _, f := range m.Files {
		a, err := readArtifact(filepath.Join(dir, f.Artifact))
		if err != nil {
			return err
		}
		if disk != nil {
			if err = disk.AddBatchChecked(a.Nodes, a.Edges); err != nil {
				return err
			}
		} else {
			store.AddBatch(a.Nodes, a.Edges)
		}
	}
	if disk != nil {
		if err = disk.EndCoordinatedBulkLoad(); err != nil {
			return err
		}
	}
	emit(map[string]any{"backend": backend, "op": "loaded", "nodes": store.NodeCount(), "edges": store.EdgeCount()})
	r := resolver.New(store)
	r.SetStampTerminal(true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	stats, err := r.ResolveAllContext(ctx)
	emit(map[string]any{"backend": backend, "op": "resolved", "stats": stats})
	if err != nil {
		return err
	}
	for _, e := range store.AllEdges() {
		if selected(e.FilePath, e.Line) {
			emit(map[string]any{"backend": backend, "op": "final", "edge": e, "meta": e.Meta})
		}
	}
	return nil
}
func export(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	d := gob.NewDecoder(gz)
	for {
		var a artifact
		err = d.Decode(&a)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		for _, e := range a.Edges {
			if e.Kind == graph.EdgeCalls || e.Kind == graph.EdgeImports || e.Kind == graph.EdgeReferences {
				emit(map[string]any{"edge": e, "meta": e.Meta})
			}
		}
	}
}
func convergence() {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "repo/a.go::f", Kind: graph.KindFunction, Language: "go", FilePath: "repo/a.go", RepoPrefix: "repo"})
	for _, to := range []string{"dep::example.com/lib::A", "dep::example.com/lib::B"} {
		g.AddEdge(&graph.Edge{From: "repo/a.go::f", To: to, Kind: graph.EdgeCalls, FilePath: "repo/a.go", Line: 1})
	}
	emit(map[string]any{"op": "before", "edges": g.EdgeCount()})
	n := resolver.SynthesizeExternalCalls(g, true)
	unique := map[graph.EdgeIdentity]bool{}
	rows := 0
	for _, e := range g.AllEdges() {
		rows++
		unique[graph.EdgeIdentityFor(e)] = true
	}
	emit(map[string]any{"op": "after", "retargeted": n, "edgeCount": g.EdgeCount(), "rawRows": rows, "uniqueIdentities": len(unique), "inRows": len(g.GetInEdges(g.AllEdges()[0].To))})
}
func raw(dir string) error {
	data, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return err
	}
	var m manifest
	if err = json.Unmarshal(data, &m); err != nil {
		return err
	}
	for _, f := range m.Files {
		if !strings.HasSuffix(f.Path, "parser/treesitter.go") && !strings.HasSuffix(f.Path, "graphview/materialize.go") && !strings.HasSuffix(f.Path, "audit/audit.service.ts") {
			continue
		}
		a, err := readArtifact(filepath.Join(dir, f.Artifact))
		if err != nil {
			return err
		}
		for _, e := range a.Edges {
			if (strings.HasSuffix(e.FilePath, "parser/treesitter.go") && (e.Line == 252 || e.Line == 312)) || (strings.HasSuffix(e.FilePath, "graphview/materialize.go") && e.Line == 666) || strings.HasSuffix(e.FilePath, "audit/audit.service.ts") {
				emit(map[string]any{"file": f.Path, "edge": e, "meta": e.Meta})
			}
		}
	}
	return nil
}
func order() {
	counts := map[string]int{}
	for run := 0; run < 12; run++ {
		g := graph.New()
		g.AddNode(&graph.Node{ID: "repo/caller/main.go", Kind: graph.KindFile, RepoPrefix: "repo", FilePath: "repo/caller/main.go", Language: "go"})
		for i := 0; i < 512; i++ {
			id := fmt.Sprintf("repo/p/f%03d.go", i)
			g.AddNode(&graph.Node{ID: id, Kind: graph.KindFile, RepoPrefix: "repo", FilePath: id, Language: "go"})
		}
		g.AddEdge(&graph.Edge{From: "repo/caller/main.go", To: "unresolved::import::example.com/p", Kind: graph.EdgeImports, FilePath: "repo/caller/main.go", Line: 1})
		r := resolver.New(g)
		r.ResolveAll()
		for _, e := range g.GetOutEdges("repo/caller/main.go") {
			if e.Kind == graph.EdgeImports {
				counts[e.To]++
			}
		}
	}
	emit(counts)
}
func main() {
	gob.Register(map[string]any{})
	gob.Register([]any{})
	gob.Register([]string{})
	gob.Register([]int{})
	gob.Register([]map[string]string{})
	gob.Register([]map[string]any{})
	var err error
	switch os.Args[1] {
	case "trace":
		err = trace(os.Args[2])
	case "export":
		err = export(os.Args[2])
	case "convergence":
		convergence()
	case "raw":
		err = raw(os.Args[2])
	case "order":
		order()
	default:
		err = fmt.Errorf("unknown mode")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
