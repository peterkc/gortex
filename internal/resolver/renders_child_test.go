package resolver

import (
	"testing"

	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/parser"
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

func TestRendersChildLocalBinding(t *testing.T) {
	for _, ext := range []string{".jsx", ".tsx"} {
		for _, decoyFirst := range []bool{true, false} {
			first, second := "a"+ext, "z"+ext
			if !decoyFirst {
				first, second = second, first
			}
			t.Run(first, func(t *testing.T) {
				app := "app" + ext
				g := buildGraphFromSources(t, map[string]string{
					app: `function Foo() { return <span/>; }
export function Plain(Component) { return <Component/>; }
export function Shorthand({ Component }) { return <Component></Component>; }
export function Renamed({ as: Component }) { return <Component/>; }
export function Default(Component = Foo) { return <Component/>; }
export function NestedDefault({ Component = Foo }) { return <Component/>; }
export function Local() { const Component = Foo; return <Component/>; }
export function Block(ok) { if (ok) { let Component = Foo; return <Component/>; } return null; }
export const Arrow = Component => <Component/>;
`,
				})
				var extParser parser.Extractor = languages.NewJavaScriptExtractor()
				if ext == ".tsx" {
					extParser = languages.NewTypeScriptExtractor()
				}
				for _, path := range []string{first, second} {
					res, err := extParser.Extract(path, []byte(`export function Component() { return <span/>; }`))
					if err != nil {
						t.Fatal(err)
					}
					loadExtract(t, g, res)
				}
				New(g).ResolveAll()
				for _, owner := range []string{"Plain", "Shorthand", "Renamed", "Default", "NestedDefault", "Local", "Block", "Arrow"} {
					assertRenderedTarget(t, g, app+"::"+owner, "unresolved::Component", false)
				}
			})
		}
	}
}

func TestRendersChildLocalBindingControls(t *testing.T) {
	for _, ext := range []string{".jsx", ".tsx"} {
		t.Run(ext, func(t *testing.T) {
			app, local, imported := "app"+ext, "local"+ext, "component"+ext
			g := buildGraphFromSources(t, map[string]string{
				imported: `export function Component() { return <span/>; }`,
				app: `import { Component } from './` + imported + `';
export function Shadow(Component) { return <Component/>; }
export function Imported() { return <Component/>; }
export function PropertyKey({ Component: Other }) { return <Component/>; }
export function DefaultValue(Other = Component) { return <Component/>; }
export function SiblingBlock(ok) { if (ok) { const Component = () => null; } return <Component/>; }
`,
				local: `function ModuleComponent() { return <span/>; }
export function Module() { return <div><ModuleComponent/></div>; }
export function Member(ModuleComponent) { return <ModuleComponent.Part/>; }
`,
			})
			New(g).ResolveAll()
			assertRenderedTarget(t, g, app+"::Shadow", "unresolved::Component", false)
			for _, owner := range []string{"Imported", "PropertyKey", "DefaultValue", "SiblingBlock"} {
				assertRenderedTarget(t, g, app+"::"+owner, imported+"::Component", true)
			}
			assertRenderedTarget(t, g, local+"::Module", local+"::ModuleComponent", false)
			assertRenderedTarget(t, g, local+"::Member", "unresolved::ModuleComponent.Part", false)
			for _, e := range g.GetOutEdges(local + "::Member") {
				if e.Kind == graph.EdgeRendersChild && e.Meta[graph.MetaJSXLocalBinding] != nil {
					t.Errorf("member tag was marked as a bare local binding: %v", e.Meta)
				}
			}
		})
	}
}

func TestRendersChildLocalBindingSecondaryPasses(t *testing.T) {
	t.Run("react", func(t *testing.T) {
		g := buildGraphFromSources(t, map[string]string{
			"app.jsx": `export function Dynamic(ChildProvider) { return <ChildProvider/>; }
export function Static() { return <ChildProvider/>; }`,
			"providers/child.jsx": `export function Child() { return <span/>; }`,
		})
		New(g).ResolveAll()
		assertRenderedTarget(t, g, "app.jsx::Dynamic", "unresolved::ChildProvider", false)
		assertRenderedTarget(t, g, "app.jsx::Static", "unresolved::ChildProvider", false)
		ResolveReactHooksContext(g)
		assertRenderedTarget(t, g, "app.jsx::Dynamic", "unresolved::ChildProvider", false)
		assertRenderedTarget(t, g, "app.jsx::Static", "providers/child.jsx::Child", false)
	})
	t.Run("cross-repo", func(t *testing.T) {
		g := buildGraphFromSources(t, map[string]string{
			"app.jsx":       `export function Dynamic(Component) { return <Component/>; }`,
			"component.jsx": `export function Component() { return <span/>; }`,
		})
		// CrossRepoResolver also tries same-repo candidates on still-unresolved edges.
		NewCrossRepo(g).ResolveAll()
		assertRenderedTarget(t, g, "app.jsx::Dynamic", "unresolved::Component", false)
	})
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
