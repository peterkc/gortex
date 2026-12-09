package indexer

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_sqlite"
	"github.com/zzet/gortex/internal/parser/languages"
	"github.com/zzet/gortex/internal/search"
)

const jsMemberCaller = `export function dynamic(receiver) { return receiver.work(); }
export function changed(receiver, alternative) { let value = receiver; value = alternative; return value.work(); }
const impl = () => 0;
export function alias() { const api = { work: impl }; return api.work(); }
export function bare() { return work(); }
`

const jsMemberDecoy = `export function work() { return 1; }`
const jsMemberDecoyRenamed = `export function other() { return 1; }`

func assertJSCallTarget(t *testing.T, g graph.Reader, from, want string) {
	t.Helper()
	var targets []string
	for _, e := range g.GetOutEdges(from) {
		if e.Kind == graph.EdgeCalls {
			targets = append(targets, e.To)
		}
	}
	assert.Equal(t, []string{want}, targets, from)
}

func TestJSTSMemberFunctionWorkspace(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		t.Run(backend, func(t *testing.T) {
			root := t.TempDir()
			decoy := filepath.Join(root, "decoy.js")
			caller := filepath.Join(root, "caller.js")
			writeFile(t, caller, jsMemberCaller)
			open := func(t *testing.T) (graph.Store, *MultiIndexer) {
				t.Helper()
				var g graph.Store = graph.New()
				if backend == "sqlite" {
					g = newFTSStore(t)
				}
				cm := newTestConfigManager(t)
				cm.Global().Repos = []config.RepoEntry{{Name: "repo", Path: root}}
				reg := newTestRegistry()
				reg.Register(languages.NewJavaScriptExtractor())
				mi := NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
				t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
				_, err := mi.IndexAll()
				require.NoError(t, err)
				return g, mi
			}
			check := func(t *testing.T, g graph.Store, bare string) {
				t.Helper()
				for _, name := range []string{"dynamic", "changed", "alias"} {
					assertJSCallTarget(t, g, "repo/caller.js::"+name, "unresolved::*.work")
				}
				assertJSCallTarget(t, g, "repo/caller.js::bare", bare)
			}
			writeFile(t, decoy, jsMemberDecoy)
			g, mi := open(t)
			t.Run("full", func(t *testing.T) { check(t, g, "repo/decoy.js::work") })
			t.Run("scoped", func(t *testing.T) {
				require.NoError(t, mi.RunPreEnrichResolveFiles(t.Context(), []string{"repo/caller.js", "repo/decoy.js"}, nil))
				check(t, g, "repo/decoy.js::work")
			})
			for _, state := range []struct{ name, src, bare string }{
				{"rename", jsMemberDecoyRenamed, "unresolved::work"},
				{"restore", jsMemberDecoy, "repo/decoy.js::work"},
			} {
				t.Run(state.name, func(t *testing.T) {
					bumpMtime(t, decoy, state.src)
					_, err := mi.IncrementalReindexRepo("repo", []string{"decoy.js"})
					require.NoError(t, err)
					t.Run("incremental", func(t *testing.T) { check(t, g, state.bare) })
					t.Run("cold", func(t *testing.T) {
						cold, _ := open(t)
						check(t, cold, state.bare)
					})
				})
			}
			t.Run("bare_to_member", func(t *testing.T) {
				// The caller and callee IDs and name survive, but the old
				// bare-name result cannot be reused for the new selector.
				bumpMtime(t, caller, strings.Replace(jsMemberCaller, "bare() { return work()", "bare(receiver) { return receiver.work()", 1))
				_, err := mi.IncrementalReindexRepo("repo", []string{"caller.js"})
				require.NoError(t, err)
				check(t, g, "unresolved::*.work")
			})
		})
	}
}

