package resolver

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser/languages"
)

// TestRendersChildImportBindsViaImport proves an EdgeRendersChild (`<Button/>`)
// binds to the EXACT component the caller file imported under that name —
// disambiguating two same-named components in different directories by
// ground-truth import binding, where a directory-proximity guess would pick
// the wrong (nearer) one. The bound edge is stamped resolution=import_binding
// at OriginASTResolved.
func TestRendersChildImportBindsViaImport(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "src/app/App.tsx", Kind: graph.KindFile, Name: "App.tsx", FilePath: "src/app/App.tsx", Language: "typescript"})
	g.AddNode(&graph.Node{ID: "src/app/App.tsx::App", Kind: graph.KindFunction, Name: "App", FilePath: "src/app/App.tsx"})
	// The imported Button lives far from the caller; a same-named decoy sits in
	// a sibling dir right next to the caller (where dir-proximity would land).
	g.AddNode(&graph.Node{ID: "src/far/Button.tsx", Kind: graph.KindFile, Name: "Button.tsx", FilePath: "src/far/Button.tsx", Language: "typescript"})
	g.AddNode(&graph.Node{ID: "src/far/Button.tsx::Button", Kind: graph.KindFunction, Name: "Button", FilePath: "src/far/Button.tsx"})
	g.AddNode(&graph.Node{ID: "src/app/components/Button.tsx::Button", Kind: graph.KindFunction, Name: "Button", FilePath: "src/app/components/Button.tsx"})

	g.AddEdge(&graph.Edge{From: "src/app/App.tsx", To: "unresolved::import::../far/Button", Kind: graph.EdgeImports, FilePath: "src/app/App.tsx"})
	rc := &graph.Edge{From: "src/app/App.tsx::App", To: "unresolved::Button", Kind: graph.EdgeRendersChild, FilePath: "src/app/App.tsx"}
	g.AddEdge(rc)

	r := New(g)
	if _, changed := r.resolveEdge(rc, &ResolveStats{}); !changed {
		t.Fatal("renders-child edge was not resolved")
	}
	if rc.To != "src/far/Button.tsx::Button" {
		t.Errorf("bound to %q, want the IMPORTED src/far/Button.tsx::Button (not the near decoy)", rc.To)
	}
	if rc.Meta["resolution"] != "import_binding" {
		t.Errorf("resolution=%v, want import_binding", rc.Meta["resolution"])
	}
	if rc.Origin != graph.OriginASTResolved {
		t.Errorf("origin=%v, want OriginASTResolved", rc.Origin)
	}
}

// TestRendersChildImportNamedAndAliased covers the named (`import { Button }`)
// and aliased (`import { Button as Btn }`) binding forms.
func TestRendersChildImportNamedAndAliased(t *testing.T) {
	g := graph.New()
	g.AddNode(&graph.Node{ID: "src/ui/Card.tsx", Kind: graph.KindFile, Name: "Card.tsx", FilePath: "src/ui/Card.tsx", Language: "typescript"})
	g.AddNode(&graph.Node{ID: "src/ui/Card.tsx::Card", Kind: graph.KindFunction, Name: "Card", FilePath: "src/ui/Card.tsx"})
	g.AddNode(&graph.Node{ID: "src/widgets/Avatar.tsx", Kind: graph.KindFile, Name: "Avatar.tsx", FilePath: "src/widgets/Avatar.tsx", Language: "typescript"})
	g.AddNode(&graph.Node{ID: "src/widgets/Avatar.tsx::Avatar", Kind: graph.KindFunction, Name: "Avatar", FilePath: "src/widgets/Avatar.tsx"})

	// Named import: import { Avatar } from '../widgets/Avatar'
	g.AddEdge(&graph.Edge{From: "src/ui/Card.tsx", To: "unresolved::import::../widgets/Avatar::Avatar", Kind: graph.EdgeImports, FilePath: "src/ui/Card.tsx"})
	// Aliased import of the same module: import { Avatar as Ava }
	g.AddEdge(&graph.Edge{From: "src/ui/Card.tsx", To: "unresolved::import::../widgets/Avatar::Avatar", Kind: graph.EdgeImports, FilePath: "src/ui/Card.tsx", Alias: "Ava"})

	r := New(g)

	named := &graph.Edge{From: "src/ui/Card.tsx::Card", To: "unresolved::Avatar", Kind: graph.EdgeRendersChild, FilePath: "src/ui/Card.tsx"}
	g.AddEdge(named)
	r.resolveEdge(named, &ResolveStats{})
	if named.To != "src/widgets/Avatar.tsx::Avatar" {
		t.Errorf("named import: bound to %q, want src/widgets/Avatar.tsx::Avatar", named.To)
	}

	aliased := &graph.Edge{From: "src/ui/Card.tsx::Card", To: "unresolved::Ava", Kind: graph.EdgeRendersChild, FilePath: "src/ui/Card.tsx"}
	g.AddEdge(aliased)
	r.resolveEdge(aliased, &ResolveStats{})
	if aliased.To != "src/widgets/Avatar.tsx::Avatar" {
		t.Errorf("aliased import (<Ava/>): bound to %q, want src/widgets/Avatar.tsx::Avatar", aliased.To)
	}
}

