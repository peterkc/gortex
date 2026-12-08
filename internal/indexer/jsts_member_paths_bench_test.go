package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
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
// removes a callee with inbound calls. A new SQLite graph, built off the clock
// for each sample, gives both revisions the same starting edges. The mixed
// corpus is 90% Go by file; the Go-only corpus is the unaffected control.
func BenchmarkMemberCallPaths(b *testing.B) {
	for _, corpus := range []string{"Mixed", "GoOnly"} {
		for _, operation := range []string{"Link", "PointSave"} {
			b.Run(corpus+"/"+operation, func(b *testing.B) {
				link := operation == "Link"
				b.ReportAllocs()
				for b.Loop() {
					b.StopTimer()
					idx, g, provider := seedMemberCallBenchmark(b, corpus == "Mixed", link)
					b.StartTimer()
					if link {
						_, err := idx.resolver.ResolveAllContext(b.Context())
						require.NoError(b, err)
						_, err = resolver.NewCrossRepo(g).ResolveAllContext(b.Context())
						require.NoError(b, err)
					} else {
						require.NoError(b, idx.indexFile(provider, true))
					}
					b.StopTimer()
					idx.Close()
					require.NoError(b, g.Close())
					b.StartTimer()
				}
			})
		}
	}
}

func seedMemberCallBenchmark(b *testing.B, mixed, link bool) (*Indexer, *store_sqlite.Store, string) {
	b.Helper()
	root := b.TempDir()
	provider, before, after := "provider.go", "package fixture\ntype Provider struct{}\nfunc (Provider) Work() {}", "package fixture\ntype Provider struct{}\nfunc (Provider) Replaced() {}"
	if mixed {
		provider, before, after = "provider.js", "export class Provider { Work() {} }\nexport function Guess() {}", "export class Provider { Replaced() {} }\nexport function Guess() {}"
	}
	path := filepath.Join(root, provider)
	require.NoError(b, os.WriteFile(path, []byte(before), 0o644))
	g, err := store_sqlite.Open(filepath.Join(b.TempDir(), "graph.sqlite"))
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
	g.AddBatch(nodes, edges)
	b.ReportMetric(float64(g.NodeCount()), "nodes")
	b.ReportMetric(float64(g.EdgeCount()), "edges")
	if !link {
		require.NotEmpty(b, g.GetInEdges(work), "point save must reach the incoming restub path")
		require.NoError(b, os.WriteFile(path, []byte(after), 0o644))
	}
	return idx, g, path
}