func TestJSTSMemberFunctionRestub(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, route := range []string{"single", "batch"} {
			t.Run(backend+"/"+route, func(t *testing.T) {
				root := t.TempDir()
				provider := filepath.Join(root, "provider.js")
				writeFile(t, filepath.Join(root, "caller.js"), `function dynamic(receiver) { return receiver.work(); }`)
				writeFile(t, filepath.Join(root, "decoy.js"), jsMemberDecoy)
				writeFile(t, provider, `class Provider { work() {} }`)
				var g graph.Store = graph.New()
				if backend == "sqlite" {
					g = newFTSStore(t)
				}
				reg := newTestRegistry()
				reg.Register(languages.NewJavaScriptExtractor())
				idx := New(g, reg, config.Default().Index, zap.NewNop())
				t.Cleanup(idx.Close)
				_, err := idx.Index(root)
				require.NoError(t, err)
				idx.ResolveAll()
				assertJSCallTarget(t, g, "caller.js::dynamic", "provider.js::Provider.work")
				// Removing the actual method reaches the incoming restub
				// path; an ordinary provider edit of an unresolved edge does not.
				bumpMtime(t, provider, `class Provider { other() {} }`)
				if route == "single" {
					require.NoError(t, idx.indexFile(provider, true))
				} else {
					_, err := idx.IncrementalReindexPaths(root, []string{"provider.js"})
					require.NoError(t, err)
				}
				assertJSCallTarget(t, g, "caller.js::dynamic", "unresolved::*.work")
			})
		}
	}
}

func TestJSTSMemberFunctionEditDelta(t *testing.T) {
	builderIsolateGit(t)
	root := t.TempDir()
	builderGit(t, root, "init", "--initial-branch=main")
	builderWriteTree(t, root, map[string]string{"caller.js": jsMemberCaller, "decoy.js": jsMemberDecoy})
	builderGit(t, root, "add", "-A")
	builderGit(t, root, "commit", "-q", "-m", "base")
	store := builderOpenStore(t, "jsts-member")
	builderIndex(t, store, root)
	check := func(t *testing.T, g graph.Reader, bare string) {
		t.Helper()
		for _, name := range []string{"dynamic", "changed", "alias"} {
			assertJSCallTarget(t, g, builderRepoPrefix+"/caller.js::"+name, "unresolved::*.work")
		}
		assertJSCallTarget(t, g, builderRepoPrefix+"/caller.js::bare", bare)
	}
	check(t, store, builderRepoPrefix+"/decoy.js::work")
	h := newDirtyChainBuilder(t, builderNewBuilder(store), store, root, true)
	decoy := filepath.Join(root, "decoy.js")
	writeFile(t, decoy, jsMemberDecoyRenamed)
	_, _, chain := h.build()
	check(t, dirtyChainComposed(t, store, chain), "unresolved::work")
	coldRename := builderOpenStore(t, "jsts-member-rename")
	builderIndex(t, coldRename, root)
	check(t, coldRename, "unresolved::work")
	// Keep this restoration dirty relative to HEAD so it must publish
	// a second edit delta instead of taking the clean checkout fast path.
	writeFile(t, decoy, jsMemberDecoy+"\n// restored\n")
	_, _, chain = h.build()
	require.Len(t, chain, 2, h.fallbacks)
	check(t, dirtyChainComposed(t, store, chain), builderRepoPrefix+"/decoy.js::work")
	coldRestore := builderOpenStore(t, "jsts-member-restore")
	builderIndex(t, coldRestore, root)
	check(t, coldRestore, builderRepoPrefix+"/decoy.js::work")
}

func TestJSTSMemberFunctionEditDeltaBareToMember(t *testing.T) {
	builderIsolateGit(t)
	root := t.TempDir()
	builderGit(t, root, "init", "--initial-branch=main")
	builderWriteTree(t, root, map[string]string{
		"caller.js": `function run(receiver) { return work(); }`,
		"decoy.js":  jsMemberDecoy,
	})
	builderGit(t, root, "add", "-A")
	builderGit(t, root, "commit", "-q", "-m", "base")
	store := builderOpenStore(t, "jsts-member-bare")
	builderIndex(t, store, root)
	caller := builderRepoPrefix + "/caller.js::run"
	assertJSCallTarget(t, store, caller, builderRepoPrefix+"/decoy.js::work")

	h := newDirtyChainBuilder(t, builderNewBuilder(store), store, root, true)
	writeFile(t, filepath.Join(root, "caller.js"), `function run(receiver) { return receiver.work(); }
function added() {}`)
	_, _, chain := h.build()
	require.Len(t, chain, 1, h.fallbacks)
	cold := builderOpenStore(t, "jsts-member-bare-cold")
	builderIndex(t, cold, root)
	assertJSCallTarget(t, cold, caller, "unresolved::*.work")
	assertJSCallTarget(t, dirtyChainComposed(t, store, chain), caller, "unresolved::*.work")
}

