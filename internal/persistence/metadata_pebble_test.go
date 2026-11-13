package persistence

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/cockroachdb/pebble/v2/vfs"
)

func TestMetadataCommitRequiresWALSync(t *testing.T) {
	db, err := pebble.Open("metadata", &pebble.Options{FS: vfs.NewMem(), DisableWAL: true})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	batch := db.NewBatch()
	defer batch.Close()
	if err = batch.Set([]byte("record"), []byte("value"), nil); err != nil {
		t.Fatal(err)
	}
	if err = CommitMetadata(batch); err == nil || !strings.Contains(err.Error(), "WAL disabled") {
		t.Fatalf("metadata helper did not require synchronous WAL: %v", err)
	}
}

type metadataCommitSource struct {
	path   string
	dir    string
	tree   *ast.File
	pebble string
}

func metadataCommitSources(t *testing.T, overlays map[string]string) []metadataCommitSource {
	t.Helper()
	var sources []metadataCommitSource
	for _, dir := range []string{".", "../graph/store_pebble"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			path := filepath.Join(dir, name)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if replacement, ok := overlays[path]; ok {
				raw = []byte(replacement)
			}
			tree, err := parser.ParseFile(token.NewFileSet(), path, raw, 0)
			if err != nil {
				t.Fatal(err)
			}
			source := metadataCommitSource{path: path, dir: dir, tree: tree}
			for _, imp := range tree.Imports {
				value, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					t.Fatal(err)
				}
				if value == "github.com/cockroachdb/pebble/v2" {
					source.pebble = "pebble"
					if imp.Name != nil {
						source.pebble = imp.Name.Name
					}
				}
			}
			sources = append(sources, source)
		}
	}
	return sources
}

type metadataCommitType string

const (
	metadataDB     metadataCommitType = "$metadata-db"
	metadataBatch  metadataCommitType = "$metadata-batch"
	graphBaseDB    metadataCommitType = "$graph-base-db"
	graphBaseBatch metadataCommitType = "$graph-base-batch"
)

func metadataSourceType(source metadataCommitSource, expression ast.Expr) metadataCommitType {
	switch expression := expression.(type) {
	case *ast.StarExpr:
		return metadataSourceType(source, expression.X)
	case *ast.Ident:
		return metadataCommitType(source.dir + "." + expression.Name)
	case *ast.SelectorExpr:
		pkg, ok := expression.X.(*ast.Ident)
		if !ok || source.pebble == "" || pkg.Name != source.pebble {
			return ""
		}
		// These are the native payload base's DB and batch declarations and
		// its read-only sealed-base open, not catalog metadata persistence.
		graphBase := source.dir != "." && (filepath.Base(source.path) == "base.go" || filepath.Base(source.path) == "seal.go")
		switch expression.Sel.Name {
		case "DB":
			if graphBase {
				return graphBaseDB
			}
			return metadataDB
		case "Batch":
			if graphBase {
				return graphBaseBatch
			}
			return metadataBatch
		}
	}
	return ""
}

func metadataExpressionType(source metadataCommitSource, expression ast.Expr, variables map[string]metadataCommitType, fields map[metadataCommitType]map[string]metadataCommitType) metadataCommitType {
	switch expression := expression.(type) {
	case *ast.Ident:
		return variables[expression.Name]
	case *ast.SelectorExpr:
		return fields[metadataExpressionType(source, expression.X, variables, fields)][expression.Sel.Name]
	case *ast.CallExpr:
		selector, ok := expression.Fun.(*ast.SelectorExpr)
		if !ok {
			return ""
		}
		if pkg, ok := selector.X.(*ast.Ident); ok && source.pebble != "" && pkg.Name == source.pebble && selector.Sel.Name == "Open" {
			return metadataSourceType(source, &ast.SelectorExpr{X: pkg, Sel: ast.NewIdent("DB")})
		}
		receiver := metadataExpressionType(source, selector.X, variables, fields)
		if selector.Sel.Name == "NewBatch" || selector.Sel.Name == "NewIndexedBatch" {
			if receiver == metadataDB {
				return metadataBatch
			}
			if receiver == graphBaseDB {
				return graphBaseBatch
			}
		}
	}
	return ""
}