// Exercise the real extractor and the full resolver pass, including imports
// that may already have been resolved by the time JSX is visited.
func TestRendersChildImportSource(t *testing.T) {
	for _, tc := range []struct {
		name, ext, real, other, spec string
	}{
		{"jsx", ".jsx", "real.jsx", "other.jsx", "./real.jsx"},
		{"jsx reversed IDs", ".jsx", "a-real.jsx", "z-other.jsx", "./a-real.jsx"},
		{"tsx", ".tsx", "real.tsx", "other.tsx", "./real.tsx"},
		{"emitted js", ".tsx", "real.tsx", "other.tsx", "./real.js"},
		{"emitted jsx", ".tsx", "real.tsx", "other.tsx", "./real.jsx"},
		{"extensionless", ".jsx", "real.jsx", "other.jsx", "./real"},
		{"index", ".jsx", "dir/index.jsx", "other.jsx", "./dir"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := "app" + tc.ext
			g := buildGraphFromSources(t, map[string]string{
				app: `import { Child } from '` + tc.spec + `';
import { Child as OtherChild } from './` + tc.other + `';
export function App() { return <Child />; }
export function Alias() { return <OtherChild />; }
function Local() { return <span/>; }
export function LocalApp() { return <Local/>; }
function helper() { return 1; }
export function Call() { return helper(); }`,
				tc.real:  `export function Child() { return <span>real</span>; }`,
				tc.other: `export function Child() { return <span>other</span>; }`,
			})
			New(g).ResolveAll()
			assertRenderedTarget(t, g, app+"::App", tc.real+"::Child", true)
			assertRenderedTarget(t, g, app+"::Alias", tc.other+"::Child", true)
			assertRenderedTarget(t, g, app+"::LocalApp", app+"::Local", false)
			if got := callEdgeTo(g, app+"::Call", 8); got != app+"::helper" {
				t.Errorf("ordinary call: got %q, want %q", got, app+"::helper")
			}
		})
	}
}

func TestRendersChildDirectorySpecifier(t *testing.T) {
	const app = "ui/pages/app.tsx"
	for _, tc := range []struct{ spec, index string }{
		{".", "ui/pages/index.tsx"},
		{"..", "ui/index.jsx"},
	} {
		for _, tag := range []string{"Child", "Missing"} {
			t.Run(tc.spec+"/"+tag, func(t *testing.T) {
				g := buildGraphFromSources(t, map[string]string{
					app:      `import { ` + tag + ` } from '` + tc.spec + `'; export function App() { return <` + tag + `/>; }`,
					tc.index: `export function Child() {}`,
				})
				edges := slices.Collect(g.EdgesByKind(graph.EdgeRendersChild))
				require.Len(t, edges, 1)
				e := edges[0]
				New(g).resolveEdge(e, &ResolveStats{})
				if tag == "Missing" {
					require.Equal(t, "unresolved::Missing", e.To)
					require.Equal(t, tc.spec+"::Missing", e.Meta["jsx_relative_import_miss"])
					return
				}
				require.Equal(t, tc.index+"::Child", e.To)
				require.Equal(t, "import_binding", e.Meta["resolution"])
			})
		}
	}
}

