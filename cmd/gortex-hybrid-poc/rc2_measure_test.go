package main

// Local-only measurements for the root-cause study. Disabled in normal tests.
import (
	"compress/gzip"
	"context"
	"encoding/gob"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"runtime"
	"runtime/pprof"
	"sort"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
)

const rc2Dir = "/tmp/gxh/rc2/"

func rc2JSON(path string, value any) error {
	if !strings.HasPrefix(path, rc2Dir) || strings.Contains(strings.TrimPrefix(path, rc2Dir), "/") {
		return fmt.Errorf("invalid measurement output: %s", path)
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0600)
}

func rc2Heap(path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	err = pprof.WriteHeapProfile(f)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func TestRC2LinkProfile(t *testing.T) {
	if os.Getenv("RC2_PROFILE") != "1" {
		t.Skip("local measurement only")
	}
	m, err := extractionManifest("/tmp/gxh/hybrid/extract-final")
	if err != nil {
		t.Fatal(err)
	}
	g := graph.New()
	for _, f := range m.Files {
		a, err := extractionFile("/tmp/gxh/hybrid/extract-final", m, f)
		if err != nil {
			t.Fatal(err)
		}
		g.AddBatch(a.Nodes, a.Edges)
	}
	if os.Getenv("RC2_NATIVE_GC") != "1" {
		runtime.GC()
	}
	if err := rc2Heap(rc2Dir + "loaded.heap"); err != nil {
		t.Fatal(err)
	}
	var initial runtime.MemStats
	runtime.ReadMemStats(&initial)
	cpu, err := os.Create(rc2Dir + "link.cpu")
	if err != nil {
		t.Fatal(err)
	}
	if err := pprof.StartCPUProfile(cpu); err != nil {
		cpu.Close()
		t.Fatal(err)
	}
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		peak := uint64(0)
		samples := []map[string]uint64{}
		snapshot := func() error {
			if os.Getenv("RC2_NATIVE_GC") != "1" {
				runtime.GC()
			}
			var s runtime.MemStats
			runtime.ReadMemStats(&s)
			samples = append(samples, map[string]uint64{"heap_alloc": s.HeapAlloc, "heap_inuse": s.HeapInuse, "gc": uint64(s.NumGC)})
			if s.HeapAlloc <= peak {
				return nil
			}
			peak = s.HeapAlloc
			return rc2Heap(rc2Dir + "peak.heap")
		}
		for {
			select {
			case <-ticker.C:
				if err := snapshot(); err != nil {
					done <- err
					return
				}
			case <-stop:
				if err := snapshot(); err != nil {
					done <- err
					return
				}
				done <- rc2JSON(rc2Dir+"heap-samples.json", samples)
				return
			}
		}
	}()
	r := resolver.New(g)
	r.SetStampTerminal(true)
	stats, resolveErr := r.ResolveAllContext(context.Background())
	r.InferImplements()
	r.InferOverrides()
	if os.Getenv("RC2_ENCODE") == "1" {
		gz, err := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		if err != nil {
			t.Fatal(err)
		}
		w := &rc2EncodingWriter{writer: gz}
		a := artifact{Nodes: g.AllNodes(), Edges: g.AllEdges()}
		encodeErr := gob.NewEncoder(w).Encode(a)
		gzipErr := gz.Close()
		if encodeErr != nil {
			t.Error(encodeErr)
		}
		if gzipErr != nil {
			t.Error(gzipErr)
		}
	}
	close(stop)
	sampleErr := <-done
	pprof.StopCPUProfile()
	closeErr := cpu.Close()
	if resolveErr != nil {
		t.Fatal(resolveErr)
	}
	if sampleErr != nil {
		t.Fatal(sampleErr)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	runtime.KeepAlive(r)
	t.Logf("initial_heap_alloc=%d initial_heap_inuse=%d nodes=%d edges=%d stats=%+v", initial.HeapAlloc, initial.HeapInuse, g.NodeCount(), g.EdgeCount(), stats)
	nodes, edges := g.AllNodes(), g.AllEdges()
	strBytes, stringsSeen := uint64(0), map[string]struct{}{}
	var walk func(reflect.Value)
	walk = func(v reflect.Value) {
		if !v.IsValid() {
			return
		}
		switch v.Kind() {
		case reflect.String:
			s := v.String()
			strBytes += uint64(len(s))
			stringsSeen[s] = struct{}{}
		case reflect.Pointer, reflect.Interface:
			if !v.IsNil() {
				walk(v.Elem())
			}
		case reflect.Struct:
			for i := 0; i < v.NumField(); i++ {
				if v.Type().Field(i).PkgPath == "" {
					walk(v.Field(i))
				}
			}
		case reflect.Map:
			it := v.MapRange()
			for it.Next() {
				walk(it.Key())
				walk(it.Value())
			}
		case reflect.Slice, reflect.Array:
			for i := 0; i < v.Len(); i++ {
				walk(v.Index(i))
			}
		}
	}
	for _, n := range nodes {
		walk(reflect.ValueOf(n))
	}
	for _, e := range edges {
		walk(reflect.ValueOf(e))
	}
	uniqueBytes := 0
	for s := range stringsSeen {
		uniqueBytes += len(s)
	}
	if err := rc2JSON(rc2Dir+"inventory.json", map[string]any{"nodes": len(nodes), "edges": len(edges), "node_struct_bytes": unsafe.Sizeof(graph.Node{}), "edge_struct_bytes": unsafe.Sizeof(graph.Edge{}), "node_id_bytes": rc2FieldBytes(nodes, "ID"), "edge_from_bytes": rc2FieldBytes(edges, "From"), "edge_to_bytes": rc2FieldBytes(edges, "To"), "node_meta_maps": rc2MetaMaps(nodes), "edge_meta_maps": rc2MetaMaps(edges), "logical_string_bytes": strBytes, "unique_string_bytes": uniqueBytes, "unique_strings": len(stringsSeen)}); err != nil {
		t.Fatal(err)
	}
	runtime.KeepAlive(g)
}

type rc2ExportInput struct{ Commit, Path, Old, New string }

func TestRC2ExportChanges(t *testing.T) {
	if os.Getenv("RC2_EXPORTS") != "1" {
		t.Skip("local measurement only")
	}
	data, err := os.ReadFile(rc2Dir + "export-input.json")
	if err != nil {
		t.Fatal(err)
	}
	var inputs []rc2ExportInput
	if err := json.Unmarshal(data, &inputs); err != nil {
		t.Fatal(err)
	}
	reg := parser.NewRegistry()
	languages.RegisterAll(reg)
	ext, ok := reg.GetByLanguage("go")
	if !ok {
		t.Fatal("Go extractor missing")
	}
	results := []map[string]any{}
	for _, input := range inputs {
		sets := [][]string{}
		signatures := [][]string{}
		for _, file := range []string{input.Old, input.New} {
			names, sigs := []string{}, []string{}
			if file != "" {
				data, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				result, err := parser.Extract(ext, input.Path, data, parser.ExtractionOptions{})
				if err != nil {
					t.Fatalf("%s %s: %v", input.Commit, input.Path, err)
				}
				if result == nil {
					t.Fatal("nil extraction")
				}
				for _, n := range result.Nodes {
					if n.Meta["visibility"] != "public" {
						continue
					}
					name := fmt.Sprintf("%s|%s|%v", n.Kind, n.Name, n.Meta["receiver"])
					names = append(names, name)
					sigs = append(sigs, name+"|"+fmt.Sprint(n.Meta["signature"], "|", n.Meta["return_type"], "|", n.Meta["type"], "|", n.Meta["methods"]))
				}
				result.ReleaseTree()
			}
			sort.Strings(names)
			sort.Strings(sigs)
			sets = append(sets, names)
			signatures = append(signatures, sigs)
		}
		results = append(results, map[string]any{"commit": input.Commit, "path": input.Path, "names_equal": strings.Join(sets[0], "\n") == strings.Join(sets[1], "\n"), "signature_projection_equal": strings.Join(signatures[0], "\n") == strings.Join(signatures[1], "\n"), "old_names": sets[0], "new_names": sets[1]})
	}
	if err := rc2JSON(rc2Dir+"export-results.json", results); err != nil {
		t.Fatal(err)
	}
}

type rc2EncodingWriter struct {
	writer   io.Writer
	captured bool
}

func (w *rc2EncodingWriter) Write(data []byte) (int, error) {
	if !w.captured && len(data) > 1<<20 {
		w.captured = true
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		if err := rc2JSON(rc2Dir+"encoding-memory.json", map[string]uint64{"heap_alloc": m.HeapAlloc, "heap_inuse": m.HeapInuse, "gob_buffer_bytes": uint64(len(data))}); err != nil {
			return 0, err
		}
		if err := rc2Heap(rc2Dir + "encoding.heap"); err != nil {
			return 0, err
		}
	}
	return w.writer.Write(data)
}
func rc2FieldBytes(value any, name string) uint64 {
	total := uint64(0)
	v := reflect.ValueOf(value)
	for i := 0; i < v.Len(); i++ {
		total += uint64(len(v.Index(i).Elem().FieldByName(name).String()))
	}
	return total
}
func rc2MetaMaps(value any) int {
	total := 0
	v := reflect.ValueOf(value)
	for i := 0; i < v.Len(); i++ {
		if !v.Index(i).Elem().FieldByName("Meta").IsNil() {
			total++
		}
	}
	return total
}
