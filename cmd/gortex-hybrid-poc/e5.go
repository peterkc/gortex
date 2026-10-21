package main

import (
	"compress/gzip"
	"context"
	"encoding/gob"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/resolver"
	"go.uber.org/zap"
)

func extractionManifest(dir string) (manifest, error) {
	var m manifest
	data, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(data, &m); err != nil {
		return m, err
	}
	if len(m.Files) == 0 {
		return m, errors.New("empty extraction manifest")
	}
	for _, f := range m.Files {
		if f.Error != "" {
			return m, fmt.Errorf("incomplete extraction: %s: %s", f.Path, f.Error)
		}
		if filepath.Base(f.Artifact) != f.Artifact {
			return m, errors.New("nonlocal artifact filename")
		}
	}
	return m, nil
}

func extractionFile(dir string, m manifest, f fileRecord) (artifact, error) {
	a, err := readArtifact(filepath.Join(dir, f.Artifact))
	if err != nil {
		return a, err
	}
	if a.Path != f.Path || a.Blob != f.Blob || a.Prefix != m.Prefix || a.Version != m.Version || len(a.Nodes) != f.Nodes || len(a.Edges) != f.Edges {
		return a, fmt.Errorf("artifact/manifest mismatch: %s", f.Path)
	}
	return a, nil
}

// E5 corpus-specific admission: retain unresolved endpoints, all external
// attribution targets, and the settled edge evidence ResolveAll/inference use.
// There are no C# inputs; merging C# partial fragments would need full adjacency.
func resolverEdge(e *graph.Edge) bool {
	if strings.Contains(e.From, graph.UnresolvedMarker) || graph.IsUnresolvedTarget(e.To) {
		return true
	}
	for _, prefix := range []string{"dep::", "stdlib::", "external::"} {
		if strings.HasPrefix(e.To, prefix) || strings.Contains(e.To, "::"+prefix) {
			return true
		}
	}
	switch e.Kind {
	case graph.EdgeCalls, graph.EdgeReferences, graph.EdgeImports, graph.EdgeReExports,
		graph.EdgeMemberOf, graph.EdgeExtends, graph.EdgeImplements, graph.EdgeComposes,
		graph.EdgeOverrides, graph.EdgeProvides, graph.EdgeDefines:
		return true
	}
	return false
}

// Chunked gob keeps pass-through edge payloads out of the retained graph.
func writeReduced(output, dir string, m manifest, g *graph.Graph) (int, error) {
	if err := outputPath(output); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	gz, err := gzip.NewWriterLevel(f, gzip.BestSpeed)
	if err != nil {
		return 0, err
	}
	defer gz.Close()
	enc := gob.NewEncoder(gz)
	if err := enc.Encode(artifact{Version: m.Version, Prefix: m.Prefix, Nodes: g.AllNodes(), Edges: g.AllEdges()}); err != nil {
		return 0, err
	}
	count := 0
	for _, record := range m.Files {
		a, err := extractionFile(dir, m, record)
		if err != nil {
			return count, err
		}
		kept, _ := graph.FilterStructuralEdgeViolations(a.Edges)
		var edges []*graph.Edge
		for _, e := range kept {
			if !resolverEdge(e) {
				edges = append(edges, e)
			}
		}
		count += len(edges)
		if err := enc.Encode(artifact{Edges: edges}); err != nil {
			return count, err
		}
	}
	return count, errors.Join(gz.Close(), f.Close())
}