func TestRendersChildDirectoryWithoutIndex(t *testing.T) {
	g := buildGraphFromSources(t, map[string]string{
		"ui/app.tsx":         `import { Child } from '.'; export function App() { return <Child/>; }`,
		"ui/index/index.tsx": `export function Child() {}`,
	})
	New(g).ResolveAll()
	assertRenderedTarget(t, g, "ui/app.tsx::App", "unresolved::Child", false)
}

func TestRendersChildNamedBarrelImport(t *testing.T) {
	const binding = "components/index.ts::Button"
	const definition = "components/Button.tsx::Button"
	g := buildGraphFromSources(t, map[string]string{
		"Page.tsx": `import { Button } from './components';
export function Page() { return <Button/>; }
export function callButton() { return Button(); }`,
		"components/index.ts":   `export { Button } from './Button';`,
		"components/Button.tsx": `export function Button() { return <span/>; }`,
	})
	New(g).ResolveAll()

	assertRenderedTarget(t, g, "Page.tsx::Page", binding, true)
	if got := callEdgeTo(g, "Page.tsx::callButton", 3); got != definition {
		t.Errorf("Button() calls %q, want %q", got, definition)
	}
	for _, e := range g.GetOutEdges(binding) {
		if e.Kind == graph.EdgeReExports && e.To == definition {
			return
		}
	}
	t.Errorf("missing re-export from %s to %s", binding, definition)
}

func TestRendersChildWildcardBarrelImport(t *testing.T) {
	g := buildGraphFromSources(t, map[string]string{
		"Page.tsx":              `import { Button } from './components'; export function Page() { return <Button/>; }`,
		"components/index.ts":   `export * from './Button';`,
		"components/Button.tsx": `export function Button() { return <span/>; }`,
	})
	New(g).ResolveAll()
	assertRenderedTarget(t, g, "Page.tsx::Page", "components/Button.tsx::Button", false)
}

func TestRendersChildMissingNamedBarrelExport(t *testing.T) {
	g := buildGraphFromSources(t, map[string]string{
		"Page.tsx":            `import { Button } from './components/index.ts'; export function Page() { return <Button/>; }`,
		"components/index.ts": `export { Other } from './x';`,
		"components/x.ts":     `export const Other = 1;`,
		"Button.tsx":          `export function Button() { return null; }`,
	})
	// Resolve the JSX edge before the unrelated named re-export settles.
	edges := slices.Collect(g.EdgesByKind(graph.EdgeRendersChild))
	require.Len(t, edges, 1)
	New(g).resolveEdge(edges[0], &ResolveStats{})
	require.Equal(t, "unresolved::Button", edges[0].To)
}

func TestRendersChildResolvedWildcardBarrelImport(t *testing.T) {
	const barrel = "components/index.ts"
	const target = "components/Button.tsx"
	g := buildGraphFromSources(t, map[string]string{
		"Page.tsx": `import { Button } from './components/index.ts'; export function Page() { return <Button/>; }`,
		barrel:     `export {};`,
		target:     `export function Button() { return null; }`,
	})
	// The wildcard re-export has already resolved to the file, not a symbol.
	g.AddEdge(&graph.Edge{From: barrel, To: target, Kind: graph.EdgeReExports, FilePath: barrel, Line: 1})
	New(g).ResolveAll()
	assertRenderedTarget(t, g, "Page.tsx::Page", target+"::Button", false)
}

