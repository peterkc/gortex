package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/resolver"
)

// BenchmarkMemberCallPaths measures whole-graph linking and a point save that
// removes a callee with inbound calls. CallerSave also measures replacing a
// bare call with a selector. Each sample starts with a fresh SQLite graph.
// The mixed corpus is 90% Go by file; GoOnly controls Link and PointSave.
func BenchmarkMemberCallPaths(b *testing.B) {
	for _, corpus := range []string{"Mixed", "GoOnly"} {
		operations := []string{"Link", "PointSave"}
		mixed := corpus == "Mixed"
		if mixed {
			operations = append(operations, "CallerSave")
		}
		for _, operation := range operations {
			b.Run(corpus+"/"+operation, func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					b.StopTimer()
					dir := b.TempDir()
					idx, g, provider := seedMemberCallBenchmark(b, dir, mixed, operation)
					switch operation {
					case "Link":
						benchmarkMemberLink(b, idx, mixed)
					case "PointSave":
						b.StartTimer()
						err := idx.indexFile(provider, true)
						b.StopTimer()
						require.NoError(b, err)
					case "CallerSave":
						benchmarkMemberCallerSave(b, idx, g, filepath.Dir(provider))
					}
					idx.Close()
					require.NoError(b, g.Close())
					require.NoError(b, os.RemoveAll(dir))
					b.StartTimer()
				}
			})
		}
	}
}

const (
	benchCrossCaller = "consumer/cross.js::Call"
	benchCrossStub   = graph.UnresolvedMarker + "*.CrossGuess"
)

func benchmarkMemberLink(b *testing.B, idx *Indexer, mixed bool) {
	b.Helper()
	cr := resolver.NewCrossRepo(idx.graph)
	var crossChecks atomic.Int32
	cr.SetCrossWorkspaceDepLookup(func(source string) []resolver.CrossWorkspaceDepRule {
		if source == "consumer" {
			crossChecks.Add(1)
			return []resolver.CrossWorkspaceDepRule{{Workspace: "dependency"}}
		}
		return nil
	})
	b.StartTimer()
	_, err := idx.resolver.ResolveAllContext(b.Context())
	b.StopTimer()
	require.NoError(b, err)
	if mixed {
		// The local pass must leave this selector for cross-repo lookup.
		require.True(b, slices.ContainsFunc(idx.graph.GetOutEdges(benchCrossCaller), func(e *graph.Edge) bool {
			return e.Kind == graph.EdgeCalls && e.To == benchCrossStub
		}), "local resolution consumed the cross-repo selector")
	}
	b.StartTimer()
	_, err = cr.ResolveAllContext(b.Context())
	b.StopTimer()
	require.NoError(b, err)
	if mixed {
		// Only CrossGuess can cross this caller's workspace. Both revisions
		// consult the policy for the eligible function before binding/refusing.
		require.EqualValues(b, 1, crossChecks.Load(), "cross-repo free-function candidate was not checked exactly once")
		b.ReportMetric(float64(crossChecks.Load()), "cross_checks")
	}
}

func benchmarkMemberCallerSave(b *testing.B, idx *Indexer, g graph.Store, root string) {
	b.Helper()
	const (
		file   = "edit.js"
		from   = file + "::Edit"
		target = "provider.js::Guess"
		stub   = graph.UnresolvedMarker + "*.Guess"
		after  = "function Edit(receiver) { return receiver.Guess(); }"
	)
	prior, _, _ := captureIncrementalState(g, file)
	extracted, err := languages.NewJavaScriptExtractor().Extract(file, []byte(after))
	require.NoError(b, err)
	selector := slices.IndexFunc(extracted.Edges, func(e *graph.Edge) bool {
		return e.From == from && e.Kind == graph.EdgeCalls && e.To == stub
	})
	require.NotEqual(b, -1, selector, "caller edit must emit a new unresolved selector")
	key := reuseKey{from: from, kind: graph.EdgeCalls, recv: edgeReceiverType(extracted.Edges[selector]), name: "Guess"}
	require.NotNil(b, prior[key], "new selector must collide with the previous bare binding's reuse key")
	require.Equal(b, target, prior[key].to)
	path := filepath.Join(root, file)
	require.NoError(b, os.WriteFile(path, []byte(after), 0o644))
	b.StartTimer()
	err = idx.indexFile(path, true)
	b.StopTimer()
	require.NoError(b, err)
	var calls []*graph.Edge
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == graph.EdgeCalls {
			calls = append(calls, e)
		}
	}
	require.Len(b, calls, 1)
	var reused float64
	if calls[0].To != stub {
		// Base reuses the old payload. Fresh locality resolution would stamp
		// text_matched instead of retaining the prior bare-call origin.
		require.Equal(b, target, calls[0].To)
		require.Equal(b, prior[key].origin, calls[0].Origin)
		reused = 1
	}
	b.ReportMetric(reused, "selector_reused")
}