type jsMemberDefinition struct{ removed atomic.Bool }

func (*jsMemberDefinition) SupportsPath(path string) bool { return path == "caller.js" }

func (h *jsMemberDefinition) Definition(_ string, _ int, name string) (string, int, bool) {
	return "provider.js", 1, name == "work" && !h.removed.Load()
}

func TestJSTSMemberFunctionLSPRestub(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, route := range []string{"single", "batch"} {
			t.Run(backend+"/"+route, func(t *testing.T) {
				root := t.TempDir()
				provider := filepath.Join(root, "provider.js")
				writeFile(t, provider, jsMemberDecoy)
				writeFile(t, filepath.Join(root, "decoy.js"), jsMemberDecoy)
				writeFile(t, filepath.Join(root, "caller.js"), `function dynamic(receiver) { return receiver.work(); }`)
				var g graph.Store = graph.New()
				if backend == "sqlite" {
					g = newFTSStore(t)
				}
				reg := newTestRegistry()
				reg.Register(languages.NewJavaScriptExtractor())
				idx := New(g, reg, config.Default().Index, zap.NewNop())
				t.Cleanup(idx.Close)
				helper := &jsMemberDefinition{}
				idx.SetResolverLSPHelper(helper)
				_, err := idx.Index(root)
				require.NoError(t, err)
				idx.ResolveAll()
				assertJSCallTarget(t, g, "caller.js::dynamic", "provider.js::work")

				helper.removed.Store(true)
				bumpMtime(t, provider, jsMemberDecoyRenamed)
				if route == "single" {
					require.NoError(t, idx.indexFile(provider, true))
				} else {
					_, err := idx.IncrementalReindexPaths(root, []string{"provider.js"})
					require.NoError(t, err)
				}
				assertJSCallTarget(t, g, "caller.js::dynamic", "unresolved::*.work")
			})
		}
	}
}

func TestJSTSMemberFunctionReopened(t *testing.T) {
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "caller.js"), `function run(obj) { return obj.work(); }`)
	writeFile(t, filepath.Join(root, "decoy.js"), jsMemberDecoy)
	path := filepath.Join(t.TempDir(), "graph.sqlite")
	func() {
		store, err := store_sqlite.Open(path)
		require.NoError(t, err)
		defer func() { require.NoError(t, store.Close()) }()
		reg := newTestRegistry()
		reg.Register(languages.NewJavaScriptExtractor())
		idx := New(store, reg, config.Default().Index, zap.NewNop())
		defer idx.Close()
		_, err = idx.Index(root)
		require.NoError(t, err)
		assertJSCallTarget(t, store, "caller.js::run", "unresolved::*.work")
	}()
	store, err := store_sqlite.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	assertJSCallTarget(t, store, "caller.js::run", "unresolved::*.work")
}

func TestJSTSMemberFunctionScopedFallback(t *testing.T) {
	mi, store, _ := newPreEnrichHydrationFixture(t, true)
	mi.SetResolverLSPHelper(nil)
	core, logs := observer.New(zap.WarnLevel)
	mi.logger = zap.New(core)
	const file, caller = "repo/caller.ts", "repo/caller.ts::member"
	store.AddBatch([]*graph.Node{{ID: caller, Kind: graph.KindFunction, Name: "member", FilePath: file, Language: "typescript", RepoPrefix: "repo"}},
		[]*graph.Edge{{From: caller, To: "unresolved::*.doWork", Kind: graph.EdgeCalls, FilePath: file, Line: 5}})
	require.NoError(t, mi.RunPreEnrichResolveFiles(t.Context(), []string{"repo/caller.ts"}, nil))
	require.True(t, store.fullStarted.Load(), "the scoped run must take its full fallback")
	assertJSCallTarget(t, store, caller, "unresolved::*.doWork")
	notices := logs.FilterMessage("JS/TS member-call rule withheld name-only matches").All()
	require.Len(t, notices, 1)
	require.EqualValues(t, 1, notices[0].ContextMap()["count"])
}

