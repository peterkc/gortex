package persistence

import (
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

func TestMetadataPebbleCommitRequiresWALSync(t *testing.T) {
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

// The check covers native catalog/authored/migration files and this helper.
// Graph-base commits are deliberately outside the metadata boundary.
func TestMetadataPebbleCommitSourceBoundary(t *testing.T) {
	calls := 0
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
			helper := dir == "." && name == "metadata_pebble.go"
			family := strings.HasPrefix(name, "catalog_") || strings.HasPrefix(name, "authored_") || strings.HasPrefix(name, "sidecar_migrate")
			if !helper && !family {
				continue
			}
			path := filepath.Join(dir, name)
			tree, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			native := false
			alias := "pebble"
			for _, imp := range tree.Imports {
				value, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					t.Fatal(err)
				}
				if value == "github.com/cockroachdb/pebble/v2" {
					native = true
					if imp.Name != nil {
						alias = imp.Name.Name
					}
				}
			}
			if !native {
				continue
			}
			dbFields, dbVars := map[string]bool{}, map[string]bool{}
			ast.Inspect(tree, func(n ast.Node) bool {
				f, ok := n.(*ast.Field)
				if !ok {
					return true
				}
				ptr, ok := f.Type.(*ast.StarExpr)
				if !ok {
					return true
				}
				typ, ok := ptr.X.(*ast.SelectorExpr)
				if !ok || typ.Sel.Name != "DB" {
					return true
				}
				pkg, ok := typ.X.(*ast.Ident)
				if !ok || pkg.Name != alias {
					return true
				}
				for _, name := range f.Names {
					dbFields[name.Name] = true
					dbVars[name.Name] = true
				}
				return true
			})
			isDB := func(x ast.Expr) bool {
				switch x := x.(type) {
				case *ast.Ident:
					return dbVars[x.Name]
				case *ast.SelectorExpr:
					return dbFields[x.Sel.Name]
				}
				return false
			}
			// Follow explicit native Open results and ordinary local aliases.
			for changed := true; changed; {
				changed = false
				ast.Inspect(tree, func(n ast.Node) bool {
					a, ok := n.(*ast.AssignStmt)
					if !ok {
						return true
					}
					for i, rhs := range a.Rhs {
						nativeDB := isDB(rhs)
						if call, ok := rhs.(*ast.CallExpr); ok {
							if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Open" {
								if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == alias {
									nativeDB = true
								}
							}
						}
						if nativeDB && i < len(a.Lhs) {
							if id, ok := a.Lhs[i].(*ast.Ident); ok && !dbVars[id.Name] {
								dbVars[id.Name] = true
								changed = true
							}
						}
					}
					return true
				})
			}
			ast.Inspect(tree, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				if sel.Sel.Name == "Commit" {
					if !helper {
						t.Errorf("native metadata Commit outside helper: %s", path)
						return true
					}
					calls++
					if len(call.Args) != 1 {
						t.Errorf("metadata Commit options: %s", path)
						return true
					}
					mode, ok := call.Args[0].(*ast.SelectorExpr)
					if !ok || mode.Sel.Name != "Sync" {
						t.Errorf("metadata helper is not synchronous: %s", path)
					}
				}
				if !isDB(sel.X) {
					return true
				}
				switch sel.Sel.Name {
				case "Set", "Merge", "Delete", "SingleDelete", "DeleteRange", "Apply", "ApplyNoSyncWait", "LogData", "Ingest", "IngestExternalFiles", "Excise", "IngestAndExcise":
					t.Errorf("direct native metadata DB mutation %s in %s", sel.Sel.Name, path)
				}
				return true
			})
		}
	}
	if calls != 1 {
		t.Fatalf("metadata Commit sites=%d want one", calls)
	}
}