func seedMemberCallBenchmark(b *testing.B, dir string, mixed bool, operation string) (*Indexer, *store_sqlite.Store, string) {
	b.Helper()
	root := filepath.Join(dir, "source")
	require.NoError(b, os.Mkdir(root, 0o755))
	link := operation == "Link"
	provider, before, after := "provider.go", "package fixture\ntype Provider struct{}\nfunc (Provider) Work() {}", "package fixture\ntype Provider struct{}\nfunc (Provider) Replaced() {}"
	if mixed {
		provider, before, after = "provider.js", "export class Provider { Work() {} }\nexport function Guess() {}", "export class Provider { Replaced() {} }\nexport function Guess() {}"
	}
	path := filepath.Join(root, provider)
	require.NoError(b, os.WriteFile(path, []byte(before), 0o644))
	if operation == "CallerSave" {
		require.NoError(b, os.WriteFile(filepath.Join(root, "edit.js"), []byte("function Edit() { return Guess(); }"), 0o644))
	}
	g, err := store_sqlite.Open(filepath.Join(dir, "graph.sqlite"))
	require.NoError(b, err)
	reg := newTestRegistry()
	reg.Register(languages.NewJavaScriptExtractor())
	idx := New(g, reg, config.Default().Index, zap.NewNop())
	_, err = idx.Index(root)
	require.NoError(b, err)
	var work string
	for _, n := range g.GetFileNodes(provider) {
		if n.Name == "Work" && n.Kind == graph.KindMethod {
			work = n.ID
		}
	}
	require.NotEmpty(b, work)

	const files, callers = 1000, 30
	nodes := make([]*graph.Node, 0, files*(callers+1))
	edges := make([]*graph.Edge, 0, 206000)
	for f := range files {
		lang, ext := "go", ".go"
		if mixed && f >= 900 {
			lang, ext = "javascript", ".js"
			if f%2 == 0 {
				lang, ext = "typescript", ".ts"
			}
		}
		file := fmt.Sprintf("caller%d%s", f, ext)
		nodes = append(nodes, &graph.Node{ID: file, Name: file, Kind: graph.KindFile, FilePath: file, Language: lang})
		for c := range callers {
			name := "Fn" + strconv.Itoa(f*callers+c)
			id := file + "::" + name
			line := c*8 + 1
			nodes = append(nodes, &graph.Node{ID: id, Name: name, Kind: graph.KindFunction, FilePath: file, Language: lang, StartLine: line, EndLine: line + 7})
			calls := 7
			if c >= 26 {
				calls = 6
			}
			for n := range calls {
				// Most calls are unaffected bare names between declarations.
				target := "Fn" + strconv.Itoa(f*callers+(c+n+1)%callers)
				to := file + "::" + target
				var meta map[string]any
				if link {
					if n == 0 {
						target = "*.Missing" // Feed the cross-repo retry on both revisions.
						if lang != "go" {
							target = "*.Guess"
						}
					}
					to = graph.UnresolvedMarker + target
				} else if n == 0 && c == 0 && (mixed == (lang != "go")) {
					to = work
					meta = map[string]any{"receiver_type": "Provider"}
				}
				edges = append(edges, &graph.Edge{From: id, To: to, Kind: graph.EdgeCalls, FilePath: file, Line: line + n, Meta: meta})
			}
		}
	}
	if mixed && link {
		const caller, dependency = "consumer/cross.js", "dependency/remote.js"
		nodes = append(nodes,
			&graph.Node{ID: caller, Name: "cross.js", Kind: graph.KindFile, FilePath: caller, Language: "javascript", RepoPrefix: "consumer", WorkspaceID: "consumer"},
			&graph.Node{ID: benchCrossCaller, Name: "Call", Kind: graph.KindFunction, FilePath: caller, Language: "javascript", RepoPrefix: "consumer", WorkspaceID: "consumer"},
			&graph.Node{ID: dependency, Name: "remote.js", Kind: graph.KindFile, FilePath: dependency, Language: "javascript", RepoPrefix: "dependency", WorkspaceID: "dependency"},
			&graph.Node{ID: dependency + "::CrossGuess", Name: "CrossGuess", Kind: graph.KindFunction, FilePath: dependency, Language: "javascript", RepoPrefix: "dependency", WorkspaceID: "dependency"})
		edges = append(edges,
			&graph.Edge{From: caller, To: dependency, Kind: graph.EdgeImports, FilePath: caller, Line: 1},
			&graph.Edge{From: benchCrossCaller, To: benchCrossStub, Kind: graph.EdgeCalls, FilePath: caller, Line: 2})
	}
	g.AddBatch(nodes, edges)
	b.ReportMetric(float64(g.NodeCount()), "nodes")
	b.ReportMetric(float64(g.EdgeCount()), "edges")
	if operation == "PointSave" {
		require.NotEmpty(b, g.GetInEdges(work), "point save must reach the incoming restub path")
		require.NoError(b, os.WriteFile(path, []byte(after), 0o644))
	}
	return idx, g, path
}