func TestJSTSMemberFunctionInlineHTML(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, first := range []string{"decoy", "provider"} {
			t.Run(backend+"/"+first+"_first", func(t *testing.T) {
				root := t.TempDir()
				decoy, provider := "a.js", "z.js"
				if first == "provider" {
					decoy, provider = provider, decoy
				}
				writeFile(t, filepath.Join(root, decoy), jsMemberDecoy)
				writeFile(t, filepath.Join(root, provider), `export function work() { return 2; }`)
				for _, path := range []string{"caller.html", "caller.htm"} {
					writeFile(t, filepath.Join(root, path), `<script>function run(receiver) { return receiver.work(); }</script>`)
				}
				var g graph.Store = graph.New()
				if backend == "sqlite" {
					g = newFTSStore(t)
				}
				cm := newTestConfigManager(t)
				cm.Global().Repos = []config.RepoEntry{{Name: "repo", Path: root}}
				reg := newTestRegistry()
				reg.Register(languages.NewJavaScriptExtractor())
				reg.Register(languages.NewHTMLExtractor())
				mi := NewMultiIndexer(g, reg, search.NewNull(), cm, zap.NewNop())
				t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
				_, err := mi.IndexAll()
				require.NoError(t, err)
				check := func(t *testing.T) {
					t.Helper()
					assertJSCallTarget(t, g, "repo/caller.html#script:1::run", "unresolved::*.work")
					assertJSCallTarget(t, g, "repo/caller.htm#script:1::run", "unresolved::*.work")
				}
				t.Run("full", check)
				t.Run("scoped", func(t *testing.T) {
					require.NoError(t, mi.RunPreEnrichResolveFiles(t.Context(), []string{"repo/caller.html", "repo/caller.htm", "repo/" + decoy, "repo/" + provider}, nil))
					check(t)
				})
			})
		}
	}
}

func TestJSTSMemberFunctionWithheldNotice(t *testing.T) {
	const mapAlias = `function map() { return 1; } function alias() { const api = { map }; return api.map(); }`
	for _, backend := range []string{"memory", "sqlite"} {
		for _, entry := range []string{"standalone", "workspace", "workspace_scoped"} {
			for _, tc := range []struct {
				name      string
				workDecoy bool
				tsMap     bool
				source    string
				mapTarget string
				count     int
			}{
				{name: "withheld", workDecoy: true, count: 2},
				{name: "no_match"},
				{
					name:      "builtin_collision",
					source:    mapAlias,
					mapTarget: "*.map",
					count:     1,
				},
				{
					name:      "builtin_collision_and_work",
					workDecoy: true,
					source:    mapAlias,
					mapTarget: "*.map",
					count:     3,
				},
				{
					name:      "builtin_collision_ts_candidate",
					tsMap:     true,
					source:    `function alias() { const api = { map }; return api.map(); }`,
					mapTarget: "*.map",
					count:     1,
				},
				{name: "builtin_only", source: `function alias(xs) { return xs.map(f); }`, mapTarget: "builtin"},
			} {
				t.Run(backend+"/"+entry+"/"+tc.name, func(t *testing.T) {
					root := t.TempDir()
					writeFile(t, filepath.Join(root, "caller.js"), `function first(receiver) { return receiver.work(); }
function second(receiver) { return receiver.work(); }
function missing(receiver) { return receiver.absent(); }`+"\n"+tc.source)
					if tc.workDecoy {
						writeFile(t, filepath.Join(root, "decoy.js"), jsMemberDecoy)
						writeFile(t, filepath.Join(root, "other.js"), jsMemberDecoy)
					}
					if tc.tsMap {
						writeFile(t, filepath.Join(root, "decoy.ts"), `function map() { return 1; }`)
					}
					var g graph.Store = graph.New()
					if backend == "sqlite" {
						g = newFTSStore(t)
					}
					core, logs := observer.New(zap.WarnLevel)
					log := zap.New(core)
					reg := newTestRegistry()
					reg.Register(languages.NewJavaScriptExtractor())
					reg.Register(languages.NewTypeScriptExtractor())
					idx := New(g, reg, config.Default().Index, log)
					t.Cleanup(idx.Close)
					if entry != "standalone" {
						idx.SetDeferResolve(true)
						idx.SetRepoPrefix("repo")
					}
					_, err := idx.Index(root)
					require.NoError(t, err)
					if entry != "standalone" {
						cm := newTestConfigManager(t)
						cm.Global().Repos = []config.RepoEntry{{Name: "repo", Path: root}}
						mi := NewMultiIndexer(g, reg, search.NewNull(), cm, log)
						t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
						if entry == "workspace_scoped" {
							require.NoError(t, mi.RunPreEnrichResolveFiles(t.Context(), []string{"repo/caller.js"}, nil))
						} else {
							require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
						}
						require.NoError(t, mi.RunGlobalResolveContext(t.Context()))
					}
					if tc.mapTarget != "" {
						prefix := ""
						if entry != "standalone" {
							prefix = "repo/"
						}
						want := graph.UnresolvedMarker + tc.mapTarget
						if tc.mapTarget == "builtin" {
							want = graph.StubID(strings.TrimSuffix(prefix, "/"), graph.StubKindBuiltin, "js", "array", "map")
						}
						assertJSCallTarget(t, g, prefix+"caller.js::alias", want)
					}
					notices := logs.FilterMessage("JS/TS member-call rule withheld name-only matches").All()
					if tc.count == 0 {
						require.Empty(t, notices)
					} else {
						require.Len(t, notices, 1)
						assert.EqualValues(t, tc.count, notices[0].ContextMap()["count"])
					}
				})
			}
		}
	}
}