func TestRendersChildRetryAfterWildcardReExport(t *testing.T) {
	const barrel = "components/index.ts"
	g := buildGraphFromSources(t, map[string]string{
		"Page.tsx":              `import { Button } from './components/index.ts'; export function Page() { return <Button/>; }`,
		barrel:                  `export {};`,
		"components/Button.tsx": `export function Button() { return null; }`,
	})
	rendered := func() *graph.Edge {
		t.Helper()
		edges := slices.Collect(g.EdgesByKind(graph.EdgeRendersChild))
		require.Len(t, edges, 1)
		return edges[0]
	}
	New(g).ResolveAll()
	edge := rendered()
	require.Equal(t, "unresolved::Button", edge.To)
	require.Equal(t, "./components/index.ts::Button", edge.Meta[jsxRelativeImportMiss])

	res, err := languages.NewTypeScriptExtractor().Extract(barrel, []byte(`export * from './Button';`))
	require.NoError(t, err)
	loadExtract(t, g, res)
	New(g).ResolveAll()

	edge = rendered()
	require.Equal(t, "components/Button.tsx::Button", edge.To)
	require.NotContains(t, edge.Meta, jsxRelativeImportMiss)
}

func TestRendersChildEmittedModuleExtension(t *testing.T) {
	for _, tc := range []struct{ spec, target string }{
		{"./Button.mjs", "Button.mts"},
		{"./Button.cjs", "Button.cts"},
	} {
		t.Run(tc.spec, func(t *testing.T) {
			g := buildGraphFromSources(t, map[string]string{
				"app.tsx":   `import { Button } from '` + tc.spec + `'; export function App() { return <Button/>; }`,
				"decoy.tsx": `export function Button() { return <span/>; }`,
			})
			res, err := languages.NewTypeScriptExtractor().Extract(tc.target, []byte(`export function Button() { return null; }`))
			if err != nil {
				t.Fatal(err)
			}
			loadExtract(t, g, res)
			New(g).ResolveAll()
			assertRenderedTarget(t, g, "app.tsx::App", tc.target+"::Button", true)
		})
	}
}

func TestRendersChildModuleImportFallback(t *testing.T) {
	for _, tc := range []struct{ name, app, file, src, tag, want string }{
		{"default", `import Button from './real.jsx';`, "real.jsx", `export default function Button() {}`, "Button", "real.jsx::Button"},
		// JS records the declaration name, not its default-export status.
		{"renamed default", `import Button from './real.jsx';`, "real.jsx", `export default function Widget() {}`, "Button", "unresolved::Button"},
		{"default provider", `import ChildProvider from './providers/ChildProvider.jsx';`, "providers/ChildProvider.jsx", `export default function Child() {}`, "ChildProvider", "providers/ChildProvider.jsx::Child"},
		{"side effect", `import './Child.css'; function Child() {}`, "", "", "Child", "app.jsx::Child"},
		{"side effect jsx", `import './Child.jsx'; function Child() {}`, "Child.jsx", `export function Child() {}`, "Child", "app.jsx::Child"},
		{"side effect extensionless", `import './Child'; function Child() {}`, "Child.jsx", `export function Child() {}`, "Child", "app.jsx::Child"},
		{"lazy", `const Child = React.lazy(() => import('./Child'));`, "Child.jsx", `export default function Child() {}`, "Child", "Child.jsx::Child"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{"app.jsx": tc.app + "\nexport function App() { return <" + tc.tag + "/>; }"}
			if tc.file != "" {
				files[tc.file] = tc.src
			}
			g := buildGraphFromSources(t, files)
			New(g).ResolveAll()
			ResolveReactHooksContext(g)
			assertRenderedTarget(t, g, "app.jsx::App", tc.want, false)
			if tc.want == "app.jsx::Child" {
				edges := slices.Collect(g.EdgesByKind(graph.EdgeRendersChild))
				require.Len(t, edges, 1)
				e := edges[0]
				resolution, stamped := e.Meta["resolution"]
				if e.Origin != graph.OriginASTInferred || e.Confidence != 0 || stamped {
					t.Errorf("local edge metadata = origin %q, confidence %v, resolution %v (present: %t); want ast_inferred, 0, no resolution stamp", e.Origin, e.Confidence, resolution, stamped)
				}
			}
		})
	}
}