func metadataFunctionVariables(source metadataCommitSource, function *ast.FuncDecl, fields map[metadataCommitType]map[string]metadataCommitType) map[string]metadataCommitType {
	variables := map[string]metadataCommitType{}
	for _, parameters := range []*ast.FieldList{function.Recv, function.Type.Params, function.Type.Results} {
		if parameters == nil {
			continue
		}
		for _, field := range parameters.List {
			for _, name := range field.Names {
				variables[name.Name] = metadataSourceType(source, field.Type)
			}
		}
	}
	// Alias facts are local to a function. Metadata wins if one variable can
	// receive both DB kinds, so a graph-base alias cannot hide metadata use.
	for changed := true; changed; {
		changed = false
		assign := func(name string, kind metadataCommitType) {
			previous := variables[name]
			if kind != "" && (previous == "" || previous == graphBaseDB && kind == metadataDB || previous == graphBaseBatch && kind == metadataBatch) {
				variables[name] = kind
				changed = true
			}
		}
		ast.Inspect(function.Body, func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.AssignStmt:
				for i, right := range node.Rhs {
					if i < len(node.Lhs) {
						if name, ok := node.Lhs[i].(*ast.Ident); ok {
							assign(name.Name, metadataExpressionType(source, right, variables, fields))
						}
					}
				}
			case *ast.ValueSpec:
				for i, name := range node.Names {
					if node.Type != nil {
						assign(name.Name, metadataSourceType(source, node.Type))
					} else if i < len(node.Values) {
						assign(name.Name, metadataExpressionType(source, node.Values[i], variables, fields))
					}
				}
			}
			return true
		})
	}
	return variables
}

func metadataCommitProblems(sources []metadataCommitSource) []string {
	fields := map[metadataCommitType]map[string]metadataCommitType{}
	embedded := map[metadataCommitType][]metadataCommitType{}
	for _, source := range sources {
		ast.Inspect(source.tree, func(node ast.Node) bool {
			spec, ok := node.(*ast.TypeSpec)
			if !ok {
				return true
			}
			structure, ok := spec.Type.(*ast.StructType)
			if !ok {
				return true
			}
			key := metadataCommitType(source.dir + "." + spec.Name.Name)
			fields[key] = map[string]metadataCommitType{}
			for _, field := range structure.Fields.List {
				kind := metadataSourceType(source, field.Type)
				if len(field.Names) == 0 {
					embedded[key] = append(embedded[key], kind)
				}
				for _, name := range field.Names {
					fields[key][name.Name] = kind
				}
			}
			return true
		})
	}
	for changed := true; changed; {
		changed = false
		for key, parents := range embedded {
			for _, parent := range parents {
				for name, kind := range fields[parent] {
					if _, found := fields[key][name]; !found {
						fields[key][name] = kind
						changed = true
					}
				}
			}
		}
	}
	var problems []string
	calls := 0
	for _, source := range sources {
		for _, declaration := range source.tree.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || function.Body == nil {
				continue
			}
			variables := metadataFunctionVariables(source, function, fields)
			ast.Inspect(function.Body, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				selector, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				receiver := metadataExpressionType(source, selector.X, variables, fields)
				if selector.Sel.Name == "Commit" && receiver == metadataBatch {
					if source.dir != "." || source.path != "metadata_pebble.go" || function.Name.Name != "CommitMetadata" {
						problems = append(problems, "native metadata Commit outside helper: "+source.path)
						return true
					}
					calls++
					if len(call.Args) != 1 {
						problems = append(problems, "metadata Commit options: "+source.path)
						return true
					}
					mode, ok := call.Args[0].(*ast.SelectorExpr)
					if !ok {
						problems = append(problems, "metadata helper is not synchronous: "+source.path)
						return true
					}
					pkg, ok := mode.X.(*ast.Ident)
					if !ok || pkg.Name != source.pebble || mode.Sel.Name != "Sync" {
						problems = append(problems, "metadata helper is not synchronous: "+source.path)
					}
				}
				if receiver == metadataDB {
					switch selector.Sel.Name {
					case "Set", "Merge", "Delete", "SingleDelete", "DeleteRange", "Apply", "ApplyNoSyncWait", "LogData", "Ingest", "IngestExternalFiles", "Excise", "IngestAndExcise":
						problems = append(problems, "direct native metadata DB mutation "+selector.Sel.Name+" in "+source.path)
					}
				}
				return true
			})
		}
	}
	if calls != 1 {
		problems = append(problems, fmt.Sprintf("metadata Commit sites=%d want one", calls))
	}
	return problems
}