func TestJSTSMemberFunctionNoticeAcrossResolvePasses(t *testing.T) {
	for _, backend := range []string{"memory", "sqlite"} {
		for _, route := range []string{"standalone", "full", "scoped"} {
			for _, ext := range []string{"js", "ts"} {
				t.Run(backend+"/"+route+"/decoy_"+ext, func(t *testing.T) {
					root := t.TempDir()
					writeFile(t, filepath.Join(root, "caller.js"), `function run(receiver) { return receiver.work(); }`)
					writeFile(t, filepath.Join(root, "decoy."+ext), jsMemberDecoy)
					var g graph.Store = graph.New()
					if backend == "sqlite" {
						g = newFTSStore(t)
					}
					core, logs := observer.New(zap.InfoLevel)
					log := zap.New(core)
					reg := newTestRegistry()
					reg.Register(languages.NewJavaScriptExtractor())
					reg.Register(languages.NewTypeScriptExtractor())
					idx := New(g, reg, config.Default().Index, log)
					t.Cleanup(idx.Close)
					idx.SetRepoPrefix("repo")
					idx.SetDeferResolve(route != "standalone")
					_, err := idx.Index(root)
					require.NoError(t, err)
					if route != "standalone" {
						cm := newTestConfigManager(t)
						cm.Global().Repos = []config.RepoEntry{{Name: "repo", Path: root}}
						mi := NewMultiIndexer(g, reg, search.NewNull(), cm, log)
						t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
						if route == "scoped" {
							require.NoError(t, mi.RunPreEnrichResolveFiles(t.Context(), []string{"repo/caller.js"}, nil))
							assert.Zero(t, logs.FilterMessage("cross-repo resolve: pass start").Len(), "scoped resolve fell back to a full pass")
						} else {
							require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
						}
					}
					assertJSCallTarget(t, g, "repo/caller.js::run", "unresolved::*.work")
					notices := logs.FilterMessage("JS/TS member-call rule withheld name-only matches").All()
					require.Len(t, notices, 1)
					assert.EqualValues(t, 1, notices[0].ContextMap()["count"])
				})
			}
		}
	}
}