func reportMetrics(stage, output string, start time.Time, details map[string]any) error {
	m, err := finishMetrics(stage, start, details)
	if err != nil {
		return err
	}
	if err := writeJSON(output+".metrics.json", m); err != nil {
		return err
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	fmt.Println(string(b))
	return nil
}

func resolveStore(g graph.Store, timeout time.Duration) (*resolver.ResolveStats, float64, float64, int, int, error) {
	r := resolver.New(g)
	r.SetStampTerminal(true)
	logger, err := zap.NewDevelopment()
	if err != nil {
		return nil, 0, 0, 0, 0, err
	}
	r.SetLogger(logger)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	t := time.Now()
	stats, err := r.ResolveAllContext(ctx)
	seconds := time.Since(t).Seconds()
	if err != nil {
		return stats, seconds, 0, 0, 0, err
	}
	t = time.Now()
	implements, overrides := r.InferImplements(), r.InferOverrides()
	return stats, seconds, time.Since(t).Seconds(), implements, overrides, nil
}

func linkReduced(dir, output string) error {
	start := time.Now()
	if err := outputPath(output); err != nil {
		return err
	}
	m, err := extractionManifest(dir)
	if err != nil {
		return err
	}
	g := graph.New()
	counts := map[string]int{}
	passed := map[string]int{}
	for _, f := range m.Files {
		a, err := extractionFile(dir, m, f)
		if err != nil {
			return err
		}
		for _, n := range a.Nodes {
			if n.Language == "csharp" {
				return errors.New("reduced admission does not support C# partial adjacency")
			}
		}
		kept, _ := graph.FilterStructuralEdgeViolations(a.Edges)
		// Preserve native builtin node materialization even for streamed edges.
		g.AddBatch(a.Nodes, nil)
		g.AddBatch(graph.BuiltinStubNodes(kept), nil)
		var edges []*graph.Edge
		for _, e := range kept {
			if resolverEdge(e) {
				edges = append(edges, e)
				counts[string(e.Kind)]++
			} else {
				passed[string(e.Kind)]++
			}
		}
		g.AddBatch(nil, edges)
	}
	loadSeconds := time.Since(start).Seconds()
	beforeEdges, beforeNodes := g.EdgeCount(), g.NodeCount()
	stats, seconds, infer, implements, overrides, err := resolveStore(g, 5*time.Minute)
	if err != nil {
		return err
	}
	saveStart := time.Now()
	streamed, err := writeReduced(output, dir, m, g)
	if err != nil {
		return err
	}
	return reportMetrics("link-reduced", output, start, map[string]any{"load_seconds": loadSeconds, "resolve_seconds": seconds, "infer_seconds": infer, "save_seconds": time.Since(saveStart).Seconds(), "before_edges": beforeEdges, "before_nodes": beforeNodes, "retained_edge_rows_by_kind": counts, "streamed_edge_rows_by_kind": passed, "streamed_edges": streamed, "retained_edges": g.EdgeCount(), "nodes": g.NodeCount(), "resolve_stats": stats, "implements_added": implements, "overrides_added": overrides})
}

func linkSQLite(dir, destination, output string) error {
	start := time.Now()
	if err := outputPath(destination); err != nil {
		return err
	}
	if _, err := os.Lstat(destination); err == nil {
		return fmt.Errorf("destination exists: %s", destination)
	} else if !os.IsNotExist(err) {
		return err
	}
	m, err := extractionManifest(dir)
	if err != nil {
		return err
	}
	s, err := store_sqlite.Open(destination)
	if err != nil {
		return err
	}
	defer s.Close()
	if !s.BeginCoordinatedBulkLoad() {
		return errors.New("fresh-store bulk path did not engage")
	}
	for _, f := range m.Files {
		a, err := extractionFile(dir, m, f)
		if err != nil {
			return err
		}
		if err := s.AddBatchChecked(a.Nodes, a.Edges); err != nil {
			return err
		}
	}
	insertSeconds := time.Since(start).Seconds()
	t := time.Now()
	if err := s.EndCoordinatedBulkLoad(); err != nil {
		return err
	}
	finalizeSeconds := time.Since(t).Seconds()
	beforeNodes, beforeEdges := s.NodeCount(), s.EdgeCount()
	// Capture loading and linking RSS separately within this single process.
	loadMetrics, err := finishMetrics("sqlite-pre-resolution", start, nil)
	if err != nil {
		return err
	}
	stats, seconds, infer, implements, overrides, resolveErr := resolveStore(s, 5*time.Minute)
	t = time.Now()
	closeErr := s.Close()
	info, statErr := os.Stat(destination)
	if statErr != nil {
		return statErr
	}
	details := map[string]any{"insert_seconds": insertSeconds, "finalize_seconds": finalizeSeconds, "resolve_seconds": seconds, "infer_seconds": infer, "close_seconds": time.Since(t).Seconds(), "before_nodes": beforeNodes, "before_edges": beforeEdges, "sqlite_bytes": info.Size(), "load_peak_rss_bytes": loadMetrics.PeakRSSBytes, "resolve_stats": stats, "implements_added": implements, "overrides_added": overrides}
	if resolveErr != nil {
		details["resolve_error"] = resolveErr.Error()
	}
	if closeErr != nil {
		details["close_error"] = closeErr.Error()
	}
	if err := reportMetrics("link-sqlite", output, start, details); err != nil {
		return err
	}
	return errors.Join(resolveErr, closeErr)
}

func artifactIdentities(path string) (map[edgeID]struct{}, map[string]struct{}, error) {
	a, err := readArtifact(path)
	if err != nil {
		return nil, nil, err
	}
	edges := make(map[edgeID]struct{}, len(a.Edges))
	nodes := make(map[string]struct{}, len(a.Nodes))
	for _, e := range a.Edges {
		edges[identity(e)] = struct{}{}
	}
	for _, n := range a.Nodes {
		nodes[n.ID] = struct{}{}
	}
	return edges, nodes, nil
}

func compareArtifacts(reference, linked string) error {
	ref, nodes, err := artifactIdentities(reference)
	if err != nil {
		return err
	}
	runtime.GC()
	candidate, otherNodes, err := artifactIdentities(linked)
	if err != nil {
		return err
	}
	missing, extra := []edgeID{}, []edgeID{}
	for id := range ref {
		if _, ok := candidate[id]; !ok {
			missing = append(missing, id)
		}
	}
	for id := range candidate {
		if _, ok := ref[id]; !ok {
			extra = append(extra, id)
		}
	}
	missingNodes, extraNodes := []string{}, []string{}
	for id := range nodes {
		if _, ok := otherNodes[id]; !ok {
			missingNodes = append(missingNodes, id)
		}
	}
	for id := range otherNodes {
		if _, ok := nodes[id]; !ok {
			extraNodes = append(extraNodes, id)
		}
	}
	return writeJSON(linked+".identity.json", map[string]any{"reference_edges": len(ref), "candidate_edges": len(candidate), "missing": missing, "extra": extra, "reference_nodes": len(nodes), "candidate_nodes": len(otherNodes), "missing_nodes": missingNodes, "extra_nodes": extraNodes})
}

func postLink(input, output, pass string) error {
	start := time.Now()
	a, err := readArtifact(input)
	if err != nil {
		return err
	}
	g := graph.New()
	g.AddBatch(a.Nodes, a.Edges)
	a.Nodes, a.Edges = nil, nil
	loadSeconds := time.Since(start).Seconds()
	before := g.EdgeCount()
	t := time.Now()
	var reported any
	switch pass {
	case "capability":
		env, exec, field := nativeCapabilityEdges(g)
		reported = map[string]int{"reads_env": env, "executes_process": exec, "accesses_field": field}
	case "external":
		reported = resolver.SynthesizeExternalCalls(g, true)
	case "value-ref":
		reported = resolver.ResolveValueRefs(g)
	default:
		return fmt.Errorf("unknown post pass: %s", pass)
	}
	seconds := time.Since(t).Seconds()
	after := g.EdgeCount()
	a.Nodes, a.Edges = g.AllNodes(), g.AllEdges()
	t = time.Now()
	_, _, err = writeArtifact(output, a)
	if err != nil {
		return err
	}
	return reportMetrics("post-"+pass, output, start, map[string]any{"load_seconds": loadSeconds, "pass_seconds": seconds, "save_seconds": time.Since(t).Seconds(), "before_edges": before, "after_edges": after, "native_report": reported})
}
