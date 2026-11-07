package storetest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Given a listed child, when it passes, fails elsewhere, fails silently,
// panics, or mixes marked and unmarked descendants, then its parent refuses
// the result. An exactly marked failure must pass, so refusal is not vacuous.
func TestStorageContractKnownGapSelfCheck(t *testing.T) {
	planted := []struct {
		name     string
		body     func(*testing.T)
		accepted bool
	}{
		{"Passing", func(t *testing.T) {}, false},
		{"UnmarkedBeforeMarked", func(t *testing.T) {
			if os.Getenv(knownGapChildEnv) != "" {
				t.Fatal("unmarked setup failure")
			}
			t.Fatal("planted-gap: expected")
		}, false},
		{"SilentBeforeMarked", func(t *testing.T) {
			if os.Getenv(knownGapChildEnv) != "" {
				t.FailNow()
			}
			t.Fatal("planted-gap: expected")
		}, false},
		{"Panic", func(t *testing.T) { panic("planted panic") }, false},
		{"MixedDescendants", func(t *testing.T) {
			t.Run("Marked", func(t *testing.T) { t.Fatal("planted-gap: expected") })
			t.Run("Unmarked", func(t *testing.T) { t.Fatal("unmarked other failure") })
		}, false},
		{"ExactlyMarked", func(t *testing.T) { t.Fatal("planted-gap: expected") }, true},
	}
	for _, p := range planted {
		t.Run(p.name, func(t *testing.T) {
			if os.Getenv(knownGapChildEnv) == t.Name() {
				p.body(t)
				return
			}
			err := checkKnownGapChild(caseContext(t), t.Name(), knownGap{path: p.name, kind: "feature", marker: "planted-gap"})
			if (err == nil) != p.accepted {
				t.Fatalf("accepted = %v, want %v: %v", err == nil, p.accepted, err)
			}
		})
	}
	t.Run("NoOtherBackendMayHaveEntries", func(t *testing.T) {
		for _, name := range []string{"pebble", "other"} {
			if err := knownGapTableProblem(map[string]expectation{name: {knownGaps: []knownGap{{path: "K1/Example", kind: "feature", marker: "example"}}}}); err == nil {
				t.Fatalf("accepted a known-gap entry for %s", name)
			}
		}
	})
	t.Run("ScannerReportsPlantedCalls", func(t *testing.T) {
		source := `package planted
func f(t *testing.T) { t.Fail(); t.FailNow(); t.SkipNow(); t.Fatal("message"); t.Skip("reason") }`
		if got := silentCalls(t, "planted.go", source); !slices.Equal(got, []string{"Fail", "FailNow", "SkipNow"}) {
			t.Fatalf("silent calls = %v, want Fail, FailNow, SkipNow", got)
		}
	})
	t.Run("CasesAndHelpersHaveNoSilentCalls", func(t *testing.T) {
		err := filepath.WalkDir(".", func(path string, e os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || e.Name() == "lifecycle_known_gaps_test.go" {
				return nil
			}
			source, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if got := silentCalls(t, path, string(source)); len(got) != 0 {
				t.Errorf("%s calls silent failure or skip methods: %v", path, got)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	})
}

func silentCalls(t *testing.T, name, source string) []string {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), name, source, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	var found []string
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if ok && slices.Contains([]string{"Fail", "FailNow", "SkipNow"}, sel.Sel.Name) {
			found = append(found, sel.Sel.Name)
		}
		return true
	})
	return found
}