func TestJSTSMemberFunctionCrossRepoBuiltinCollision(t *testing.T) {
	builderIsolateGit(t)
	root := t.TempDir()
	repos := []config.RepoEntry{
		{Name: "dependency", Path: filepath.Join(root, "dependency"), Workspace: "shared"},
		{Name: "app", Path: filepath.Join(root, "app"), Workspace: "shared"},
	}
	for _, repo := range repos {
		require.NoError(t, os.Mkdir(repo.Path, 0o755))
		builderGit(t, repo.Path, "init", "--initial-branch=main")
	}
	const dependency = "dependency/index.js"
	const caller = "app/caller.js"
	writeFile(t, filepath.Join(root, dependency), `export const ignored = 1;
export class Remote { map() {} }
export class Semantic { work() {} }`)
	writeFile(t, filepath.Join(root, caller), `import { ignored } from '../dependency/index.js';
function map() { return 1; }
function alias() { const api = { map }; return api.map(); }
function semantic(receiver) { return receiver.work(); }`)
	const typedCaller = "app/control.ts"
	writeFile(t, filepath.Join(root, typedCaller), `import { Remote } from '../dependency/control.ts';
function typed() { const r: Remote = new Remote(); return r.run(); }`)
	writeFile(t, filepath.Join(root, "dependency/control.ts"), `export class Remote { run() {} }`)
	files := []string{caller, typedCaller}
	for _, ext := range []string{".js", ".ts"} {
		singleton := "dependency/singleton" + ext
		consumer := "app/consumer" + ext
		writeFile(t, filepath.Join(root, singleton), `export class Remote { transmit() {} }
export const service = new Remote()`)
		writeFile(t, filepath.Join(root, consumer), `import { service as svc } from '../`+singleton+`';
export function send() { return svc.transmit(); }`)
		files = append(files, consumer)
	}
	for _, repo := range repos {
		builderGit(t, repo.Path, "add", "-A")
		builderGit(t, repo.Path, "commit", "-q", "-m", "fixture")
	}
	for _, backend := range []string{"memory", "sqlite"} {
		for _, route := range []string{"full", "scoped", "catch_up"} {
			t.Run(backend+"/"+route, func(t *testing.T) {
				var g graph.Store = graph.New()
				if backend == "sqlite" {
					g = newFTSStore(t)
				}
				core, logs := observer.New(zap.InfoLevel)
				reg := newTestRegistry()
				reg.Register(languages.NewJavaScriptExtractor())
				reg.Register(languages.NewTypeScriptExtractor())
				mi := NewMultiIndexer(g, reg, search.NewNull(), newTestConfigManager(t), zap.New(core))
				t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
				mi.SetResolverLSPHelper(crossRepoMemberDefinition{})
				mi.BeginParallelBatch()
				for _, repo := range repos {
					result, err := mi.TrackRepoCtx(t.Context(), repo)
					require.NoError(t, err)
					require.NotNil(t, result)
				}
				require.Equal(t, "shared", g.GetNode(caller+"::alias").WorkspaceID)
				require.Equal(t, "shared", g.GetNode(dependency+"::Remote.map").WorkspaceID)
				switch route {
				case "full":
					require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))
				case "scoped":
					require.NoError(t, mi.RunPreEnrichResolveFiles(t.Context(), files, nil))
					assert.Equal(t, 0, logs.FilterMessage("cross-repo resolve: pass start").Len(), "scoped resolve fell back to a full pass")
				case "catch_up":
					_, err := mi.runMasterResolveWithStats(t.Context(), nil, true, nil)
					require.NoError(t, err)
					assertJSCallTarget(t, g, caller+"::alias", "unresolved::*.map")
					require.NoError(t, mi.RunGlobalResolveContext(t.Context()))
				}
				var imports []string
				for _, e := range g.GetOutEdges(caller) {
					if e.Kind == graph.EdgeImports {
						imports = append(imports, e.To)
					}
				}
				assert.ElementsMatch(t, []string{dependency, dependency + "::ignored"}, imports)
				// A follow-up will resolve these receivers through module-export evidence.
				for _, ext := range []string{".js", ".ts"} {
					consumer := "app/consumer" + ext
					var targets []string
					for _, e := range g.GetOutEdges(consumer) {
						if e.Kind == graph.EdgeImports {
							targets = append(targets, e.To)
						}
					}
					assert.Contains(t, targets, "dependency/singleton"+ext+"::service")
					assertJSCallTarget(t, g, consumer+"::send", "unresolved::*.transmit")
				}
				assertJSCallTarget(t, g, caller+"::alias", "unresolved::*.map")
				for _, control := range []struct {
					from, to, origin string
				}{
					{typedCaller + "::typed", "dependency/control.ts::Remote.run", graph.OriginASTResolved},
					{caller + "::semantic", dependency + "::Semantic.work", graph.OriginLSPResolved},
				} {
					var calls []*graph.Edge
					for _, e := range g.GetOutEdges(control.from) {
						if e.Kind == graph.EdgeCalls && !strings.HasSuffix(e.To, "::Remote") {
							calls = append(calls, e)
						}
					}
					if assert.Len(t, calls, 1, control.from) {
						assert.Equal(t, control.to, calls[0].To, control.from)
						assert.Equal(t, control.origin, calls[0].Origin, control.from)
					}
				}
				notices := logs.FilterMessage("JS/TS member-call rule withheld name-only matches").All()
				if route == "catch_up" {
					require.Empty(t, notices)
				} else {
					require.Len(t, notices, 1)
					// Count map once (local and cross-repo), plus one transmit per language.
					assert.EqualValues(t, 3, notices[0].ContextMap()["count"])
				}
			})
		}
	}
}