// Scan every non-test Go file in both packages, including files that use a
// catalog-native field without importing Pebble. Graph-base DB/batch values
// and SQLite transactions are not catalog/authored metadata commits.
func TestMetadataCommitSites(t *testing.T) {
	for _, problem := range metadataCommitProblems(metadataCommitSources(t, nil)) {
		t.Error(problem)
	}
}

func TestMetadataCommitSitesRejectBypasses(t *testing.T) {
	cases := []struct {
		name string
		path string
		body string
	}{
		{"catalog-field", "../graph/store_pebble/catalog_pebble_catalog.go", `func metadataProbe(c *catalog) { _ = c.native.db.Set([]byte("k"), []byte("v"), nil) }`},
		{"catalog-db-alias", "../graph/store_pebble/catalog_pebble_catalog.go", `func metadataProbe(c *catalog) { db := c.native.db; alias := db; _ = alias.Set([]byte("k"), []byte("v"), nil) }`},
		{"catalog-batch-alias", "../graph/store_pebble/catalog_pebble_catalog.go", `func metadataProbe(c *catalog) { batch := c.native.db.NewBatch(); alias := batch; _ = alias.Commit(nil) }`},
		{"outside-catalog-prefix", "../graph/store_pebble/generation_observations.go", `func metadataProbe(c *catalog) { _ = c.native.db.Set([]byte("k"), []byte("v"), nil) }`},
		{"open-result-alias", "../graph/store_pebble/catalog_pebble_adapter.go", `func metadataProbe() { db, _ := pebble.Open("unused", nil); alias := db; _ = alias.Set([]byte("k"), []byte("v"), nil) }`},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			raw, err := os.ReadFile(test.path)
			if err != nil {
				t.Fatal(err)
			}
			overlays := map[string]string{test.path: string(raw) + "\n" + test.body + "\n"}
			problems := metadataCommitProblems(metadataCommitSources(t, overlays))
			if len(problems) == 0 || !strings.Contains(strings.Join(problems, "\n"), test.path) {
				t.Fatalf("metadata bypass was not refused at %s: %v", test.path, problems)
			}
		})
	}
	t.Run("named-import-alias", func(t *testing.T) {
		path := "../graph/store_pebble/catalog_pebble_adapter.go"
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		source := strings.ReplaceAll(string(raw), "pebble.", "nativePebble.")
		source = strings.Replace(source, `"github.com/cockroachdb/pebble/v2"`, `nativePebble "github.com/cockroachdb/pebble/v2"`, 1)
		source += `
func metadataProbe() { db, _ := nativePebble.Open("unused", nil); alias := db; _ = alias.Set([]byte("k"), []byte("v"), nil) }
`
		if problems := metadataCommitProblems(metadataCommitSources(t, map[string]string{path: source})); len(problems) == 0 {
			t.Fatal("named-import metadata bypass was not refused")
		}
	})
	t.Run("helper-no-sync", func(t *testing.T) {
		path := "metadata_pebble.go"
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		source := strings.Replace(string(raw), "pebble.Sync", "pebble.NoSync", 1)
		if problems := metadataCommitProblems(metadataCommitSources(t, map[string]string{path: source})); len(problems) == 0 {
			t.Fatal("unsynced metadata helper was not refused")
		}
	})
}