func TestRendersChildLocalExportAlias(t *testing.T) {
	g := buildGraphFromSources(t, map[string]string{
		"app.jsx":  `import { Public as Child } from './real.jsx'; export function App() { return <Child/>; }`,
		"real.jsx": `function Child() {} export { Child as Public };`,
	})
	New(g).ResolveAll()
	assertRenderedTarget(t, g, "app.jsx::App", "real.jsx::Child", true)
}

func TestRendersChildExportNameBeatsLocalName(t *testing.T) {
	g := buildGraphFromSources(t, map[string]string{
		"app.jsx":  `import { Avatar as Ava } from './real.jsx'; export function App() { return <Ava/>; }`,
		"real.jsx": `export function Avatar() {} function Ava() {}`,
	})
	New(g).ResolveAll()
	assertRenderedTarget(t, g, "app.jsx::App", "real.jsx::Avatar", true)
}

func TestRendersChildNamedMissSameBasename(t *testing.T) {
	g := buildGraphFromSources(t, map[string]string{
		"app.jsx":   `import { Child } from './Child.jsx'; export function App() { return <Child/>; }`,
		"Child.jsx": `export function Other() {}`,
		"decoy.jsx": `export function Child() {}`,
	})
	New(g).ResolveAll()
	assertRenderedTarget(t, g, "app.jsx::App", "unresolved::Child", false)
}

func TestRendersChildImportMiss(t *testing.T) {
	for _, name := range []string{"Child", "ChildProvider"} {
		for _, missingFile := range []bool{false, true} {
			label := name + "/missing-export"
			if missingFile {
				label = name + "/missing-file"
			}
			t.Run(label, func(t *testing.T) {
				files := map[string]string{
					"app.jsx": `import { ` + name + ` } from './real.jsx';
export function App() { return <` + name + `/>; }`,
					"providers/decoy.jsx": `export function ` + name + `() { return <span/>; }`,
				}
				if !missingFile {
					files["real.jsx"] = `export function Different() { return <span/>; }`
				}
				g := buildGraphFromSources(t, files)
				New(g).ResolveAll()
				assertRenderedTarget(t, g, "app.jsx::App", "unresolved::"+name, false)
				// Imports have settled and the named edge may have collapsed into
				// the module edge. A second resolve must retain the refusal.
				New(g).ResolveAll()
				ResolveReactHooksContext(g)
				assertRenderedTarget(t, g, "app.jsx::App", "unresolved::"+name, false)
			})
		}
	}
}

func TestRendersChildConventionWithoutImport(t *testing.T) {
	g := buildGraphFromSources(t, map[string]string{
		"app.jsx":             `export function App() { return <ChildProvider/>; }`,
		"providers/decoy.jsx": `export function Child() { return <span/>; }`,
	})
	New(g).ResolveAll()
	ResolveReactHooksContext(g)
	assertRenderedTarget(t, g, "app.jsx::App", "providers/decoy.jsx::Child", false)
}

func assertRenderedTarget(t *testing.T, g graph.Store, from, want string, viaImport bool) {
	t.Helper()
	count := 0
	for _, e := range g.GetOutEdges(from) {
		if e.Kind != graph.EdgeRendersChild {
			continue
		}
		count++
		if e.To != want {
			t.Errorf("%s renders %q, want %q", from, e.To, want)
		}
		if viaImport && (e.Meta["resolution"] != "import_binding" || e.Origin != graph.OriginASTResolved) {
			t.Errorf("%s not bound by import: origin=%v meta=%v", from, e.Origin, e.Meta)
		}
	}
	if count != 1 {
		t.Errorf("%s has %d renders-child edges, want 1", from, count)
	}
}