// crossRepoMemberDefinition resolves only the selector in the semantic control.
type crossRepoMemberDefinition struct{}

func (crossRepoMemberDefinition) SupportsPath(path string) bool { return path == "app/caller.js" }

func (crossRepoMemberDefinition) Definition(_ string, line int, name string) (string, int, bool) {
	return "dependency/index.js", 3, line == 4 && name == "work"
}

func TestJSTSMemberFunctionNoticeMergesResolveWorkers(t *testing.T) {
	if runtime.NumCPU() < 2 {
		t.Skip("resolver needs at least two CPUs to split the pending edges across workers")
	}
	g := graph.New()
	const file = "repo/caller.js"
	const caller = file + "::run"
	g.AddNode(&graph.Node{ID: caller, Name: "run", Kind: graph.KindFunction, FilePath: file, Language: "javascript", RepoPrefix: "repo"})
	// The two pending edges go to separate workers. The TS-only candidate
	// reaches the master but not the JS caller's cross-repo name bucket,
	// so the retry cannot restore a collision lost in worker aggregation.
	g.AddNode(&graph.Node{ID: "repo/decoy.ts::map", Name: "map", Kind: graph.KindFunction, FilePath: "repo/decoy.ts", Language: "typescript", RepoPrefix: "repo"})
	for _, line := range []int{2, 3} {
		g.AddEdge(&graph.Edge{From: caller, To: "unresolved::*.map", Kind: graph.EdgeCalls, FilePath: file, Line: line})
	}
	core, logs := observer.New(zap.WarnLevel)
	mi := NewMultiIndexer(g, newTestRegistry(), search.NewNull(), newTestConfigManager(t), zap.New(core))
	t.Cleanup(func() { require.NoError(t, mi.Close(context.Background())) })
	require.NoError(t, mi.RunPreEnrichResolve(t.Context(), nil, nil))

	notices := logs.FilterMessage("JS/TS member-call rule withheld name-only matches").All()
	require.Len(t, notices, 1)
	assert.EqualValues(t, 2, notices[0].ContextMap()["count"])
}

func TestJSTSMemberFunctionDoesNotReuseBareCache(t *testing.T) {
	const file, from, decoy = "caller.js", "caller.js::run", "decoy.js::work"
	base := graph.New()
	base.AddNode(&graph.Node{ID: decoy, FilePath: "decoy.js", Kind: graph.KindFunction, Name: "work"})
	cache := map[reuseKey]*reuseVal{{from: from, kind: graph.EdgeCalls, name: "work"}: {to: decoy}}
	for _, tc := range []struct{ name, input, want string }{
		{"bare", "unresolved::work", decoy},
		{"selector", "unresolved::*.work", "unresolved::*.work"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			edge := graph.Edge{From: from, To: tc.input, FilePath: file, Kind: graph.EdgeCalls, Line: 1}
			point, batch := edge, edge
			store := &watcherReadCountingStore{Store: base}
			applyResolvedOutEdges(store, []*graph.Edge{&point}, cache, map[string]struct{}{decoy: {}})
			assert.Equal(t, tc.want, point.To, "point cache reuse")
			applyResolvedOutEdgesFromView([]*graph.Edge{&batch}, cache, map[string]struct{}{decoy: {}})
			assert.Equal(t, tc.want, batch.To, "batch cache reuse")
			// Give point reuse an existing target rather than a pending node
			// to exercise its read-frontier guard independently of the veto.
			point = edge
			applyResolvedOutEdges(store, []*graph.Edge{&point}, cache, nil)
			wantReads := 0
			if tc.name == "bare" {
				wantReads = 1
			}
			assert.Equal(t, wantReads, store.getNodesBatchCalls, "point cache target reads")
		})
	}
}
